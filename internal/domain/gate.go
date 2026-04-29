package domain

import "time"

// GateStatus is the operational state of a gate, set by an operator.
// Only `active` gates are eligible for allocation.
type GateStatus string

const (
	GateStatusActive   GateStatus = "active"
	GateStatusInactive GateStatus = "inactive"
)

// MaintenanceWindow blocks a gate over a half-open interval [From, To).
// Adjacent windows are intentionally non-overlapping (see ADR-10).
type MaintenanceWindow struct {
	From   time.Time
	To     time.Time
	Reason string
}

// Overlaps reports whether the maintenance window intersects [from, to)
// using half-open semantics: m and [from,to) share at least one instant.
func (m MaintenanceWindow) Overlaps(from, to time.Time) bool {
	return m.From.Before(to) && m.To.After(from)
}

// Gate is a parking position at the airport. Maintenance is modeled as a
// list of windows attached to the gate document so a single read returns
// everything needed for the policy.
type Gate struct {
	ID          string
	Terminal    string
	Status      GateStatus
	Maintenance []MaintenanceWindow
}

// IsUnderMaintenance reports whether any maintenance window on this gate
// overlaps [from, to).
func (g Gate) IsUnderMaintenance(from, to time.Time) bool {
	for _, w := range g.Maintenance {
		if w.Overlaps(from, to) {
			return true
		}
	}
	return false
}
