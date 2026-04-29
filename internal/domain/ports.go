package domain

import (
	"context"
	"time"
)

// GateRepository persists and fetches Gate aggregates.
// Implementations live in infrastructure; only typed values cross the boundary
// (NFR-7), so callers never see bson.M, mongo.Cursor, or any driver type.
type GateRepository interface {
	FindAllActive(ctx context.Context) ([]Gate, error)
	FindByID(ctx context.Context, id string) (*Gate, error)
}

// AllocationRepository persists and fetches Allocation aggregates.
// Create returns ErrDuplicateAllocation on a unique-index violation; this is
// the atomicity contract relied on by the allocator (ADR-1).
type AllocationRepository interface {
	FindOverlapping(ctx context.Context, gateID string, from, to time.Time) ([]Allocation, error)
	FindAllActive(ctx context.Context) ([]Allocation, error)
	FindByFlight(ctx context.Context, icao24 string, observedAt time.Time) (*Allocation, error)
	Create(ctx context.Context, a Allocation) error
}

// FlightSource yields arrivals for a given airport over [from, to).
// The interval must lie within a single UTC calendar day (CONS-2); the
// concrete OpenSky implementation clamps automatically.
type FlightSource interface {
	GetArrivals(ctx context.Context, airport string, from, to time.Time) ([]Flight, error)
}
