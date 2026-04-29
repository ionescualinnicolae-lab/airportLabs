//go:build integration

package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/application"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/config"
	"github.com/alinaionescu/airportlabs-gate-scheduler/internal/domain"
	mongoinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/mongo"
	openskyinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/opensky"
	redisinfra "github.com/alinaionescu/airportlabs-gate-scheduler/internal/infrastructure/redis"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// testGraph holds the wired components used in an E2E test.
type testGraph struct {
	AllocateUC *application.AllocateFlightsUseCase
	ReportUC   *application.ReportStatsUseCase
	GateRepo   domain.GateRepository
	AllocRepo  domain.AllocationRepository
	Stats      *redisinfra.StatsRecorder
}

// MockOpenSky implements domain.FlightSource with a configurable canned response.
// It tracks call count so cache-hit scenarios can assert on call frequency.
type MockOpenSky struct {
	mu        sync.Mutex
	flights   []domain.Flight
	err       error
	callCount int
}

func newMockOpenSky(flights []domain.Flight, err error) *MockOpenSky {
	return &MockOpenSky{flights: flights, err: err}
}

func (m *MockOpenSky) GetArrivals(_ context.Context, _ string, _, _ time.Time) ([]domain.Flight, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.callCount++
	return m.flights, m.err
}

func (m *MockOpenSky) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.callCount
}

