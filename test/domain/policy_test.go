package domain_test

import (
	"testing"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	"github.com/stretchr/testify/assert"
)

// Anchor time for the proposed allocation window. Always UTC (NFR-8).
var (
	tT  = time.Date(2026, 4, 28, 10, 0, 0, 0, time.UTC) // T
	tD  = 90 * time.Minute                              // D = 1h30m
	tT2 = tT.Add(tD)                                    // T + D
)

func gateActive() domain.Gate {
	return domain.Gate{ID: "A1", Terminal: "A", Status: domain.GateStatusActive}
}

func gateInactive() domain.Gate {
	g := gateActive()
	g.Status = domain.GateStatusInactive
	return g
}

func withMaintenance(g domain.Gate, w ...domain.MaintenanceWindow) domain.Gate {
	g.Maintenance = append(g.Maintenance, w...)
	return g
}

func TestAssignmentPolicy_CanAssign(t *testing.T) {
	t.Parallel()

	type tc struct {
		name     string
		gate     domain.Gate
		existing []domain.Allocation
		wantErr  error
	}

	cases := []tc{
		{
			name:    "free active gate, no allocations",
			gate:    gateActive(),
			wantErr: nil,
		},
		{
			name:    "inactive gate fails fast",
			gate:    gateInactive(),
			wantErr: domain.ErrGateInactive,
		},
		{
			name: "maintenance window covers middle of [T, T+D)",
			gate: withMaintenance(gateActive(), domain.MaintenanceWindow{
				From: tT.Add(30 * time.Minute),
				To:   tT.Add(45 * time.Minute),
			}),
			wantErr: domain.ErrGateInMaintenance,
		},
		{
			name: "maintenance ending exactly at T is allowed (half-open)",
			gate: withMaintenance(gateActive(), domain.MaintenanceWindow{
				From: tT.Add(-2 * time.Hour),
				To:   tT,
			}),
			wantErr: nil,
		},
		{
			name: "maintenance starting exactly at T+D is allowed (half-open)",
			gate: withMaintenance(gateActive(), domain.MaintenanceWindow{
				From: tT2,
				To:   tT2.Add(2 * time.Hour),
			}),
			wantErr: nil,
		},
		{
			name: "scheduled allocation overlapping mid-window is rejected",
			gate: gateActive(),
			existing: []domain.Allocation{{
				GateID:        "A1",
				OccupiesFrom:  tT.Add(30 * time.Minute),
				OccupiesUntil: tT.Add(2 * time.Hour),
				Status:        domain.AllocationStatusScheduled,
			}},
			wantErr: domain.ErrGateOccupied,
		},
		{
			name: "allocation ending exactly at T is allowed (adjacency)",
			gate: gateActive(),
			existing: []domain.Allocation{{
				GateID:        "A1",
				OccupiesFrom:  tT.Add(-2 * time.Hour),
				OccupiesUntil: tT,
				Status:        domain.AllocationStatusScheduled,
			}},
			wantErr: nil,
		},
		{
			name: "allocation starting exactly at T+D is allowed (adjacency)",
			gate: gateActive(),
			existing: []domain.Allocation{{
				GateID:        "A1",
				OccupiesFrom:  tT2,
				OccupiesUntil: tT2.Add(2 * time.Hour),
				Status:        domain.AllocationStatusScheduled,
			}},
			wantErr: nil,
		},
		{
			name: "completed allocation overlapping window is ignored",
			gate: gateActive(),
			existing: []domain.Allocation{{
				GateID:        "A1",
				OccupiesFrom:  tT.Add(15 * time.Minute),
				OccupiesUntil: tT.Add(75 * time.Minute),
				Status:        domain.AllocationStatusCompleted,
			}},
			wantErr: nil,
		},
		{
			name: "multiple maintenance windows; one overlaps -> rejected",
			gate: withMaintenance(gateActive(),
				domain.MaintenanceWindow{
					From: tT.Add(-5 * time.Hour),
					To:   tT.Add(-4 * time.Hour),
				},
				domain.MaintenanceWindow{
					From: tT.Add(60 * time.Minute),
					To:   tT.Add(70 * time.Minute),
				},
			),
			wantErr: domain.ErrGateInMaintenance,
		},
		{
			name: "active allocation overlapping window is rejected (not just scheduled)",
			gate: gateActive(),
			existing: []domain.Allocation{{
				GateID:        "A1",
				OccupiesFrom:  tT.Add(45 * time.Minute),
				OccupiesUntil: tT.Add(120 * time.Minute),
				Status:        domain.AllocationStatusActive,
			}},
			wantErr: domain.ErrGateOccupied,
		},
	}

	policy := domain.AssignmentPolicy{}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			err := policy.CanAssign(c.gate, c.existing, tT, tT2)
			if c.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, c.wantErr)
		})
	}
}

// Quick sanity check that Allocation.Overlaps and MaintenanceWindow.Overlaps
// agree on the half-open boundary, just in case someone "fixes" one of them.
func TestOverlap_HalfOpenBoundaries(t *testing.T) {
	t.Parallel()

	a := domain.Allocation{
		OccupiesFrom:  tT.Add(-1 * time.Hour),
		OccupiesUntil: tT,
	}
	assert.False(t, a.Overlaps(tT, tT2), "allocation ending at T must not overlap [T, T+D)")

	m := domain.MaintenanceWindow{From: tT2, To: tT2.Add(time.Hour)}
	assert.False(t, m.Overlaps(tT, tT2), "maintenance starting at T+D must not overlap [T, T+D)")
}
