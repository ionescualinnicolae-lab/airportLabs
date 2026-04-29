package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/application"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
	openskyinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/opensky"
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
	schedulerinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/scheduler"
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the allocator + reporter scheduler (blocks until SIGINT/SIGTERM)",
	RunE:  runServe,
}

func runServe(cmd *cobra.Command, _ []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	logger := buildLogger(cfg.LogLevel)

	mongoClient, db, err := mongoinfra.Connect(ctx, cfg.Mongo)
	if err != nil {
		return fmt.Errorf("connecting to mongo: %w", err)
	}

	rdb, err := redisinfra.New(cfg.Redis)
	if err != nil {
		_ = mongoClient.Disconnect(context.Background())
		return fmt.Errorf("connecting to redis: %w", err)
	}

	lock := redisinfra.NewSchedulerLock(rdb)
	stats := redisinfra.NewStatsRecorder(rdb)

	flightSrc := openskyinfra.NewCachedClient(
		openskyinfra.New(cfg, logger),
		rdb,
		cfg.Redis.OpenSkyCacheTTL,
		logger,
	)
	gateRepo := mongoinfra.NewGateRepository(db)
	allocRepo := mongoinfra.NewAllocationRepository(db)

	allocateUC := application.NewAllocateFlightsUseCase(
		flightSrc, gateRepo, allocRepo, stats,
		cfg.Allocation.Duration, cfg.OpenSky.LookbackWindow,
		logger,
	)
	reportUC := application.NewReportStatsUseCase(
		gateRepo, allocRepo, stats, cfg.OpenSky.AirportICAO, logger,
	)

	sched, err := schedulerinfra.New(allocateUC, reportUC, lock, cfg, logger)
	if err != nil {
		return fmt.Errorf("building scheduler: %w", err)
	}
	if err := sched.Start(ctx); err != nil {
		return fmt.Errorf("starting scheduler: %w", err)
	}

	<-ctx.Done()
	logger.Info("signal received, shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := sched.Shutdown(shutdownCtx); err != nil {
		logger.Error("scheduler shutdown error", "error", err)
	}
	if err := rdb.Close(); err != nil {
		logger.Error("redis close error", "error", err)
	}
	if err := mongoClient.Disconnect(shutdownCtx); err != nil {
		logger.Error("mongo disconnect error", "error", err)
	}

	logger.Info("goodbye")
	return nil
}
