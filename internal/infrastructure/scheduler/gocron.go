// Package scheduler wires the two cron jobs (allocator + reporter) into a
// gocron engine. The allocator is wrapped in a Redlock so only one replica
// runs it per interval; the reporter is read-only and needs no lock.
package scheduler

import (
	"context"
	"fmt"
	"log/slog"

	gocron "github.com/go-co-op/gocron/v2"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/application"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
)

// Scheduler owns the gocron engine and the two periodic jobs.
type Scheduler struct {
	s         gocron.Scheduler
	allocator *application.AllocateFlightsUseCase
	reporter  *application.ReportStatsUseCase
	lock      *redisinfra.SchedulerLock
	cfg       *config.Config
	logger    *slog.Logger
}

// New creates the gocron engine and returns a Scheduler ready to be started.
// No jobs are registered until Start is called.
func New(
	allocator *application.AllocateFlightsUseCase,
	reporter *application.ReportStatsUseCase,
	lock *redisinfra.SchedulerLock,
	cfg *config.Config,
	logger *slog.Logger,
) (*Scheduler, error) {
	s, err := gocron.NewScheduler()
	if err != nil {
		return nil, fmt.Errorf("creating gocron scheduler: %w", err)
	}
	return &Scheduler{
		s:         s,
		allocator: allocator,
		reporter:  reporter,
		lock:      lock,
		cfg:       cfg,
		logger:    logger,
	}, nil
}

// Start registers the allocator and reporter jobs, then starts the gocron
// engine in the background. The caller should block on <-ctx.Done() and
// then call Shutdown to drain in-flight jobs.
func (sch *Scheduler) Start(ctx context.Context) error {
	airport := sch.cfg.OpenSky.AirportICAO

	if _, err := sch.s.NewJob(
		gocron.DurationJob(sch.cfg.Cron.AllocatorInterval),
		gocron.NewTask(func() { sch.runAllocator(ctx, airport) }),
	); err != nil {
		return fmt.Errorf("registering allocator job: %w", err)
	}

	if _, err := sch.s.NewJob(
		gocron.DurationJob(sch.cfg.Cron.ReporterInterval),
		gocron.NewTask(func() { sch.runReporter(ctx) }),
	); err != nil {
		return fmt.Errorf("registering reporter job: %w", err)
	}

	sch.s.Start()
	sch.logger.Info("scheduler started",
		"airport", airport,
		"allocator_interval", sch.cfg.Cron.AllocatorInterval.String(),
		"reporter_interval", sch.cfg.Cron.ReporterInterval.String(),
	)
	return nil
}

// Shutdown stops the gocron engine and waits for any in-flight job to finish.
func (sch *Scheduler) Shutdown(ctx context.Context) error {
	return sch.s.ShutdownWithContext(ctx)
}

// runAllocator is the allocator job body. It acquires the Redlock so only
// one replica runs per interval, then delegates to the use case.
func (sch *Scheduler) runAllocator(ctx context.Context, airport string) {
	tickCtx, cancel := context.WithTimeout(ctx, sch.cfg.Cron.AllocatorInterval)
	defer cancel()

	sch.logger.Debug("allocator tick: attempting to acquire distributed lock",
		"airport", airport,
		"lock_ttl", sch.cfg.Redis.LockTTL.String(),
	)

	executed := false
	if err := sch.lock.WithLock(tickCtx, "scheduler:allocator", sch.cfg.Redis.LockTTL, func() error {
		executed = true
		_, err := sch.allocator.Execute(tickCtx, airport)
		return err
	}); err != nil {
		sch.logger.Error("allocator tick failed", "error", err)
	} else if !executed {
		sch.logger.Info("allocator tick skipped: lock is held by another running instance")
	}
}

// runReporter is the reporter job body. It is read-only and needs no lock.
func (sch *Scheduler) runReporter(ctx context.Context) {
	tickCtx, cancel := context.WithTimeout(ctx, sch.cfg.Cron.ReporterInterval)
	defer cancel()

	sch.logger.Debug("reporter tick: building airport status snapshot")

	r, err := sch.reporter.Execute(tickCtx)
	if err != nil {
		sch.logger.Error("reporter tick failed", "error", err)
		return
	}
	sch.logger.Info("reporter tick", slog.Any("report", r))
}
