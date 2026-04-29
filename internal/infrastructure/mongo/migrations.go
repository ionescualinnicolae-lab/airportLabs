package mongo

import (
	"context"
	"fmt"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MigrationResult is a tiny summary returned to the CLI so it can print a
// single human-readable line. All counters are best-effort — index creation
// and gate seeding are idempotent, so re-running adds zero new gates and
// returns IndexesCreated == 4 every time.
type MigrationResult struct {
	IndexesCreated  int
	GatesUpserted   int
	MaintenanceSeed bool
}

// RunMigrations creates the four allocation indexes (DESIGN §4.2) and seeds
// the gate inventory. It is **idempotent**: re-running on a populated
// database neither overwrites operator edits to existing gates nor creates
// duplicate maintenance entries on B8.
func RunMigrations(ctx context.Context, db *mongo.Database, cfg *config.Config) (*MigrationResult, error) {
	res := &MigrationResult{}

	created, err := createAllocationIndexes(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("creating allocation indexes: %w", err)
	}
	res.IndexesCreated = created

	upserted, err := upsertGates(ctx, db, cfg.Allocation.GateCount)
	if err != nil {
		return nil, fmt.Errorf("upserting gates: %w", err)
	}
	res.GatesUpserted = upserted

	seeded, err := seedB8MaintenanceIfMissing(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("seeding B8 maintenance window: %w", err)
	}
	res.MaintenanceSeed = seeded

	return res, nil
}

// createAllocationIndexes installs the four indexes from DESIGN §4.2.
// Mongo's CreateMany is idempotent: indexes that already exist with the same
// spec are no-ops.
func createAllocationIndexes(ctx context.Context, db *mongo.Database) (int, error) {
	specs := []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "gateId", Value: 1}, {Key: "occupiesFrom", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetName("uniq_gate_occupies_from"),
		},
		{
			Keys:    bson.D{{Key: "gateId", Value: 1}, {Key: "occupiesUntil", Value: 1}},
			Options: options.Index().SetName("gate_occupies_until"),
		},
		{
			Keys: bson.D{{Key: "flightIcao24", Value: 1}, {Key: "observedAt", Value: 1}},
			Options: options.Index().
				SetUnique(true).
				SetName("uniq_flight_observed_at"),
		},
		{
			Keys:    bson.D{{Key: "status", Value: 1}},
			Options: options.Index().SetName("status"),
		},
	}
	names, err := db.Collection(allocationsCollection).Indexes().CreateMany(ctx, specs)
	if err != nil {
		return 0, err
	}
	return len(names), nil
}

// upsertGates seeds A1..A(N/2), B1..B(N/2) using $setOnInsert so an existing
// gate is left untouched (an operator's manual changes survive a re-run).
// gateCount is rounded up so an odd value still yields balanced halves.
func upsertGates(ctx context.Context, db *mongo.Database, gateCount int) (int, error) {
	if gateCount <= 0 {
		return 0, fmt.Errorf("ALLOCATION_GATE_COUNT must be positive, got %d", gateCount)
	}
	now := time.Now().UTC()
	half := (gateCount + 1) / 2
	coll := db.Collection(gatesCollection)

	count := 0
	for terminal, prefix := range map[string]string{"A": "A", "B": "B"} {
		for i := 1; i <= half; i++ {
			id := fmt.Sprintf("%s%d", prefix, i)
			doc := gateToBSON(domain.Gate{
				ID:          id,
				Terminal:    terminal,
				Status:      domain.GateStatusActive,
				Maintenance: nil,
			}, now)
			if _, err := coll.UpdateOne(
				ctx,
				bson.M{"_id": id},
				bson.M{"$setOnInsert": doc},
				options.UpdateOne().SetUpsert(true),
			); err != nil {
				return count, fmt.Errorf("upserting gate %q: %w", id, err)
			}
			count++
			if count >= gateCount {
				return count, nil
			}
		}
	}
	return count, nil
}

// seedB8MaintenanceIfMissing pushes a 24h demo window onto B8 only when its
// maintenance array is empty. A subsequent run with operator-edited windows
// is therefore preserved verbatim.
//
// Returned bool indicates whether a new window was actually inserted (false
// on re-run / when B8 already has at least one window).
func seedB8MaintenanceIfMissing(ctx context.Context, db *mongo.Database) (bool, error) {
	now := time.Now().UTC()
	window := maintenanceWindowDoc{
		From:   now,
		To:     now.Add(24 * time.Hour),
		Reason: "demo seed",
	}
	res, err := db.Collection(gatesCollection).UpdateOne(
		ctx,
		bson.M{
			"_id": "B8",
			"$or": bson.A{
				bson.M{"maintenance": bson.M{"$size": 0}},
				bson.M{"maintenance": bson.M{"$exists": false}},
			},
		},
		bson.M{
			"$push": bson.M{"maintenance": window},
			"$set":  bson.M{"updatedAt": now},
		},
	)
	if err != nil {
		return false, err
	}
	return res.ModifiedCount > 0, nil
}
