package application

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// ---- fakes -----------------------------------------------------------------

type fakeFlightSource struct {
	flights []domain.Flight
}

func (f *fakeFlightSource) GetArrivals(_ context.Context, _ string, _, _ time.Time) ([]domain.Flight, error) {
	return f.flights, nil
}

type fakeGateRepo struct {
	gates []domain.Gate
}

func (r *fakeGateRepo) FindAllActive(_ context.Context) ([]domain.Gate, error) {
	return r.gates, nil
}

func (r *fakeGateRepo) FindByID(_ context.Context, id string) (*domain.Gate, error) {
	for _, g := range r.gates {
		if g.ID == id {
			cp := g
			return &cp, nil
		}
	}
	return nil, domain.ErrGateNotFound
}

type fakeAllocationRepo struct {
	allocations []domain.Allocation
	// createErrs is consumed one-by-one on each Create call.
	// A nil entry means "succeed on this call".
	createErrs []error
}

func (r *fakeAllocationRepo) FindOverlapping(_ context.Context, gateID string, from, to time.Time) ([]domain.Allocation, error) {
	var out []domain.Allocation
	for _, a := range r.allocations {
		if a.GateID == gateID && a.Status != domain.AllocationStatusCompleted && a.Overlaps(from, to) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (r *fakeAllocationRepo) FindAllActive(_ context.Context) ([]domain.Allocation, error) {
	return r.allocations, nil
}

func (r *fakeAllocationRepo) FindByFlight(_ context.Context, icao24 string, observedAt time.Time) (*domain.Allocation, error) {
	for _, a := range r.allocations {
		if a.FlightICAO24 == icao24 && a.ObservedAt.Equal(observedAt) {
			cp := a
			return &cp, nil
		}
	}
	return nil, nil
}

func (r *fakeAllocationRepo) Create(_ context.Context, a domain.Allocation) error {
	if len(r.createErrs) > 0 {
		err := r.createErrs[0]
		r.createErrs = r.createErrs[1:]
		if err != nil {
			return err
		}
	}
	r.allocations = append(r.allocations, a)
	return nil
}

type fakeStatsRecorder struct {
	successCount int
	exceptions   map[string]int
}

func (s *fakeStatsRecorder) IncAllocationSuccess(_ context.Context) { s.successCount++ }
func (s *fakeStatsRecorder) IncAllocationException(_ context.Context, reason string) {
	if s.exceptions == nil {
		s.exceptions = make(map[string]int)
	}
	s.exceptions[reason]++
}

// ---- helpers ---------------------------------------------------------------

func newUC(flights []domain.Flight, gates []domain.Gate, allocRepo *fakeAllocationRepo, stats *fakeStatsRecorder) *AllocateFlightsUseCase {
	return NewAllocateFlightsUseCase(
		&fakeFlightSource{flights: flights},
		&fakeGateRepo{gates: gates},
		allocRepo,
		stats,
		90*time.Minute,
		2*time.Hour,
		discardLogger(),
	)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(nopWriter{}, nil))
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// anchorTime is a fixed UTC instant used to build deterministic test data.
func anchorTime() time.Time {
	return time.Date(2026, 4, 28, 10, 0, 0, 0, time.UTC)
}

// ---- tests -----------------------------------------------------------------

// Test 1: single free gate → allocated; success counter incremented.
func TestAllocateFlights_SingleFreeGate(t *testing.T) {
	T := anchorTime()
	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}

	repo := &fakeAllocationRepo{}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, []domain.Gate{gate}, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Fetched)
	assert.Equal(t, 1, res.Allocated)
	assert.Equal(t, 0, res.SkippedIdempotent)
	assert.Equal(t, 1, stats.successCount)
	require.Len(t, repo.allocations, 1)
	assert.Equal(t, "A1", repo.allocations[0].GateID)
	assert.Equal(t, "abc123", repo.allocations[0].FlightICAO24)
}

// Test 2a: all gates occupied (none under maintenance) → no_free_gate exception.
func TestAllocateFlights_NoFreeGate(t *testing.T) {
	T := anchorTime()
	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	// A1 occupied, A2 inactive — neither is under maintenance.
	gates := []domain.Gate{
		{ID: "A1", Status: domain.GateStatusInactive},
		{ID: "A2", Status: domain.GateStatusInactive},
	}

	repo := &fakeAllocationRepo{}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, gates, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 0, res.Allocated)
	assert.Equal(t, 1, res.Exceptions["no_free_gate"])
	assert.Equal(t, 0, stats.successCount)
	assert.Equal(t, 1, stats.exceptions["no_free_gate"])
	assert.Empty(t, repo.allocations)
}

