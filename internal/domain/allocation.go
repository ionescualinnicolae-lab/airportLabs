package domain

import "time"

// AllocationStatus tracks the lifecycle of an allocation. Only non-completed
// allocations are considered when checking for conflicts.
type AllocationStatus string

const (
	AllocationStatusScheduled AllocationStatus = "scheduled"
	AllocationStatusActive    AllocationStatus = "active"
	AllocationStatusCompleted AllocationStatus = "completed"
)

// Allocation pins a Flight to a Gate over [OccupiesFrom, OccupiesUntil).
// The unique compound index (GateID, OccupiesFrom) is the atomicity primitive
// that guards against double-allocation on the same gate (ADR-1).
type Allocation struct {
	ID            string
	GateID        string
	FlightICAO24  string
	Callsign      string
	OccupiesFrom  time.Time
	OccupiesUntil time.Time
	Status        AllocationStatus
	ObservedAt    time.Time
	CreatedAt     time.Time
}

// Overlaps reports whether this allocation conflicts with the proposed
// window [from, to) using half-open semantics (adjacent ⇒ non-overlap).
func (a Allocation) Overlaps(from, to time.Time) bool {
	return a.OccupiesFrom.Before(to) && a.OccupiesUntil.After(from)
}
