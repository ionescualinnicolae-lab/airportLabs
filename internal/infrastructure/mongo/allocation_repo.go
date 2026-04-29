package mongo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const allocationsCollection = "allocations"

// allocationDoc is the BSON shape of an allocation document. The driver-specific
// `_id` is decoded into a bson.ObjectID (we surface its hex form to callers).
type allocationDoc struct {
	ID            bson.ObjectID `bson:"_id,omitempty"`
	GateID        string        `bson:"gateId"`
	FlightICAO24  string        `bson:"flightIcao24"`
	Callsign      string        `bson:"callsign"`
	OccupiesFrom  time.Time     `bson:"occupiesFrom"`
	OccupiesUntil time.Time     `bson:"occupiesUntil"`
	Status        string        `bson:"status"`
	ObservedAt    time.Time     `bson:"observedAt"`
	CreatedAt     time.Time     `bson:"createdAt"`
}

// AllocationRepository is the Mongo-backed implementation of
// domain.AllocationRepository. It maps the driver's duplicate-key error to
// domain.ErrDuplicateAllocation, which is the contract the allocator's
// retry loop depends on (ADR-1).
type AllocationRepository struct {
	coll *mongo.Collection
}

// NewAllocationRepository returns a repository bound to `db`'s `allocations`
// collection. Returned as the domain port type so callers cannot reach the
// driver.
func NewAllocationRepository(db *mongo.Database) domain.AllocationRepository {
	return &AllocationRepository{coll: db.Collection(allocationsCollection)}
}

// FindOverlapping returns every non-completed allocation on `gateID` that
// overlaps the half-open window [from, to). The completed-status filter is
// applied at the database level so the policy does not have to skip them in
// memory (small optimization at the hot path).
func (r *AllocationRepository) FindOverlapping(
	ctx context.Context,
	gateID string,
	from, to time.Time,
) ([]domain.Allocation, error) {
	filter := bson.M{
		"gateId":        gateID,
		"status":        bson.M{"$ne": string(domain.AllocationStatusCompleted)},
		"occupiesFrom":  bson.M{"$lt": to.UTC()},
		"occupiesUntil": bson.M{"$gt": from.UTC()},
	}
	cur, err := r.coll.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("finding overlapping allocations on gate %q: %w", gateID, err)
	}
	defer cur.Close(ctx)

	var docs []allocationDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("decoding allocations on gate %q: %w", gateID, err)
	}
	return allocationsFromBSON(docs), nil
}

// FindAllActive returns every allocation whose status is "scheduled" or
// "active". Used by the reporter.
func (r *AllocationRepository) FindAllActive(ctx context.Context) ([]domain.Allocation, error) {
	filter := bson.M{
		"status": bson.M{"$in": bson.A{
			string(domain.AllocationStatusScheduled),
			string(domain.AllocationStatusActive),
		}},
	}
	cur, err := r.coll.Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("finding active allocations: %w", err)
	}
	defer cur.Close(ctx)

	var docs []allocationDoc
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("decoding active allocations: %w", err)
	}
	return allocationsFromBSON(docs), nil
}

// FindByFlight returns the allocation pinned to (icao24, observedAt) — the
// idempotency lookup performed at the start of every flight cycle. Returns
// (nil, nil) when no allocation exists; the caller treats that as "process
// this flight". A driver error is propagated as-is.
func (r *AllocationRepository) FindByFlight(
	ctx context.Context,
	icao24 string,
	observedAt time.Time,
) (*domain.Allocation, error) {
	var doc allocationDoc
	err := r.coll.FindOne(ctx, bson.M{
		"flightIcao24": icao24,
		"observedAt":   observedAt.UTC(),
	}).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("finding allocation for flight %q at %s: %w", icao24, observedAt.UTC(), err)
	}
	a := allocationFromBSON(doc)
	return &a, nil
}

// Create inserts a new allocation. A unique-index violation on either
// (gateId, occupiesFrom) or (flightIcao24, observedAt) is mapped to
// domain.ErrDuplicateAllocation so the application layer can retry with the
// next best-fit candidate without inspecting the driver's error type.
func (r *AllocationRepository) Create(ctx context.Context, a domain.Allocation) error {
	doc := allocationToBSON(a)
	_, err := r.coll.InsertOne(ctx, doc)
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			return domain.ErrDuplicateAllocation
		}
		return fmt.Errorf("creating allocation: %w", err)
	}
	return nil
}

// --- mapping helpers -------------------------------------------------------

func allocationsFromBSON(docs []allocationDoc) []domain.Allocation {
	out := make([]domain.Allocation, 0, len(docs))
	for _, d := range docs {
		out = append(out, allocationFromBSON(d))
	}
	return out
}

func allocationFromBSON(d allocationDoc) domain.Allocation {
	return domain.Allocation{
		ID:            d.ID.Hex(),
		GateID:        d.GateID,
		FlightICAO24:  d.FlightICAO24,
		Callsign:      d.Callsign,
		OccupiesFrom:  d.OccupiesFrom.UTC(),
		OccupiesUntil: d.OccupiesUntil.UTC(),
		Status:        domain.AllocationStatus(d.Status),
		ObservedAt:    d.ObservedAt.UTC(),
		CreatedAt:     d.CreatedAt.UTC(),
	}
}

func allocationToBSON(a domain.Allocation) allocationDoc {
	d := allocationDoc{
		GateID:        a.GateID,
		FlightICAO24:  a.FlightICAO24,
		Callsign:      a.Callsign,
		OccupiesFrom:  a.OccupiesFrom.UTC(),
		OccupiesUntil: a.OccupiesUntil.UTC(),
		Status:        string(a.Status),
		ObservedAt:    a.ObservedAt.UTC(),
		CreatedAt:     a.CreatedAt.UTC(),
	}
	// Domain may carry a hex string id from a re-fetched record; preserve it
	// when possible. New inserts pass an empty ID and Mongo assigns one.
	if a.ID != "" {
		if oid, err := bson.ObjectIDFromHex(a.ID); err == nil {
			d.ID = oid
		}
	}
	return d
}
