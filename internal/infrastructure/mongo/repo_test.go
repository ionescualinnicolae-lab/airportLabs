//go:build integration

// Mongo repository integration tests — require a running MongoDB instance.
// Run via: make test-e2e  (which adds -tags integration and the compose network).
//
// Covered:
//
//	AllocationRepository.Create          — success, duplicate gate slot, duplicate flight slot
//	AllocationRepository.FindOverlapping — overlap, adjacent (no overlap), completed excluded
//	AllocationRepository.FindByFlight    — found, not found (idempotency nil-nil contract)
//	AllocationRepository.FindAllActive   — excludes completed
//	GateRepository.FindAllActive         — excludes inactive gates
//	GateRepository.FindByID             — found with maintenance windows, not found
package mongo_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	gomongo "go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
)

var repoDB *gomongo.Database

func TestMain(m *testing.M) {
	ctx := context.Background()
	cfg := repoTestConfig()

	client, db, err := mongoinfra.Connect(ctx, cfg.Mongo)
	if err != nil {
		panic("mongo connect: " + err.Error())
	}
	repoDB = db

	if _, err := mongoinfra.RunMigrations(ctx, db, cfg); err != nil {
		panic("migrations: " + err.Error())
	}

	code := m.Run()
	_ = client.Disconnect(context.Background())
	os.Exit(code)
}

func repoTestConfig() *config.Config {
	return &config.Config{
		Mongo: config.MongoConfig{
			URI:      repoEnvOrDefault("MONGO_URI", "mongodb://mongo:27017"),
			Database: "airportlabs_mongorepo_test",
			Timeout:  10 * time.Second,
		},
		Allocation: config.AllocationConfig{
			Duration:  90 * time.Minute,
			GateCount: 20,
		},
	}
}

func repoEnvOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// anchor is a fixed UTC instant used by all tests so assertions are stable.
var anchor = time.Date(2030, 1, 15, 10, 0, 0, 0, time.UTC)

// clearAllocations removes every allocation document after each test.
func clearAllocations(t *testing.T) {
	t.Helper()
	_, err := repoDB.Collection("allocations").DeleteMany(context.Background(), bson.D{})
	require.NoError(t, err, "clearAllocations")
}

// --- AllocationRepository.Create ----------------------------------------

// Baseline: a fresh allocation inserts without error.
func TestAllocationRepo_Create_Success(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	err := repo.Create(context.Background(), makeAlloc("A1", "abc001", anchor, 90*time.Minute))
	require.NoError(t, err)
}

// Duplicate (gateId, occupiesFrom) → ErrDuplicateAllocation (ADR-1 contract).
func TestAllocationRepo_Create_DuplicateGateSlot(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	first := makeAlloc("A2", "flight001", anchor, 90*time.Minute)
	require.NoError(t, repo.Create(context.Background(), first))

	// Same gateId + occupiesFrom, different flight — unique index fires.
	second := makeAlloc("A2", "flight002", anchor, 90*time.Minute)
	err := repo.Create(context.Background(), second)
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrDuplicateAllocation),
		"expected ErrDuplicateAllocation, got: %v", err)
}

// Duplicate (flightIcao24, observedAt) → ErrDuplicateAllocation (idempotency index).
func TestAllocationRepo_Create_DuplicateFlightSlot(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	first := makeAlloc("A3", "flight_X", anchor, 90*time.Minute)
	require.NoError(t, repo.Create(context.Background(), first))

	// Same flight but different gate — flight unique index fires.
	second := makeAlloc("A4", "flight_X", anchor, 90*time.Minute)
	err := repo.Create(context.Background(), second)
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrDuplicateAllocation),
		"expected ErrDuplicateAllocation, got: %v", err)
}

// --- AllocationRepository.FindOverlapping --------------------------------

// Overlapping window: existing [T, T+90m), query [T+30m, T+120m) → returned.
func TestAllocationRepo_FindOverlapping_Overlap(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	require.NoError(t, repo.Create(context.Background(),
		makeAlloc("A5", "ov001", anchor, 90*time.Minute)))

	results, err := repo.FindOverlapping(context.Background(), "A5",
		anchor.Add(30*time.Minute), anchor.Add(120*time.Minute))
	require.NoError(t, err)
	require.Len(t, results, 1, "existing allocation overlaps the query window")
	assert.Equal(t, "ov001", results[0].FlightICAO24)
}

