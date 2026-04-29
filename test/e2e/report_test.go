//go:build integration

// Scenarios in this file:
//
//	9  — Report after allocations: CurrentlyOccupied lists the 2 active flights,
//	     AllocationsToday.Success == 2, B8 appears in GatesUnderMaintenance,
//	     GatesCurrentlyBusy == 2, ActiveAllocations == 2.
//	11 — Migrate idempotent: RunMigrations twice produces the same final state.
//	12 — Demo flow: 5 allocations + report, golden-path showcase.
package e2e

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
)

// Scenario 9 — Report: after allocating 2 current flights, reporter lists them
// in CurrentlyOccupied and the Redis counters are propagated correctly.
//
// Dynamic fixtures (lastSeen = now-30min) ensure [OccupiesFrom, OccupiesUntil)
// straddles now, so the reporter classifies them as currently occupied.
func TestReport_CurrentlyOccupied(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	fixtures := twoDynamicArrivals()
	g := buildDIGraph(t, newMockOpenSky(fixtures, nil))
	ctx := context.Background()

	// Step 1: allocate 2 current flights.
	res, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 2, res.Allocated)

	// Step 2: generate report.
	report, err := g.ReportUC.Execute(ctx)
	require.NoError(t, err)

	assert.Equal(t, "EDDF", report.Airport)
	assert.GreaterOrEqual(t, report.TotalGates, 19, "at least 19 active gates expected")

	require.Len(t, report.CurrentlyOccupied, 2,
		"both flights must appear as currently occupying a gate")

	occupiedFlights := make(map[string]struct{})
	for _, o := range report.CurrentlyOccupied {
		occupiedFlights[o.Flight] = struct{}{}
	}
	assert.Contains(t, occupiedFlights, "DLH97F")
	assert.Contains(t, occupiedFlights, "CFG4086")

	assert.Equal(t, int64(2), report.AllocationsToday.Success)
	assert.Empty(t, report.AllocationsToday.Exceptions)

	// AC-3: gatesCurrentlyBusy / gatesCurrentlyFree / activeAllocations.
	assert.Equal(t, 2, report.GatesCurrentlyBusy, "both allocated flights must count as busy gates")
	assert.Equal(t, 2, report.ActiveAllocations, "both allocations are currently active")
	assert.Equal(t, 0, report.ScheduledAllocations, "no future-only allocations in this scenario")
	assert.Equal(t, report.ActiveGates-2, report.GatesCurrentlyFree)

	// B8 must appear in GatesUnderMaintenance (seeded by RunMigrations / restored by scenario 5).
	b8Found := false
	for _, m := range report.GatesUnderMaintenance {
		if m.GateID == "B8" {
			b8Found = true
		}
	}
	assert.True(t, b8Found, "B8 must be listed as under maintenance in the report")
}

// Scenario 11 — Migrate idempotent: calling RunMigrations twice leaves exactly
// 20 gates and a single B8 maintenance window.
func TestMigrate_Idempotent(t *testing.T) {
	ctx := context.Background()
	cfg := buildTestConfig("")

	// First run — already executed by TestMain; run it again here.
	res1, err := mongoinfra.RunMigrations(ctx, sharedDB, cfg)
	require.NoError(t, err)
	assert.Equal(t, 20, res1.GatesUpserted)
	assert.Equal(t, 4, res1.IndexesCreated) // CreateMany returns names even for existing indexes

	// Second run — must be fully idempotent.
	res2, err := mongoinfra.RunMigrations(ctx, sharedDB, cfg)
	require.NoError(t, err)
	assert.Equal(t, 20, res2.GatesUpserted)
	assert.False(t, res2.MaintenanceSeed, "second run must NOT add a second maintenance window to B8")

	// Verify: exactly 20 gate documents in the collection.
	n, err := sharedDB.Collection("gates").CountDocuments(ctx, map[string]interface{}{})
	require.NoError(t, err)
	assert.Equal(t, int64(20), n)
}

// Scenario 12 — Demo flow: full end-to-end showcase suitable for a reviewer.
//
// Flow:
//  1. Allocate 5 current flights.
//  2. Generate report.
//  3. Assert: 5 CurrentlyOccupied entries on distinct gates, B8 in maintenance,
//     AllocationsToday.Success == 5, no exceptions.
func TestDemo_FullFlow(t *testing.T) {
	clearAllocations(t)
	clearRedisStats(t)
	t.Cleanup(func() { clearAllocations(t); clearRedisStats(t) })

	fixtures := fiveDynamicArrivals()
	g := buildDIGraph(t, newMockOpenSky(fixtures, nil))
	ctx := context.Background()

	// Step 1: allocate.
	res, err := g.AllocateUC.Execute(ctx, "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 5, res.Fetched)
	assert.Equal(t, 5, res.Allocated)
	assert.Empty(t, res.Exceptions)

	// Step 2: report.
	report, err := g.ReportUC.Execute(ctx)
	require.NoError(t, err)

	assert.Equal(t, "EDDF", report.Airport)

	// All 5 flights must be currently occupying distinct gates.
	require.Len(t, report.CurrentlyOccupied, 5)
	occupiedGates := make(map[string]struct{})
	for _, o := range report.CurrentlyOccupied {
		occupiedGates[o.GateID] = struct{}{}
	}
	assert.Len(t, occupiedGates, 5, "best-fit must have assigned each flight to a different gate")

	// Redis counters.
	assert.Equal(t, int64(5), report.AllocationsToday.Success)
	assert.Empty(t, report.AllocationsToday.Exceptions)

	// AC-3: gatesCurrentlyBusy / gatesCurrentlyFree / activeAllocations.
	assert.Equal(t, 5, report.GatesCurrentlyBusy)
	assert.Equal(t, 5, report.ActiveAllocations)
	assert.Equal(t, 0, report.ScheduledAllocations)
	assert.Equal(t, report.ActiveGates-5, report.GatesCurrentlyFree)

	// B8 in maintenance.
	b8Found := false
	for _, m := range report.GatesUnderMaintenance {
		if m.GateID == "B8" {
			b8Found = true
		}
	}
	assert.True(t, b8Found, "B8 must be listed as under maintenance")

	// Readable summary for the reviewer.
	t.Logf("Demo report: airport=%s totalGates=%d activeGates=%d free=%d busy=%d occupied=%d maintenance=%d success=%d",
		report.Airport, report.TotalGates, report.ActiveGates,
		report.GatesCurrentlyFree, report.GatesCurrentlyBusy,
		len(report.CurrentlyOccupied), len(report.GatesUnderMaintenance),
		report.AllocationsToday.Success)

	successKey := fmt.Sprintf("stats:allocations:success:%s", todayKey())
	assert.Equal(t, int64(5), getRedisInt(t, successKey))
}
