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
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
)

var reportCmd = &cobra.Command{
	Use:   "report",
	Short: "Print a JSON snapshot of current gate allocations to stdout",
	RunE:  runReport,
}

func runReport(cmd *cobra.Command, _ []string) error {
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
	gateRepo := mongoinfra.NewGateRepository(db)
	allocRepo := mongoinfra.NewAllocationRepository(db)

	reportUC := application.NewReportStatsUseCase(
		gateRepo, allocRepo, stats, cfg.OpenSky.AirportICAO, logger,
	)

	r, err := reportUC.Execute(ctx)
	if err != nil {
		return fmt.Errorf("generating report: %w", err)
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
