// Package application contains the use cases that orchestrate domain logic
// through the repository and source ports. It imports only the domain and
// standard library — no infrastructure packages cross this boundary (NFR-7).
package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// StatsRecorder is the application's view of the stats sink. Defining the
// interface here (not in infrastructure/redis) keeps this package
// infrastructure-free. The concrete redis.StatsRecorder satisfies it.
type StatsRecorder interface {
	IncAllocationSuccess(ctx context.Context)
	IncAllocationException(ctx context.Context, reason string)
}

// Result summarises one Execute cycle for logging and observability.
type Result struct {
	Fetched           int
	Allocated         int
	SkippedIdempotent int
	Exceptions        map[string]int
}

// farFuture is used as the upper bound when scanning for future allocations
// to compute the best-fit score. year 9999 is safely beyond any real data.
var farFuture = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// AllocateFlightsUseCase fetches arrivals from the FlightSource and attempts
// to assign each to a free gate using best-fit selection.
type AllocateFlightsUseCase struct {
	flights  domain.FlightSource
	gates    domain.GateRepository
	allocs   domain.AllocationRepository
	stats    StatsRecorder
	policy   domain.AssignmentPolicy
	duration time.Duration
	lookback time.Duration
	logger   *slog.Logger
	nowFn    func() time.Time
}

// NewAllocateFlightsUseCase wires all dependencies for the allocator.
// duration is how long a gate is blocked per flight; lookback is how far
// back in time to search for arrivals on each tick.
func NewAllocateFlightsUseCase(
	flights domain.FlightSource,
	gates domain.GateRepository,
	allocs domain.AllocationRepository,
	stats StatsRecorder,
	duration, lookback time.Duration,
	logger *slog.Logger,
) *AllocateFlightsUseCase {
	return &AllocateFlightsUseCase{
		flights:  flights,
		gates:    gates,
		allocs:   allocs,
		stats:    stats,
		policy:   domain.AssignmentPolicy{},
		duration: duration,
		lookback: lookback,
		logger:   logger,
		nowFn:    time.Now,
	}
}

// WithNow replaces the clock function used by Execute. Intended for deterministic tests.
func (u *AllocateFlightsUseCase) WithNow(fn func() time.Time) *AllocateFlightsUseCase {
	u.nowFn = fn
	return u
}

// Execute runs one allocation cycle for airport. It is designed to be called
// from the gocron tick while holding the Redlock. now is computed once at the
// start so all time comparisons within the cycle are consistent.
func (u *AllocateFlightsUseCase) Execute(ctx context.Context, airport string) (Result, error) {
	now := u.nowFn().UTC()
	windowFrom := now.Add(-u.lookback)

	u.logger.Info("allocation cycle starting",
		"airport", airport,
		"search_window_from", windowFrom.Format("2006-01-02 15:04 UTC"),
		"search_window_to", now.Format("2006-01-02 15:04 UTC"),
		"lookback", u.lookback.String(),
	)

	res := Result{Exceptions: make(map[string]int)}

	arrivals, err := u.flights.GetArrivals(ctx, airport, windowFrom, now)
	if err != nil {
		u.stats.IncAllocationException(ctx, "opensky_error")
		res.Exceptions["opensky_error"]++
		u.logger.Error("opensky fetch failed", "airport", airport, "error", err)
		return res, nil
	}
	res.Fetched = len(arrivals)

	u.logger.Info("arrivals retrieved, processing",
		"airport", airport,
		"flight_count", len(arrivals),
	)

	for _, f := range arrivals {
		u.logger.Debug("processing flight", "icao24", f.ICAO24, "callsign", f.Callsign)

		// Step 1: idempotency — skip flights already allocated in a prior tick.
		existing, err := u.allocs.FindByFlight(ctx, f.ICAO24, f.ObservedAt())
		if err != nil {
			return res, fmt.Errorf("idempotency check for %s: %w", f.ICAO24, err)
		}
		if existing != nil {
			u.logger.Debug("flight already assigned in a previous cycle, skipping",
				"icao24", f.ICAO24,
				"callsign", f.Callsign,
				"gate", existing.GateID,
			)
			res.SkippedIdempotent++
			continue
		}

		reason, err := u.allocateFlight(ctx, f)
		if err != nil {
			return res, err
		}
		if reason == "" {
			res.Allocated++
		} else {
			u.logger.Warn("could not assign a gate to flight",
				"icao24", f.ICAO24,
				"callsign", f.Callsign,
				"reason", reason,
			)
			res.Exceptions[reason]++
		}
	}

	u.logger.Info("allocation cycle complete",
		"airport", airport,
		"query_from", windowFrom.Format(time.RFC3339),
		"query_to", now.Format(time.RFC3339),
		"fetched", res.Fetched,
		"allocated", res.Allocated,
		"skipped_already_assigned", res.SkippedIdempotent,
		"exceptions", res.Exceptions,
	)
	return res, nil
}