// Adjacent before: existing [T−90m, T) ends exactly where query begins → no overlap (half-open).
func TestAllocationRepo_FindOverlapping_AdjacentBefore(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	// Existing occupies [T−90m, T); query starts at T.
	a := makeAllocFromTo("A6", "adj_before", anchor.Add(-90*time.Minute), anchor)
	require.NoError(t, repo.Create(context.Background(), a))

	results, err := repo.FindOverlapping(context.Background(), "A6",
		anchor, anchor.Add(90*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, results, "adjacent intervals must not overlap under half-open semantics")
}

// Adjacent after: existing [T+90m, T+180m) starts exactly where slot ends → no overlap.
func TestAllocationRepo_FindOverlapping_AdjacentAfter(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	a := makeAllocFromTo("A7", "adj_after", anchor.Add(90*time.Minute), anchor.Add(180*time.Minute))
	require.NoError(t, repo.Create(context.Background(), a))

	results, err := repo.FindOverlapping(context.Background(), "A7",
		anchor, anchor.Add(90*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, results, "allocation starting at slot end must not overlap")
}

// Completed allocations are excluded from FindOverlapping results.
func TestAllocationRepo_FindOverlapping_CompletedExcluded(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	completed := makeAlloc("A8", "comp001", anchor, 90*time.Minute)
	completed.Status = domain.AllocationStatusCompleted
	// Must bypass Create's unique index logic — use a distinct observedAt so
	// we can later insert a scheduled one on the same gate.
	completed.ObservedAt = anchor.Add(-time.Hour)
	require.NoError(t, repo.Create(context.Background(), completed))

	results, err := repo.FindOverlapping(context.Background(), "A8",
		anchor, anchor.Add(90*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, results, "completed allocation must be excluded from FindOverlapping")
}

// Multiple results: two scheduled allocations overlap; one outside the window does not.
func TestAllocationRepo_FindOverlapping_MultipleResults(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	// Inside window.
	require.NoError(t, repo.Create(context.Background(),
		makeAllocFromTo("A9", "inside1", anchor, anchor.Add(90*time.Minute))))
	require.NoError(t, repo.Create(context.Background(),
		makeAllocFromTo("A9", "inside2",
			anchor.Add(30*time.Minute), anchor.Add(120*time.Minute))))
	// Outside: ends before query starts.
	require.NoError(t, repo.Create(context.Background(),
		makeAllocFromTo("A9", "outside",
			anchor.Add(-180*time.Minute), anchor.Add(-90*time.Minute))))

	results, err := repo.FindOverlapping(context.Background(), "A9",
		anchor, anchor.Add(90*time.Minute))
	require.NoError(t, err)
	assert.Len(t, results, 2, "only the two overlapping allocations must be returned")
}

// --- AllocationRepository.FindByFlight -----------------------------------

// Not found: (nil, nil) — the idempotency-check contract.
func TestAllocationRepo_FindByFlight_NotFound(t *testing.T) {
	repo := mongoinfra.NewAllocationRepository(repoDB)

	result, err := repo.FindByFlight(context.Background(), "ghost_icao", anchor)
	require.NoError(t, err)
	assert.Nil(t, result, "missing allocation must return (nil, nil)")
}

// Found: allocation inserted then retrieved by (icao24, observedAt).
func TestAllocationRepo_FindByFlight_Found(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	a := makeAlloc("A10", "ff_flight", anchor, 90*time.Minute)
	require.NoError(t, repo.Create(context.Background(), a))

	result, err := repo.FindByFlight(context.Background(), "ff_flight", anchor)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, "A10", result.GateID)
	assert.Equal(t, "ff_flight", result.FlightICAO24)
	assert.Equal(t, "CALL", result.Callsign)
	assert.Equal(t, anchor.UTC(), result.OccupiesFrom.UTC())
}

// --- AllocationRepository.FindAllActive ----------------------------------

// FindAllActive excludes completed allocations, includes scheduled and active.
func TestAllocationRepo_FindAllActive_ExcludesCompleted(t *testing.T) {
	t.Cleanup(func() { clearAllocations(t) })
	repo := mongoinfra.NewAllocationRepository(repoDB)

	scheduled := makeAlloc("B1", "sched_fl", anchor, 90*time.Minute)
	scheduled.Status = domain.AllocationStatusScheduled
	require.NoError(t, repo.Create(context.Background(), scheduled))

	completed := makeAlloc("B2", "comp_fl", anchor, 90*time.Minute)
	completed.Status = domain.AllocationStatusCompleted
	completed.ObservedAt = anchor.Add(-time.Hour) // distinct to pass unique index
	require.NoError(t, repo.Create(context.Background(), completed))

	results, err := repo.FindAllActive(context.Background())
	require.NoError(t, err)

	icaos := make(map[string]struct{}, len(results))
	for _, r := range results {
		icaos[r.FlightICAO24] = struct{}{}
	}
	assert.Contains(t, icaos, "sched_fl", "scheduled allocation must appear in FindAllActive")
	assert.NotContains(t, icaos, "comp_fl", "completed allocation must be excluded")
}

// --- GateRepository.FindAllActive ----------------------------------------

// FindAllActive returns only gates with status=active; inactive gates are excluded.
func TestGateRepo_FindAllActive_ExcludesInactive(t *testing.T) {
	ctx := context.Background()
	// Insert a transient inactive gate directly — the domain GateRepository has
	// no Create method, so we write through the driver.
	_, err := repoDB.Collection("gates").InsertOne(ctx, bson.M{
		"_id":         "Z_inactive_test",
		"terminal":    "Z",
		"status":      "inactive",
		"maintenance": bson.A{},
		"createdAt":   time.Now().UTC(),
		"updatedAt":   time.Now().UTC(),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = repoDB.Collection("gates").DeleteOne(ctx, bson.M{"_id": "Z_inactive_test"})
	})

	repo := mongoinfra.NewGateRepository(repoDB)
	gates, err := repo.FindAllActive(ctx)
	require.NoError(t, err)

	for _, g := range gates {
		assert.NotEqual(t, "Z_inactive_test", g.ID,
			"inactive gate must not appear in FindAllActive")
		assert.Equal(t, domain.GateStatusActive, g.Status)
	}
	// 20 gates seeded by migrations, all active.
	assert.GreaterOrEqual(t, len(gates), 20)
}

// --- GateRepository.FindByID ---------------------------------------------

// FindByID returns ErrGateNotFound for a missing gate.
func TestGateRepo_FindByID_NotFound(t *testing.T) {
	repo := mongoinfra.NewGateRepository(repoDB)

	g, err := repo.FindByID(context.Background(), "DOES_NOT_EXIST")
	assert.Nil(t, g)
	assert.True(t, errors.Is(err, domain.ErrGateNotFound),
		"expected ErrGateNotFound, got: %v", err)
}

// FindByID returns a gate with its fields and correctly round-trips maintenance windows.
func TestGateRepo_FindByID_Found(t *testing.T) {
	repo := mongoinfra.NewGateRepository(repoDB)

	// A1 is seeded by RunMigrations with status=active.
	g, err := repo.FindByID(context.Background(), "A1")
	require.NoError(t, err)
	require.NotNil(t, g)
	assert.Equal(t, "A1", g.ID)
	assert.Equal(t, domain.GateStatusActive, g.Status)
}

// B8 is seeded with a 24h maintenance window — verify it round-trips.
func TestGateRepo_FindByID_WithMaintenanceWindows(t *testing.T) {
	repo := mongoinfra.NewGateRepository(repoDB)

	g, err := repo.FindByID(context.Background(), "B8")
	require.NoError(t, err)
	require.NotNil(t, g)
	assert.Equal(t, "B8", g.ID)
	assert.NotEmpty(t, g.Maintenance, "B8 must have the seeded maintenance window")
	for _, w := range g.Maintenance {
		assert.True(t, w.From.Location() == time.UTC,
			"maintenance window From must be UTC (NFR-8)")
		assert.True(t, w.To.Location() == time.UTC,
			"maintenance window To must be UTC (NFR-8)")
		assert.True(t, w.To.After(w.From), "maintenance window must be non-empty")
	}
}

// --- helpers -------------------------------------------------------------

// makeAlloc builds a domain.Allocation starting at `from` lasting `dur`.
// ObservedAt equals OccupiesFrom (the idempotency key used by FindByFlight).
func makeAlloc(gateID, icao24 string, from time.Time, dur time.Duration) domain.Allocation {
	return domain.Allocation{
		GateID:        gateID,
		FlightICAO24:  icao24,
		Callsign:      "CALL",
		OccupiesFrom:  from.UTC(),
		OccupiesUntil: from.Add(dur).UTC(),
		Status:        domain.AllocationStatusScheduled,
		ObservedAt:    from.UTC(),
		CreatedAt:     time.Now().UTC(),
	}
}

// makeAllocFromTo builds a domain.Allocation with explicit boundaries.
func makeAllocFromTo(gateID, icao24 string, from, to time.Time) domain.Allocation {
	return domain.Allocation{
		GateID:        gateID,
		FlightICAO24:  icao24,
		Callsign:      "CALL",
		OccupiesFrom:  from.UTC(),
		OccupiesUntil: to.UTC(),
		Status:        domain.AllocationStatusScheduled,
		ObservedAt:    from.UTC(),
		CreatedAt:     time.Now().UTC(),
	}
}
