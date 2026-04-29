package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/application"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
	openskyinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/opensky"
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
)

var allocateCmd = &cobra.Command{
	Use:   "allocate",
	Short: "Run one allocation cycle and print the result as JSON (one-shot, no cron)",
	RunE:  runAllocate,
}

func runAllocate(_ *cobra.Command, _ []string) error {
	ctx := context.Background()

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	logger := buildLogger(cfg.LogLevel)

	mongoClient, db, err := mongoinfra.Connect(ctx, cfg.Mongo)
	if err != nil {
		return fmt.Errorf("connecting to mongo: %w", err)
	}
	defer mongoClient.Disconnect(context.Background()) //nolint:errcheck

	rdb, err := redisinfra.New(cfg.Redis)
	if err != nil {
		return fmt.Errorf("connecting to redis: %w", err)
	}
	defer rdb.Close() //nolint:errcheck

	stats := redisinfra.NewStatsRecorder(rdb)
	flightSrc := openskyinfra.NewCachedClient(
		openskyinfra.New(cfg, logger),
		rdb, cfg.Redis.OpenSkyCacheTTL, logger,
	)
	gateRepo := mongoinfra.NewGateRepository(db)
	allocRepo := mongoinfra.NewAllocationRepository(db)

	uc := application.NewAllocateFlightsUseCase(
		flightSrc, gateRepo, allocRepo, stats,
		cfg.Allocation.Duration, cfg.OpenSky.LookbackWindow,
		logger,
	)

	result, err := uc.Execute(ctx, cfg.OpenSky.AirportICAO)
	if err != nil {
		return fmt.Errorf("allocation cycle: %w", err)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}