// Test 2b: A1 inactive, A2 under maintenance → gate_in_maintenance exception (not no_free_gate).
func TestAllocateFlights_GateInMaintenance(t *testing.T) {
	T := anchorTime()
	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gates := []domain.Gate{
		{ID: "A1", Status: domain.GateStatusInactive},
		{
			ID:     "A2",
			Status: domain.GateStatusActive,
			Maintenance: []domain.MaintenanceWindow{
				{From: T.Add(-1 * time.Hour), To: T.Add(3 * time.Hour)},
			},
		},
	}

	repo := &fakeAllocationRepo{}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, gates, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 0, res.Allocated)
	assert.Equal(t, 1, res.Exceptions["gate_in_maintenance"])
	assert.Equal(t, 0, res.Exceptions["no_free_gate"])
	assert.Equal(t, 0, stats.successCount)
	assert.Equal(t, 1, stats.exceptions["gate_in_maintenance"])
	assert.Equal(t, 0, stats.exceptions["no_free_gate"])
	assert.Empty(t, repo.allocations)
}

// Test 3: source returns same (icao24, lastSeen) twice → only one allocation created.
func TestAllocateFlights_DuplicateFlightsFromSource(t *testing.T) {
	T := anchorTime()
	dup := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}

	repo := &fakeAllocationRepo{}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{dup, dup}, []domain.Gate{gate}, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 2, res.Fetched)
	assert.Equal(t, 1, res.Allocated)
	assert.Equal(t, 1, res.SkippedIdempotent)
	assert.Len(t, repo.allocations, 1)
}

// Test 4: idempotency — running Execute twice with the same flights produces
// no new allocations on the second run.
func TestAllocateFlights_Idempotency(t *testing.T) {
	T := anchorTime()
	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gate := domain.Gate{ID: "A1", Status: domain.GateStatusActive}

	repo := &fakeAllocationRepo{}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, []domain.Gate{gate}, repo, stats)

	// First run.
	res1, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 1, res1.Allocated)

	// Second run — same flights; existing allocation found → skip.
	res2, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 0, res2.Allocated)
	assert.Equal(t, 1, res2.SkippedIdempotent)
	assert.Len(t, repo.allocations, 1) // still only one allocation in the repo
}

// Test 5: best-fit selection — 3 free gates with different next-allocation
// gaps; the gate with the smallest gap wins.
//
//	Gate A1: next allocation starts 1h after window end (gap=1h)
//	Gate B1: next allocation starts 30min after window end (gap=30min) ← best
//	Gate C1: no future allocations (gap=∞)
func TestAllocateFlights_BestFitSelection(t *testing.T) {
	T := anchorTime()
	occupiesTo := T.Add(90 * time.Minute)

	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gates := []domain.Gate{
		{ID: "A1", Status: domain.GateStatusActive},
		{ID: "B1", Status: domain.GateStatusActive},
		{ID: "C1", Status: domain.GateStatusActive},
	}

	// Pre-existing future allocations that define the scores.
	preExisting := []domain.Allocation{
		{
			GateID:        "A1",
			FlightICAO24:  "past1",
			OccupiesFrom:  occupiesTo.Add(1 * time.Hour),
			OccupiesUntil: occupiesTo.Add(3 * time.Hour),
			Status:        domain.AllocationStatusScheduled,
			ObservedAt:    T.Add(-2 * time.Hour),
		},
		{
			GateID:        "B1",
			FlightICAO24:  "past2",
			OccupiesFrom:  occupiesTo.Add(30 * time.Minute),
			OccupiesUntil: occupiesTo.Add(2 * time.Hour),
			Status:        domain.AllocationStatusScheduled,
			ObservedAt:    T.Add(-2 * time.Hour),
		},
		// C1 has no future allocation → score = +∞
	}

	repo := &fakeAllocationRepo{allocations: preExisting}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, gates, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Allocated)

	// Find the newly created allocation (not a pre-existing one).
	var newAlloc *domain.Allocation
	for _, a := range repo.allocations {
		if a.FlightICAO24 == "abc123" {
			cp := a
			newAlloc = &cp
			break
		}
	}
	require.NotNil(t, newAlloc, "new allocation must exist")
	assert.Equal(t, "B1", newAlloc.GateID, "best-fit: gate with smallest gap (30min) must be selected")
}

// Test 6: race simulation — first Create call returns ErrDuplicateAllocation,
// second succeeds; allocator retries and the result is success.
func TestAllocateFlights_RaceRetrySucceeds(t *testing.T) {
	T := anchorTime()
	flight := domain.Flight{ICAO24: "abc123", Callsign: "LH100", LastSeen: T}
	gates := []domain.Gate{
		{ID: "A1", Status: domain.GateStatusActive},
		{ID: "B1", Status: domain.GateStatusActive},
	}

	// Fail on first Create (A1 raced away), succeed on second (B1).
	repo := &fakeAllocationRepo{
		createErrs: []error{domain.ErrDuplicateAllocation, nil},
	}
	stats := &fakeStatsRecorder{}
	uc := newUC([]domain.Flight{flight}, gates, repo, stats)

	res, err := uc.Execute(context.Background(), "EDDF")
	require.NoError(t, err)
	assert.Equal(t, 1, res.Allocated)
	assert.Equal(t, 1, stats.successCount)
	assert.Empty(t, stats.exceptions)
	require.Len(t, repo.allocations, 1) // one allocation persisted (on B1)
}
