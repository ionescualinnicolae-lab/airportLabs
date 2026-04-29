package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Create indexes and seed the gate inventory (idempotent)",
	RunE:  runMigrate,
}

func runMigrate(cmd *cobra.Command, _ []string) error {
	ctx := context.Background()

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	mongoClient, db, err := mongoinfra.Connect(ctx, cfg.Mongo)
	if err != nil {
		return fmt.Errorf("connecting to mongo: %w", err)
	}
	defer mongoClient.Disconnect(context.Background()) //nolint:errcheck

	res, err := mongoinfra.RunMigrations(ctx, db, cfg)
	if err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}

	fmt.Printf(
		"Migration completed: %d gates seeded, %d indexes created, maintenance seeded=%v\n",
		res.GatesUpserted, res.IndexesCreated, res.MaintenanceSeed,
	)
	return nil
}
