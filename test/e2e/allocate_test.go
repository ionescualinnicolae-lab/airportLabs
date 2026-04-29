//go:build integration

// Package e2e contains integration tests that exercise the full stack:
// MongoDB, Redis, and the allocator use case, with OpenSky replaced by a
// configurable in-process mock (MockOpenSky). No Kubernetes or real network
// is needed — only `make up` (mongo + redis via compose) must be running.
//
// Scenarios in this file:
//
//	1  — Happy path: 3 flights → 3 allocations, Redis success counter = 3.
//	2  — Idempotency: second Execute with same flights → 0 new allocations.
//	3  — No free gate: all gates occupied → no_free_gate exception in Redis.
//	4  — Best-fit: gate with smallest gap to next allocation wins.
//	5  — Maintenance: gate B8 under maintenance is excluded; A1 gets the flight.
//	6  — gate_in_maintenance: B8 under maintenance + all others blocked → exception.
//	7  — OpenSky error: 5xx from mock → opensky_error counted, err == nil.
//	10 — Race / duplicate key: first candidate rejected → retry succeeds on A2.
package e2e

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// Scenario 1 — Happy path: 3 distinct flights → 3 allocations, no exceptions.
func TestAllocate_HappyPath_ThreeFlights(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	g := buildDIGraph(t, newMockOpenSky(threeArrivals, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 3, res.Fetched)
	assert.Equal(t, 3, res.Allocated)
	assert.Equal(t, 0, res.SkippedIdempotent)
	assert.Empty(t, res.Exceptions)

	assert.Equal(t, int64(3), countAllocations(t))

	// Each flight must be on a different gate (no double-booking).
	gateSet := make(map[string]struct{})
	for _, f := range threeArrivals {
		allocs := findAllocationsByFlight(t, f.ICAO24)
		require.Len(t, allocs, 1, "flight %s should have exactly one allocation", f.ICAO24)
		gateSet[allocs[0].GateID] = struct{}{}
		assert.Equal(t, f.Callsign, allocs[0].Callsign, "callsign must be trimmed and preserved")
	}
	assert.Len(t, gateSet, 3, "three flights must land on three different gates")

	successKey := fmt.Sprintf("stats:allocations:success:%s", todayKey())
	assert.Equal(t, int64(3), getRedisInt(t, successKey))
}

// Scenario 2 — Idempotency: second Execute with the same flights produces 0 new allocations.
func TestAllocate_Idempotency_TwoRuns(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	g := buildDIGraph(t, newMockOpenSky(threeArrivals, nil))
	ctx := context.Background()

	res1, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 3, res1.Allocated)

	res2, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 0, res2.Allocated)
	assert.Equal(t, 3, res2.SkippedIdempotent)
	assert.Empty(t, res2.Exceptions)

	// Still exactly 3 allocations in the DB — no duplicates.
	assert.Equal(t, int64(3), countAllocations(t))

	successKey := fmt.Sprintf("stats:allocations:success:%s", todayKey())
	assert.Equal(t, int64(3), getRedisInt(t, successKey), "success counter must not double-count")
}

