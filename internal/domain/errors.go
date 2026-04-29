package domain

import "errors"

// Sentinel errors are matched at call sites with errors.Is.
// Stringly-typed comparisons are forbidden (NFR-1).
var (
	ErrGateInactive        = errors.New("gate is inactive")
	ErrGateInMaintenance   = errors.New("gate is under maintenance during requested window")
	ErrGateOccupied        = errors.New("gate is occupied during requested window")
	ErrNoFreeGate          = errors.New("no free gate could host this flight")
	ErrDuplicateAllocation = errors.New("flight already allocated for this observation timestamp")
	ErrGateNotFound        = errors.New("gate not found")
	ErrAllocationNotFound  = errors.New("allocation not found")
)
