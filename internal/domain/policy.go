package domain

import "time"

// AssignmentPolicy decides whether a Gate can host a Flight over a window.
// The type is a value type with no fields so callers may zero-allocate it
// at composition time and share it across goroutines.
type AssignmentPolicy struct{}

// CanAssign is the single, pure decision function for allocation.
// Same inputs always yield the same output: it never reads the clock,
// never performs I/O, and treats `existing` as the full set of allocations
// to consider on `gate` (the caller is responsible for fetching them).
//
// Order of checks (REQ-FR-3, ADR-10):
//  1. Gate must be active.
//  2. Gate must not be under maintenance during [from, to).
//  3. No non-completed allocation may overlap [from, to).
//
// On the first failure the corresponding sentinel is returned. On success
// the function returns nil.
func (AssignmentPolicy) CanAssign(
	gate Gate,
	existing []Allocation,
	from, to time.Time,
) error {
	if gate.Status != GateStatusActive {
		return ErrGateInactive
	}
	if gate.IsUnderMaintenance(from, to) {
		return ErrGateInMaintenance
	}
	for _, a := range existing {
		if a.Status == AllocationStatusCompleted {
			continue
		}
		if a.Overlaps(from, to) {
			return ErrGateOccupied
		}
	}
	return nil
}