// allocateFlight runs the best-fit gate selection and the write-with-retry
// for a single flight. Returns ("", nil) on success, (reason, nil) on a
// business exception, or ("", err) on an infrastructure error.
func (u *AllocateFlightsUseCase) allocateFlight(ctx context.Context, f domain.Flight) (string, error) {
	occupiesFrom := f.ObservedAt()
	occupiesTo := occupiesFrom.Add(u.duration)

	u.logger.Info("searching for available gate",
		"icao24", f.ICAO24,
		"callsign", f.Callsign,
		"slot_from", occupiesFrom.Format("2006-01-02 15:04 UTC"),
		"slot_to", occupiesTo.Format("2006-01-02 15:04 UTC"),
		"slot_duration", u.duration.String(),
	)

	// Steps 3–4: gather eligible gates and compute best-fit scores.
	activeGates, err := u.gates.FindAllActive(ctx)
	if err != nil {
		return "", fmt.Errorf("fetching active gates: %w", err)
	}

	u.logger.Debug("evaluating active gates",
		"icao24", f.ICAO24,
		"gate_count", len(activeGates),
	)

	type candidate struct {
		gate  domain.Gate
		score time.Duration // smaller gap to next allocation = better fit
	}
	var candidates []candidate
	maintenanceRejected := false

	for _, g := range activeGates {
		overlapping, err := u.allocs.FindOverlapping(ctx, g.ID, occupiesFrom, occupiesTo)
		if err != nil {
			return "", fmt.Errorf("finding overlapping allocations on gate %s: %w", g.ID, err)
		}
		if err := u.policy.CanAssign(g, overlapping, occupiesFrom, occupiesTo); err != nil {
			if errors.Is(err, domain.ErrGateInMaintenance) {
				maintenanceRejected = true
			}
			u.logger.Debug("gate not eligible",
				"gate", g.ID,
				"icao24", f.ICAO24,
				"reason", err.Error(),
			)
			continue // gate not eligible
		}

		// Best-fit score = gap between occupiesTo and the closest future
		// allocation on this gate. +∞ for gates with nothing scheduled after.
		future, err := u.allocs.FindOverlapping(ctx, g.ID, occupiesTo, farFuture)
		if err != nil {
			return "", fmt.Errorf("finding future allocations on gate %s: %w", g.ID, err)
		}
		score := time.Duration(math.MaxInt64)
		for _, a := range future {
			if a.OccupiesFrom.Before(occupiesTo) {
				continue // allocation started before T+D; not a "next" slot
			}
			if gap := a.OccupiesFrom.Sub(occupiesTo); gap < score {
				score = gap
			}
		}

		u.logger.Debug("gate eligible",
			"gate", g.ID,
			"icao24", f.ICAO24,
			"fit_gap", formatFitScore(score),
		)
		candidates = append(candidates, candidate{gate: g, score: score})
	}

	// Step 7 path: no free gate at all.
	if len(candidates) == 0 {
		u.logger.Info("no available gate found for flight",
			"icao24", f.ICAO24,
			"callsign", f.Callsign,
			"slot_from", occupiesFrom.Format("2006-01-02 15:04 UTC"),
			"slot_to", occupiesTo.Format("2006-01-02 15:04 UTC"),
			"maintenance_rejected", maintenanceRejected,
		)
		if maintenanceRejected {
			u.stats.IncAllocationException(ctx, "gate_in_maintenance")
			return "gate_in_maintenance", nil
		}
		u.stats.IncAllocationException(ctx, "no_free_gate")
		return "no_free_gate", nil
	}

	// Step 5: sort by score ascending (best-fit first).
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].score < candidates[j].score
	})

	u.logger.Info("gate candidates ranked, attempting assignment",
		"icao24", f.ICAO24,
		"callsign", f.Callsign,
		"eligible_gates", len(candidates),
		"best_gate", candidates[0].gate.ID,
		"best_fit_gap", formatFitScore(candidates[0].score),
	)

	// Step 6: attempt to insert, retrying on duplicate-key (race condition).
	createdAt := time.Now().UTC()
	for _, c := range candidates {
		alloc := domain.Allocation{
			GateID:        c.gate.ID,
			FlightICAO24:  f.ICAO24,
			Callsign:      f.Callsign,
			OccupiesFrom:  occupiesFrom,
			OccupiesUntil: occupiesTo,
			Status:        domain.AllocationStatusScheduled,
			ObservedAt:    f.ObservedAt(),
			CreatedAt:     createdAt,
		}
		if err := u.allocs.Create(ctx, alloc); err == nil {
			u.logger.Info("gate assigned to flight",
				"gate", c.gate.ID,
				"icao24", f.ICAO24,
				"callsign", f.Callsign,
				"occupies_from", occupiesFrom.Format("2006-01-02 15:04 UTC"),
				"occupies_until", occupiesTo.Format("2006-01-02 15:04 UTC"),
			)
			u.stats.IncAllocationSuccess(ctx)
			return "", nil
		} else if errors.Is(err, domain.ErrDuplicateAllocation) {
			u.logger.Debug("gate taken by concurrent instance, trying next candidate",
				"gate", c.gate.ID,
				"icao24", f.ICAO24,
			)
			continue // another replica won the race; try next candidate
		} else {
			return "", fmt.Errorf("creating allocation on gate %s: %w", c.gate.ID, err)
		}
	}

	// All candidates were taken by concurrent replicas.
	u.logger.Warn("all candidate gates were taken by a concurrent instance",
		"icao24", f.ICAO24,
		"callsign", f.Callsign,
		"candidates_tried", len(candidates),
	)
	u.stats.IncAllocationException(ctx, "all_candidates_raced")
	return "all_candidates_raced", nil
}

// formatFitScore converts the best-fit gap score to a human-readable string.
// math.MaxInt64 means no following flight is scheduled (gate is free after slot).
func formatFitScore(d time.Duration) string {
	if d == time.Duration(math.MaxInt64) {
		return "gate free after slot"
	}
	return d.Round(time.Minute).String()
}
