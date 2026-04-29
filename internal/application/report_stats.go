package application

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
)

// StatsReader is the application's view of the stats source. The concrete
// redis.StatsRecorder satisfies both StatsRecorder and StatsReader.
type StatsReader interface {
	GetTodayCounters(ctx context.Context) (success int64, exceptions map[string]int64, err error)
}

// --- Report types -----------------------------------------------------------

// Report is the JSON-serialisable snapshot emitted by the reporter cron and
// the `report` CLI command. Fields match REQ-FR-4 and README §10.1.
type Report struct {
	GeneratedAt           time.Time             `json:"generatedAt"`
	Airport               string                `json:"airport"`
	TotalGates            int                   `json:"totalGates"`
	ActiveGates           int                   `json:"activeGates"`
	GatesCurrentlyFree    int                   `json:"gatesCurrentlyFree"`
	GatesCurrentlyBusy    int                   `json:"gatesCurrentlyBusy"`
	GatesUnderMaintenance []GateMaintenanceInfo `json:"gatesUnderMaintenance"`
	AllocationsToday      AllocationsTodayInfo  `json:"allocationsToday"`
	ActiveAllocations     int                   `json:"activeAllocations"`
	ScheduledAllocations  int                   `json:"scheduledAllocations"`
	CurrentlyOccupied     []OccupiedGateInfo    `json:"currentlyOccupied"`
}

// GateMaintenanceInfo describes a gate that has at least one maintenance
// window overlapping the current moment.
type GateMaintenanceInfo struct {
	GateID  string                  `json:"gateId"`
	Windows []MaintenanceWindowInfo `json:"windows"`
}

// MaintenanceWindowInfo is a serialisable projection of domain.MaintenanceWindow.
// Defined here (not in domain) so we can add JSON tags without polluting the
// pure domain package.
type MaintenanceWindowInfo struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// AllocationsTodayInfo holds the daily counters from Redis.
type AllocationsTodayInfo struct {
	Success    int64            `json:"success"`
	Exceptions map[string]int64 `json:"exceptions"`
}

// OccupiedGateInfo is a gate that is currently pinned to a flight.
type OccupiedGateInfo struct {
	GateID string    `json:"gateId"`
	Flight string    `json:"flight"` // callsign
	Until  time.Time `json:"until"`
}

// --- Use case ---------------------------------------------------------------

// ReportStatsUseCase assembles the Report snapshot read by the `report`
// command and logged periodically by the reporter cron.
type ReportStatsUseCase struct {
	gates   domain.GateRepository
	allocs  domain.AllocationRepository
	stats   StatsReader
	airport string
	logger  *slog.Logger
}

// NewReportStatsUseCase wires the reporter. airport is included in the
// Report's `airport` field so consumers know which airport is being tracked.
func NewReportStatsUseCase(
	gates domain.GateRepository,
	allocs domain.AllocationRepository,
	stats StatsReader,
	airport string,
	logger *slog.Logger,
) *ReportStatsUseCase {
	return &ReportStatsUseCase{
		gates:   gates,
		allocs:  allocs,
		stats:   stats,
		airport: airport,
		logger:  logger,
	}
}

// Execute builds and returns the current Report snapshot. It is read-only
// and safe to call at any time without a lock.
func (u *ReportStatsUseCase) Execute(ctx context.Context) (Report, error) {
	now := time.Now().UTC()

	allGates, err := u.gates.FindAllActive(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("fetching active gates: %w", err)
	}

	activeAllocs, err := u.allocs.FindAllActive(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("fetching active allocations: %w", err)
	}

	success, exceptions, err := u.stats.GetTodayCounters(ctx)
	if err != nil {
		return Report{}, fmt.Errorf("fetching today counters: %w", err)
	}
	if exceptions == nil {
		exceptions = make(map[string]int64)
	}

	// Gates currently under maintenance.
	var underMaintenance []GateMaintenanceInfo
	for _, g := range allGates {
		if !g.IsUnderMaintenance(now, now.Add(time.Nanosecond)) {
			continue
		}
		info := GateMaintenanceInfo{GateID: g.ID}
		for _, w := range g.Maintenance {
			if w.Overlaps(now, now.Add(time.Nanosecond)) {
				info.Windows = append(info.Windows, MaintenanceWindowInfo{From: w.From, To: w.To})
			}
		}
		underMaintenance = append(underMaintenance, info)
	}
	if underMaintenance == nil {
		underMaintenance = []GateMaintenanceInfo{}
	}

	// Allocations currently occupying a gate (OccupiesFrom <= now < OccupiesUntil)
	// and allocations scheduled for the future (OccupiesFrom > now).
	var occupied []OccupiedGateInfo
	scheduledCount := 0
	for _, a := range activeAllocs {
		if !a.OccupiesFrom.After(now) && a.OccupiesUntil.After(now) {
			occupied = append(occupied, OccupiedGateInfo{
				GateID: a.GateID,
				Flight: a.Callsign,
				Until:  a.OccupiesUntil,
			})
		} else if a.OccupiesFrom.After(now) {
			scheduledCount++
		}
	}
	if occupied == nil {
		occupied = []OccupiedGateInfo{}
	}

	activeGates := len(allGates) - len(underMaintenance)
	r := Report{
		GeneratedAt:           now,
		Airport:               u.airport,
		TotalGates:            len(allGates),
		ActiveGates:           activeGates,
		GatesCurrentlyFree:    activeGates - len(occupied),
		GatesCurrentlyBusy:    len(occupied),
		GatesUnderMaintenance: underMaintenance,
		AllocationsToday: AllocationsTodayInfo{
			Success:    success,
			Exceptions: exceptions,
		},
		ActiveAllocations:    len(occupied),
		ScheduledAllocations: scheduledCount,
		CurrentlyOccupied:    occupied,
	}

	u.logger.Info("reporter cycle complete",
		"airport", u.airport,
		"total_gates", r.TotalGates,
		"active_gates", r.ActiveGates,
		"gates_free", r.GatesCurrentlyFree,
		"gates_busy", r.GatesCurrentlyBusy,
		"under_maintenance", len(underMaintenance),
		"active_allocations", r.ActiveAllocations,
		"scheduled_allocations", r.ScheduledAllocations,
	)
	return r, nil
}
