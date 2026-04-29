//go:build integration

package e2e

import (
	"context"
	"os"
	"testing"

	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// sharedDB and sharedRDB are the shared infra handles for the entire E2E test suite.
// They are initialised once in TestMain and reused across all test files.
var (
	sharedDB  *mongo.Database
	sharedRDB *goredis.Client
)

// TestMain bootstraps the test suite:
//  1. Connects to MongoDB (airportlabs_test) and Redis (DB 1).
//  2. Runs migrations once — seeds 20 gates and B8 maintenance.
//  3. Executes all tests.
//  4. Tears down connections.
func TestMain(m *testing.M) {
	ctx := context.Background()
	cfg := buildTestConfig("")

	mongoClient, db, err := mongoinfra.Connect(ctx, cfg.Mongo)
	if err != nil {
		panic("mongo connect: " + err.Error())
	}
	sharedDB = db

	rdb, err := redisinfra.New(cfg.Redis)
	if err != nil {
		panic("redis connect: " + err.Error())
	}
	sharedRDB = rdb

	if _, err := mongoinfra.RunMigrations(ctx, db, cfg); err != nil {
		panic("migrations: " + err.Error())
	}

	code := m.Run()

	_ = mongoClient.Disconnect(context.Background())
	_ = rdb.Close()
	os.Exit(code)
}