// Scenario 3 — No free gate: all 20 gates occupied → no_free_gate exception.
func TestAllocate_NoFreeGate(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	// oneFlight.lastSeen = staticFlightT → occupies [staticFlightT, staticFlightT+90min).
	T := staticFlightT
	D := 90 * time.Minute
	blockGatesExcept(t, nil, T, T.Add(D)) // block all 20 gates

	g := buildDIGraph(t, newMockOpenSky(oneFlight, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 1, res.Fetched)
	assert.Equal(t, 0, res.Allocated)
	assert.Equal(t, 1, res.Exceptions["no_free_gate"])

	// The 20 filler allocations must still be the only ones.
	assert.Equal(t, int64(20), countAllocations(t))

	exKey := fmt.Sprintf("stats:allocations:exception:no_free_gate:%s", todayKey())
	assert.Equal(t, int64(1), getRedisInt(t, exKey))
}

// Scenario 4 — Best-fit: gate A2 (gap 20 min) is preferred over A1 (gap 60 min).
//
// Setup:
//
//	T = staticFlightT (= lastSeen from oneFlight, = occupiesFrom of the new allocation)
//	D = 90 min
//
//	A1: next allocation starts at T+D+60min → gap = 60 min
//	A2: next allocation starts at T+D+20min → gap = 20 min  ← wins (best-fit)
//	A3-B10: blocked in [T, T+D)
func TestAllocate_BestFit(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	T := staticFlightT
	D := 90 * time.Minute

	// Future allocations on A1 and A2 define their best-fit scores.
	insertAllocation(t, domain.Allocation{
		GateID: "A1", FlightICAO24: "future_a1", Callsign: "FUT1",
		OccupiesFrom:  T.Add(D + 60*time.Minute),
		OccupiesUntil: T.Add(D + 60*time.Minute + D),
		Status:        domain.AllocationStatusScheduled,
		ObservedAt:    T.Add(-time.Hour),
	})
	insertAllocation(t, domain.Allocation{
		GateID: "A2", FlightICAO24: "future_a2", Callsign: "FUT2",
		OccupiesFrom:  T.Add(D + 20*time.Minute),
		OccupiesUntil: T.Add(D + 20*time.Minute + D),
		Status:        domain.AllocationStatusScheduled,
		ObservedAt:    T.Add(-time.Hour),
	})

	// Block all other gates for the new flight's window.
	blockGatesExcept(t, []string{"A1", "A2"}, T, T.Add(D))

	g := buildDIGraph(t, newMockOpenSky(oneFlight, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 1, res.Allocated)

	allocs := findAllocationsByFlight(t, "abc123")
	require.Len(t, allocs, 1)
	assert.Equal(t, "A2", allocs[0].GateID,
		"best-fit must choose A2 (gap=20min) over A1 (gap=60min)")
}

// Scenario 5 — Maintenance: B8 with a window covering the flight slot is excluded.
//
// A1 is the only gate free and not under maintenance → it receives the allocation.
func TestAllocate_Maintenance(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() {
		clearAllocations(t)
		clearRedisStats(t)
		restoreB8Maintenance(t) // leave B8 in a maintained state for subsequent tests
	})

	T := staticFlightT
	D := 90 * time.Minute

	// Add a maintenance window on B8 that fully covers the test flight's slot.
	setGateMaintenance(t, "B8", T.Add(-time.Hour), T.Add(D+time.Hour))

	// Block every gate except A1 and B8 (B8 is excluded via maintenance).
	blockGatesExcept(t, []string{"A1", "B8"}, T, T.Add(D))

	g := buildDIGraph(t, newMockOpenSky(oneFlight, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 1, res.Allocated)

	allocs := findAllocationsByFlight(t, "abc123")
	require.Len(t, allocs, 1)
	assert.Equal(t, "A1", allocs[0].GateID, "B8 is under maintenance and must not be assigned")
}

// Scenario 6 — gate_in_maintenance: B8 under maintenance covers the flight slot and all
// other gates are blocked → no candidates found → gate_in_maintenance exception (not no_free_gate).
func TestAllocate_GateInMaintenance(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() {
		clearAllocations(t)
		clearRedisStats(t)
		restoreB8Maintenance(t)
	})

	T := staticFlightT
	D := 90 * time.Minute

	// Put B8 under maintenance covering the flight slot.
	setGateMaintenance(t, "B8", T.Add(-time.Hour), T.Add(D+time.Hour))

	// Block every gate except B8 for the flight window.
	// B8 is the only "free" gate but it is under maintenance → no candidates.
	blockGatesExcept(t, []string{"B8"}, T, T.Add(D))

	g := buildDIGraph(t, newMockOpenSky(oneFlight, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 0, res.Allocated)
	assert.Equal(t, 1, res.Exceptions["gate_in_maintenance"])

	exKey := fmt.Sprintf("stats:allocations:exception:gate_in_maintenance:%s", todayKey())
	assert.Equal(t, int64(1), getRedisInt(t, exKey))

	// no_free_gate must NOT be counted.
	noFreeKey := fmt.Sprintf("stats:allocations:exception:no_free_gate:%s", todayKey())
	assert.Equal(t, int64(0), getRedisInt(t, noFreeKey))
}

// Scenario 7 — OpenSky error: mock returns an error → opensky_error in Redis, err == nil.
//
// This validates the G1 fix: the use case must absorb the error, record the exception
// counter, and return (result, nil) so the cron job does not crash (NFR-5).
func TestAllocate_OpenSkyError(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	mockErr := errors.New("opensky 500: internal server error")
	g := buildDIGraph(t, newMockOpenSky(nil, mockErr))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err, "Execute must not propagate an OpenSky fetch error")
	assert.Equal(t, 0, res.Fetched)
	assert.Equal(t, 1, res.Exceptions["opensky_error"])

	exKey := fmt.Sprintf("stats:allocations:exception:opensky_error:%s", todayKey())
	assert.Equal(t, int64(1), getRedisInt(t, exKey))

	assert.Equal(t, int64(0), countAllocations(t))
}

// Scenario 10 — Race / duplicate key: first best-fit candidate (A1) rejected by
// MongoDB duplicate-key error; allocator retries and succeeds on the next candidate (A2).
//
// The race is simulated by pre-inserting a COMPLETED allocation on A1 with the same
// (gateId, occupiesFrom). Completed status means FindOverlapping skips it, so A1
// appears free → A1 is ranked first. On insert, the unique index fires → retry A2.
func TestAllocate_RaceDuplicateKey(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	T := staticFlightT
	D := 90 * time.Minute

	// Pre-insert a COMPLETED allocation on A1 at (gateId=A1, occupiesFrom=T).
	// completed → excluded from FindOverlapping → A1 appears free.
	// unique index on (gateId, occupiesFrom) → Create fails with duplicate key.
	insertAllocation(t, domain.Allocation{
		GateID:        "A1",
		FlightICAO24:  "concurrent_winner",
		Callsign:      "RACE",
		OccupiesFrom:  T,
		OccupiesUntil: T.Add(D),
		Status:        domain.AllocationStatusCompleted, // key: excluded from FindOverlapping
		ObservedAt:    T,
	})

	// Block all gates except A1 and A2 for the test flight's window.
	// A1 appears free (completed status trick) but will reject on insert.
	// A2 is the fallback.
	blockGatesExcept(t, []string{"A1", "A2"}, T, T.Add(D))

	g := buildDIGraph(t, newMockOpenSky(oneFlight, nil))

	res, err := g.AllocateUC.Execute(context.Background(), "EDDF")

	require.NoError(t, err)
	assert.Equal(t, 1, res.Allocated)

	allocs := findAllocationsByFlight(t, "abc123")
	require.Len(t, allocs, 1)
	assert.Equal(t, "A2", allocs[0].GateID,
		"after duplicate key on A1, allocator must retry and land on A2")

	successKey := fmt.Sprintf("stats:allocations:success:%s", todayKey())
	assert.Equal(t, int64(1), getRedisInt(t, successKey), "retry success counts as 1 success, not an exception")
}