// buildTestConfig builds a *config.Config suitable for integration tests.
// Uses MONGO_URI / REDIS_ADDR env vars if present; falls back to compose defaults.
func buildTestConfig(mockURL string) *config.Config {
	return &config.Config{
		OpenSky: config.OpenSkyConfig{
			BaseURL:        mockURL,
			AirportICAO:    "EDDF",
			LookbackWindow: 2 * time.Hour,
		},
		Allocation: config.AllocationConfig{
			Duration:  90 * time.Minute,
			GateCount: 20,
		},
		Mongo: config.MongoConfig{
			URI:      envOrDefault("MONGO_URI", "mongodb://mongo:27017"),
			Database: "airportlabs_test",
			Timeout:  10 * time.Second,
		},
		Redis: config.RedisConfig{
			Addr:            envOrDefault("REDIS_ADDR", "redis:6379"),
			DB:              1,
			LockTTL:         30 * time.Second,
			OpenSkyCacheTTL: 60 * time.Second,
		},
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// buildDIGraph wires the full dependency graph using sharedDB / sharedRDB.
// The mock is wrapped with the real CachedClient so Redis caching is exercised.
func buildDIGraph(t *testing.T, mock *MockOpenSky) testGraph {
	t.Helper()
	cfg := buildTestConfig("")
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	stats := redisinfra.NewStatsRecorder(sharedRDB)
	cachedSrc := openskyinfra.NewCachedClient(mock, sharedRDB, cfg.Redis.OpenSkyCacheTTL, logger)
	gateRepo := mongoinfra.NewGateRepository(sharedDB)
	allocRepo := mongoinfra.NewAllocationRepository(sharedDB)

	allocateUC := application.NewAllocateFlightsUseCase(
		cachedSrc, gateRepo, allocRepo, stats,
		cfg.Allocation.Duration, cfg.OpenSky.LookbackWindow,
		logger,
	)
	reportUC := application.NewReportStatsUseCase(
		gateRepo, allocRepo, stats, "EDDF", logger,
	)
	return testGraph{
		AllocateUC: allocateUC,
		ReportUC:   reportUC,
		GateRepo:   gateRepo,
		AllocRepo:  allocRepo,
		Stats:      stats,
	}
}

// clearAllocations deletes every document from the allocations collection.
func clearAllocations(t *testing.T) {
	t.Helper()
	if _, err := sharedDB.Collection("allocations").DeleteMany(context.Background(), bson.D{}); err != nil {
		t.Fatalf("clearAllocations: %v", err)
	}
}

// clearRedisStats flushes stats:* and opensky:* keys from Redis DB 1.
func clearRedisStats(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, pattern := range []string{"stats:*", "opensky:*"} {
		keys, err := sharedRDB.Keys(ctx, pattern).Result()
		if err != nil {
			t.Fatalf("clearRedisStats keys(%s): %v", pattern, err)
		}
		if len(keys) > 0 {
			if err := sharedRDB.Del(ctx, keys...).Err(); err != nil {
				t.Fatalf("clearRedisStats del(%s): %v", pattern, err)
			}
		}
	}
}

// insertAllocation inserts a domain.Allocation directly into MongoDB, bypassing
// the use case. Used to pre-condition scenarios (occupied gates, race setup, etc.).
func insertAllocation(t *testing.T, a domain.Allocation) {
	t.Helper()
	doc := bson.M{
		"gateId":        a.GateID,
		"flightIcao24":  a.FlightICAO24,
		"callsign":      a.Callsign,
		"occupiesFrom":  a.OccupiesFrom.UTC(),
		"occupiesUntil": a.OccupiesUntil.UTC(),
		"status":        string(a.Status),
		"observedAt":    a.ObservedAt.UTC(),
		"createdAt":     time.Now().UTC(),
	}
	if _, err := sharedDB.Collection("allocations").InsertOne(context.Background(), doc); err != nil {
		t.Fatalf("insertAllocation(gate=%s flight=%s): %v", a.GateID, a.FlightICAO24, err)
	}
}

// countAllocations returns the total number of allocation documents.
func countAllocations(t *testing.T) int64 {
	t.Helper()
	n, err := sharedDB.Collection("allocations").CountDocuments(context.Background(), bson.D{})
	if err != nil {
		t.Fatalf("countAllocations: %v", err)
	}
	return n
}

// findAllocationsByFlight returns all allocations for the given ICAO24.
func findAllocationsByFlight(t *testing.T, icao24 string) []domain.Allocation {
	t.Helper()
	return queryAllocations(t, bson.M{"flightIcao24": icao24})
}

func queryAllocations(t *testing.T, filter interface{}) []domain.Allocation {
	t.Helper()
	cur, err := sharedDB.Collection("allocations").Find(context.Background(), filter)
	if err != nil {
		t.Fatalf("queryAllocations find: %v", err)
	}
	defer cur.Close(context.Background())

	type allocDoc struct {
		GateID        string    `bson:"gateId"`
		FlightICAO24  string    `bson:"flightIcao24"`
		Callsign      string    `bson:"callsign"`
		OccupiesFrom  time.Time `bson:"occupiesFrom"`
		OccupiesUntil time.Time `bson:"occupiesUntil"`
		Status        string    `bson:"status"`
		ObservedAt    time.Time `bson:"observedAt"`
	}
	var docs []allocDoc
	if err := cur.All(context.Background(), &docs); err != nil {
		t.Fatalf("queryAllocations decode: %v", err)
	}
	out := make([]domain.Allocation, 0, len(docs))
	for _, d := range docs {
		out = append(out, domain.Allocation{
			GateID:        d.GateID,
			FlightICAO24:  d.FlightICAO24,
			Callsign:      d.Callsign,
			OccupiesFrom:  d.OccupiesFrom.UTC(),
			OccupiesUntil: d.OccupiesUntil.UTC(),
			Status:        domain.AllocationStatus(d.Status),
			ObservedAt:    d.ObservedAt.UTC(),
		})
	}
	return out
}

// getRedisInt reads a Redis key as int64; returns 0 if the key is missing.
func getRedisInt(t *testing.T, key string) int64 {
	t.Helper()
	val, err := sharedRDB.Get(context.Background(), key).Int64()
	if err != nil && err.Error() == "redis: nil" {
		return 0
	}
	if err != nil {
		t.Fatalf("getRedisInt(%s): %v", key, err)
	}
	return val
}

// todayKey returns the current UTC date as "YYYY-MM-DD" for Redis key construction.
func todayKey() string {
	return time.Now().UTC().Format("2006-01-02")
}

// setGateMaintenance pushes a maintenance window onto the given gate.
func setGateMaintenance(t *testing.T, gateID string, from, to time.Time) {
	t.Helper()
	win := bson.M{"from": from.UTC(), "to": to.UTC(), "reason": "test"}
	if _, err := sharedDB.Collection("gates").UpdateOne(
		context.Background(),
		bson.M{"_id": gateID},
		bson.M{"$push": bson.M{"maintenance": win}},
	); err != nil {
		t.Fatalf("setGateMaintenance(%s): %v", gateID, err)
	}
}

// clearGateMaintenance removes all maintenance windows from the given gate.
func clearGateMaintenance(t *testing.T, gateID string) {
	t.Helper()
	if _, err := sharedDB.Collection("gates").UpdateOne(
		context.Background(),
		bson.M{"_id": gateID},
		bson.M{"$set": bson.M{"maintenance": bson.A{}}},
	); err != nil {
		t.Fatalf("clearGateMaintenance(%s): %v", gateID, err)
	}
}

// restoreB8Maintenance clears B8 windows and adds a fresh 24h window starting now.
// Called in t.Cleanup of tests that modify B8 maintenance, so subsequent report
// tests that assert on GatesUnderMaintenance still see B8.
func restoreB8Maintenance(t *testing.T) {
	t.Helper()
	clearGateMaintenance(t, "B8")
	now := time.Now().UTC()
	setGateMaintenance(t, "B8", now, now.Add(24*time.Hour))
}

// blockGatesExcept inserts scheduled allocations covering [from, to) on every gate
// EXCEPT those listed in skip. Index i is used to generate unique flight ICAO24s.
// All 20 seeded gates are A1–A10, B1–B10.
func blockGatesExcept(t *testing.T, skip []string, from, to time.Time) {
	t.Helper()
	skipSet := make(map[string]struct{}, len(skip))
	for _, g := range skip {
		skipSet[g] = struct{}{}
	}

	allGates := make([]string, 0, 20)
	for i := 1; i <= 10; i++ {
		allGates = append(allGates, fmt.Sprintf("A%d", i))
		allGates = append(allGates, fmt.Sprintf("B%d", i))
	}

	idx := 0
	for _, g := range allGates {
		if _, skipped := skipSet[g]; skipped {
			continue
		}
		insertAllocation(t, domain.Allocation{
			GateID:        g,
			FlightICAO24:  fmt.Sprintf("blocker%02d", idx),
			Callsign:      "BLOCK",
			OccupiesFrom:  from,
			OccupiesUntil: to,
			Status:        domain.AllocationStatusScheduled,
			ObservedAt:    from,
		})
		idx++
	}
}
