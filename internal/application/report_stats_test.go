package application

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// fakeStatsReader satisfies StatsReader without a real Redis connection.
type fakeStatsReader struct {
	success    int64
	exceptions map[string]int64
}

func (f *fakeStatsReader) GetTodayCounters(_ context.Context) (int64, map[string]int64, error) {
	return f.success, f.exceptions, nil
}

func newReportUC(gates []domain.Gate, allocs []domain.Allocation, stats *fakeStatsReader) *ReportStatsUseCase {
	return NewReportStatsUseCase(
		&fakeGateRepo{gates: gates},
		&fakeAllocationRepo{allocations: allocs},
		stats,
		"EDDF",
		discardLogger(),
	)
}

func TestReport_GatesAndMaintenanceCounts(t *testing.T) {
	now := time.Now().UTC()
	gates := []domain.Gate{
		{ID: "A1", Status: domain.GateStatusActive},
		{ID: "A2", Status: domain.GateStatusActive},
		{
			ID:     "B8",
			Status: domain.GateStatusActive,
			Maintenance: []domain.MaintenanceWindow{
				{From: now.Add(-1 * time.Hour), To: now.Add(23 * time.Hour)},
			},
		},
	}

	uc := newReportUC(gates, nil, &fakeStatsReader{})
	r, err := uc.Execute(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "EDDF", r.Airport)
	assert.Equal(t, 3, r.TotalGates)
	assert.Equal(t, 2, r.ActiveGates) // 3 total - 1 under maintenance
	require.Len(t, r.GatesUnderMaintenance, 1)
	assert.Equal(t, "B8", r.GatesUnderMaintenance[0].GateID)
	require.Len(t, r.GatesUnderMaintenance[0].Windows, 1)
}

func TestReport_CurrentlyOccupied(t *testing.T) {
	now := time.Now().UTC()
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}

	allocs := []domain.Allocation{
		{
			GateID:        "A1",
			FlightICAO24:  "abc123",
			Callsign:      "LH100",
			OccupiesFrom:  now.Add(-30 * time.Minute), // started 30 min ago
			OccupiesUntil: now.Add(60 * time.Minute),  // ends in 60 min → occupied now
			Status:        domain.AllocationStatusScheduled,
		},
		{
			GateID:        "A1",
			FlightICAO24:  "def456",
			Callsign:      "LH200",
			OccupiesFrom:  now.Add(2 * time.Hour), // future → not occupied yet
			OccupiesUntil: now.Add(4 * time.Hour),
			Status:        domain.AllocationStatusScheduled,
		},
	}

	uc := newReportUC([]domain.Gate{gate}, allocs, &fakeStatsReader{})
	r, err := uc.Execute(context.Background())
	require.NoError(t, err)

	require.Len(t, r.CurrentlyOccupied, 1)
	assert.Equal(t, "A1", r.CurrentlyOccupied[0].GateID)
	assert.Equal(t, "LH100", r.CurrentlyOccupied[0].Flight)
}

func TestReport_AllocationsTodayCounters(t *testing.T) {
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}
	stats := &fakeStatsReader{
		success:    47,
		exceptions: map[string]int64{"no_free_gate": 2, "opensky_error": 1},
	}

	uc := newReportUC([]domain.Gate{gate}, nil, stats)
	r, err := uc.Execute(context.Background())
	require.NoError(t, err)

	assert.Equal(t, int64(47), r.AllocationsToday.Success)
	assert.Equal(t, int64(2), r.AllocationsToday.Exceptions["no_free_gate"])
	assert.Equal(t, int64(1), r.AllocationsToday.Exceptions["opensky_error"])
}

func TestReport_EmptySlicesNotNil(t *testing.T) {
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}

	uc := newReportUC([]domain.Gate{gate}, nil, &fakeStatsReader{})
	r, err := uc.Execute(context.Background())
	require.NoError(t, err)

	// JSON marshalling must produce [] not null for empty slices.
	assert.NotNil(t, r.GatesUnderMaintenance)
	assert.NotNil(t, r.CurrentlyOccupied)
	assert.NotNil(t, r.AllocationsToday.Exceptions)
}
