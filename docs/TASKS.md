# TASKS — AirportLabs Gate Scheduler

> **Document type:** Work breakdown structure.
> **Version:** 1.0.
> **Companion documents:** `REQUIREMENTS.md` (the "what"), `DESIGN.md` (the "how").
> **Cross-references:** `REQ-FR-X` / `REQ-NFR-X` link to requirements; `DES-§X` and `ADR-X` link to design.

---

## How to use this document

This file is the executable plan. Each task is **self-contained**: it states its goal, its dependencies on other tasks, the files it creates or modifies, the implementation notes that go beyond the design doc, and the acceptance criteria that prove the task is done.

**Work order:** tasks are listed in the recommended execution order. Dependencies are also stated explicitly so a coding agent can verify ordering.

**Per-task workflow:**

1. Read the linked sections of `REQUIREMENTS.md` and `DESIGN.md`.
2. Implement the task in a feature branch or single commit.
3. Run the acceptance commands listed under "Verification".
4. If all pass, mark the task done (e.g., check the box in `STATUS.md` or commit message `Task N done`).

**Conventions used in this file:**

- File paths are relative to repo root.
- Code snippets are illustrative, not literal — refer to `DESIGN.md` for canonical signatures.
- "Do" bullets are mandatory; "Avoid" bullets are anti-patterns to refuse explicitly.

---

## Task index

| # | Title | Depends on | Est. |
|---|---|---|---|
| 1 | Project bootstrap | — | 30 min |
| 2 | Configuration layer | 1 | 30 min |
| 3 | Domain layer + policy unit tests | 1 | 1 h 15 min |
| 4 | MongoDB connection & repositories | 1, 2, 3 | 45 min |
| 5 | Mongo migrations & seed | 4 | 30 min |
| 6 | Redis layer (lock, stats, client) | 1, 2 | 45 min |
| 7 | OpenSky client (OAuth2 + arrivals) | 2, 3 | 45 min |
| 8 | OpenSky cache decorator | 6, 7 | 20 min |
| 9 | Application layer (use cases) | 3, 4, 6, 7 | 1 h |
| 10 | Scheduler wiring (gocron) | 6, 9 | 30 min |
| 11 | CLI commands (cobra) | 5, 9, 10 | 45 min |
| 12 | README & polish | 1–11 | 45 min |

**Total estimate:** ~5 h 45 min focused work.

---

## Task 1 — Project bootstrap

**Goal:** lay down the empty skeleton: directories, `go.mod`, `Makefile`, `docker-compose.yml`, `.env.example`, `.gitignore`. Both containers come up healthy.

**Depends on:** —

**Requirements covered:** REQ-NFR-10.

**Files to create:**

```
go.mod
.gitignore
.env.example
docker-compose.yml
Makefile
cmd/scheduler/main.go              (stub: prints "hello" and exits 0)
internal/config/.keep
internal/domain/.keep
internal/application/.keep
internal/infrastructure/opensky/.keep
internal/infrastructure/mongo/.keep
internal/infrastructure/redis/.keep
internal/infrastructure/scheduler/.keep
internal/interfaces/cli/.keep
test/domain/.keep
```

**Implementation notes:**

- Initialize the Go module: `go mod init github.com/<your-handle>/airportlabs-gate-scheduler`.
- Use Go `1.23+` in `go.mod`.
- `.env.example` contents: see `DESIGN.md` §9 and the env table below.
- `docker-compose.yml`: services `mongo` (image `mongo:7`, port `27017`, named volume) and `redis` (image `redis:7-alpine`, port `6379`). Both with healthchecks.
- `Makefile` targets: `up`, `down`, `logs`, `build`, `migrate`, `serve`, `report`, `test`, `fmt`, `vet`, `clean`.
- `.gitignore`: `bin/`, `.env`, `*.test`, `coverage.out`, `dist/`.

**Avoid:**

- Adding any business code in this task.
- Committing real `.env`. Only `.env.example`.

**Verification:**

```bash
make up                     # both containers come up
docker compose ps           # mongo and redis show healthy
go build ./...              # builds without error
./bin/scheduler             # prints "hello" (or whatever the stub says)
make down
```

---

## Task 2 — Configuration layer

**Goal:** typed `*config.Config` populated from `.env` + environment, with explicit validation of required fields.

**Depends on:** Task 1.

**Requirements covered:** REQ-FR-6, REQ-NFR-4.
**Design references:** `DESIGN.md` §9.

**Files to create:**

- `internal/config/config.go`
- `internal/config/config_test.go`

**Implementation notes:**

- Use `github.com/spf13/viper`.
- Read `.env` if present (`viper.SetConfigFile(".env"); viper.SetConfigType("env"); _ = viper.ReadInConfig()` — non-existence is OK).
- Call `viper.AutomaticEnv()` so env vars override file values.
- Define a `Config` struct with sub-structs: `OpenSky`, `Allocation`, `Mongo`, `Redis`, `Cron`, plus `LogLevel string`.
- Provide a `Load() (*Config, error)` function. Validate required string fields are non-empty and required durations are non-zero. On failure, return an error listing every missing/invalid field.
- Time parsing: use `viper.GetDuration(...)` which understands strings like `90m`, `1h30m`, `5s`.

**Test cases (`config_test.go`):**

- All required vars set → no error, all fields parsed correctly.
- Missing `OPENSKY_CLIENT_ID` → error contains `OPENSKY_CLIENT_ID`.
- `ALLOCATION_DURATION` is invalid duration string → typed error.

**Avoid:**

- Calling `log.Fatal` inside `Load`. Always return an error.
- Reading env vars anywhere outside this package.

**Verification:**

```bash
go test ./internal/config -count=1
```

---

## Task 3 — Domain layer + policy unit tests

**Goal:** the pure domain layer compiled with zero non-stdlib imports, including the table-driven `policy_test.go` that the reviewer will read first.

**Depends on:** Task 1.

**Requirements covered:** REQ-FR-3, REQ-FR-5, REQ-NFR-1, REQ-NFR-7, REQ-NFR-8, AC-5, AC-12.
**Design references:** `DESIGN.md` §3, §7.4.

**Files to create:**

- `internal/domain/gate.go`
- `internal/domain/flight.go`
- `internal/domain/allocation.go`
- `internal/domain/policy.go`
- `internal/domain/ports.go`
- `internal/domain/errors.go`
- `test/domain/policy_test.go`

**Implementation notes:**

- See `DESIGN.md` §3.1 for type definitions.
- `MaintenanceWindow.Overlaps`, `Gate.IsUnderMaintenance`, `Allocation.Overlaps` use **half-open** semantics: `a.From.Before(b.To) && a.To.After(b.From)`. Adjacent intervals are not overlapping (ADR-10).
- `AssignmentPolicy.CanAssign` order of checks:
    1. If `gate.Status != GateStatusActive` → `ErrGateInactive`.
    2. If `gate.IsUnderMaintenance(from, to)` → `ErrGateInMaintenance`.
    3. Iterate `existing`; skip allocations with `status == "completed"`; if any remaining overlaps `[from, to)` → `ErrGateOccupied`.
    4. Return `nil`.
- The function must be **pure**: no `time.Now()`, no I/O.
- Define ports (`GateRepository`, `AllocationRepository`, `FlightSource`) per `DESIGN.md` §3.3. Methods accept `context.Context` as first arg (REQ-NFR-1).
- Define error sentinels per `DESIGN.md` §3.5.

**Test cases (`policy_test.go`):**

Table-driven with all of `DESIGN.md` §7.4. Minimum cases:

1. Free active gate with no existing allocations → `nil`.
2. Inactive gate → `ErrGateInactive`.
3. Maintenance window covers middle of `[T, T+D)` → `ErrGateInMaintenance`.
4. Maintenance ending exactly at `T` → `nil`.
5. Maintenance starting exactly at `T+D` → `nil`.
6. Existing scheduled allocation overlapping mid-window → `ErrGateOccupied`.
7. Existing allocation ending exactly at `T` → `nil`.
8. Existing allocation starting exactly at `T+D` → `nil`.
9. Existing `completed` allocation overlapping window → `nil`.
10. Multiple maintenance windows; one of them overlaps → `ErrGateInMaintenance`.

Use `github.com/stretchr/testify/assert`; assert with `assert.ErrorIs(t, err, tc.wantErr)`.

**Avoid:**

- Importing anything outside `time`, `errors`, `context` in `internal/domain/`.
- Storing timezone-aware times that are not UTC.
- Returning errors as strings.

**Verification:**

```bash
go test ./test/domain -race -count=1 -v
go test ./internal/domain -race -count=1
go vet ./internal/domain
go list -deps -f '{{.ImportPath}}' ./internal/domain | sort -u | grep -v '^github.com/<your-handle>' | grep -E '\..*/'
# The grep above should return no output: domain has no third-party deps.
```

Coverage check (target 100% on `policy.go`):

```bash
go test ./test/domain ./internal/domain -coverprofile=cover.out -coverpkg=./internal/domain
go tool cover -func=cover.out | grep policy.go
```

---

## Task 4 — MongoDB connection & repositories

**Goal:** Mongo client setup and concrete implementations of `GateRepository` and `AllocationRepository`.

**Depends on:** Task 1, Task 2, Task 3.

**Requirements covered:** REQ-FR-3e, REQ-FR-3f.
**Design references:** `DESIGN.md` §4, §8, ADR-1.

**Files to create:**

- `internal/infrastructure/mongo/connection.go`
- `internal/infrastructure/mongo/gate_repo.go`
- `internal/infrastructure/mongo/allocation_repo.go`

**Implementation notes:**

- Use `go.mongodb.org/mongo-driver/v2/mongo` (note the `/v2/` in the import path).
- `connection.go` exports `Connect(ctx, cfg) (*mongo.Client, *mongo.Database, error)` with a sensible default timeout (`cfg.Mongo.Timeout`).
- Repos are **structs with methods**, not packages of functions. Constructors: `NewGateRepository(db *mongo.Database) domain.GateRepository`.
- BSON document shapes per `DESIGN.md` §4.1. Use struct tags `bson:"..."` on internal types; map to/from domain types in private helpers `toBSON` / `fromBSON`. **Do not leak `bson.M` outside this package** (REQ-NFR-7).
- `AllocationRepository.Create` must:
    - On success: return `nil`.
    - On Mongo duplicate-key error (`mongo.IsDuplicateKeyError(err)`): return `domain.ErrDuplicateAllocation`.
    - On other errors: wrap with `fmt.Errorf("creating allocation: %w", err)`.
- `FindOverlapping` filter: see `DESIGN.md` §4.3 ("Find overlapping allocations on a gate" row).

**Avoid:**

- Reading from `os.Getenv` in this package — accept a typed config or sub-config.
- Returning `*mongo.Cursor` across the port boundary.
- Calling `panic` on connection errors. Return them.

**Verification:**

```bash
make up
# In a quick test main or as part of Task 11 integration smoke:
# - Connect to Mongo
# - Insert one Gate document; FindByID returns it
# - Insert one Allocation; insert again with same (gateId, occupiesFrom) → ErrDuplicateAllocation
go build ./internal/infrastructure/mongo/...
```

---

## Task 5 — Mongo migrations & seed

**Goal:** the `migrate` operation: creates indexes, seeds 20 gates with predictable IDs, and configures `B8` with a maintenance window for demo purposes. Idempotent.

**Depends on:** Task 4.

**Requirements covered:** REQ-FR-1, REQ-FR-3c, AC-7.
**Design references:** `DESIGN.md` §4.2.

**Files to create:**

- `internal/infrastructure/mongo/migrations.go`

**Implementation notes:**

- Function signature: `RunMigrations(ctx, db *mongo.Database, cfg *config.Config) error`.
- Steps:
    1. Create the four indexes from `DESIGN.md` §4.2 using `db.Collection("allocations").Indexes().CreateMany(...)`. Index creation is idempotent in Mongo.
    2. Compute the gate IDs: `A1..A10`, `B1..B10` (assuming `cfg.Allocation.GateCount == 20`; if a different value is configured, generate `A1..AN/2`, `B1..BN/2`, rounding up).
    3. For each gate, call `UpdateOne(ctx, bson{_id: id}, bson{"$setOnInsert": fullDoc}, options.Update().SetUpsert(true))`. **Use `$setOnInsert` so re-running migrate on populated DB does NOT overwrite an operator's manual edits to existing gates.**
    4. For `B8` specifically, set a maintenance window covering `[now, now+24h)` only **if no maintenance window exists yet**. Use `UpdateOne` with filter `{_id: "B8", maintenance: {$size: 0}}` and `$push`. (This keeps the demo behavior on first run while respecting subsequent edits.)

**Avoid:**

- Dropping collections or indexes.
- Using `InsertMany` (not idempotent on rerun).
- Hard-coding the gate count instead of reading from `cfg`.

**Verification:**

```bash
# After Task 11 wires the CLI:
make migrate
# In mongo shell:
docker exec -it al-mongo mongosh airportlabs --eval 'db.gates.countDocuments({})'
# → 20
docker exec -it al-mongo mongosh airportlabs --eval 'db.gates.findOne({_id:"B8"}).maintenance.length'
# → 1
make migrate     # re-run
docker exec -it al-mongo mongosh airportlabs --eval 'db.gates.countDocuments({})'
# → still 20
```

---

## Task 6 — Redis layer (lock, stats, client)

**Goal:** Redis client constructor, `SchedulerLock` wrapper, `StatsRecorder`.

**Depends on:** Task 1, Task 2.

**Requirements covered:** REQ-FR-3f, REQ-FR-4, REQ-NFR-6.
**Design references:** `DESIGN.md` §6.1, §6.3, ADR-3.

**Files to create:**

- `internal/infrastructure/redis/client.go`
- `internal/infrastructure/redis/lock.go`
- `internal/infrastructure/redis/stats.go`

**Implementation notes:**

- Use `github.com/redis/go-redis/v9` and `github.com/go-redsync/redsync/v4` (with adapter `github.com/go-redsync/redsync/v4/redis/goredis/v9`).
- `client.go` exports `New(cfg *config.RedisConfig) (*redis.Client, error)`. PING after connect; return error if unreachable.
- `lock.go` exports `SchedulerLock` with `WithLock(ctx, name, ttl, fn func() error) error`. Behavior:
    - Acquire with `redsync.WithExpiry(ttl)` and `redsync.WithTries(1)`.
    - If acquisition fails (contention) → return `nil` (not an error). Caller treats this as "another replica is doing the work".
    - If `fn` returns an error → propagate.
    - Always release in `defer`.
- `stats.go` exports `StatsRecorder` with:
    - `IncAllocationSuccess(ctx)` → `INCR stats:allocations:success:YYYY-MM-DD`.
    - `IncAllocationException(ctx, reason string)` → `INCR stats:allocations:exception:<reason>:YYYY-MM-DD`.
    - `GetTodayCounters(ctx) (success int64, exceptions map[string]int64, err error)` for the reporter.

**Avoid:**

- Using `time.Now()` inside the recorder for date keys without `.UTC()`.
- Logging from these helpers — they are too low-level.

**Verification:**

```bash
go build ./internal/infrastructure/redis/...
# Manual smoke (after wiring):
# - WithLock("test", 10s, fn): two concurrent goroutines; only one runs fn.
# - IncAllocationSuccess; redis-cli GET <key> shows 1.
```

---

## Task 7 — OpenSky client (OAuth2 + arrivals)

**Goal:** authenticate against OpenSky and fetch arrivals for a given airport and time window.

**Depends on:** Task 2, Task 3.

**Requirements covered:** REQ-FR-2, CONS-1, CONS-2.
**Design references:** `DESIGN.md` §5.

**Files to create:**

- `internal/infrastructure/opensky/client.go`
- `internal/infrastructure/opensky/dto.go`
- `internal/infrastructure/opensky/client_test.go`

**Implementation notes:**

- Use `golang.org/x/oauth2/clientcredentials` to build a token-managed `*http.Client`. The library auto-refreshes.
- `client.go` exports `New(cfg, logger) *Client` and method `GetArrivals(ctx, airport, from, to) ([]domain.Flight, error)`.
- Build the URL: `{cfg.OpenSky.BaseURL}/flights/arrival?airport=...&begin=...&end=...`.
- **Clamp the time window** so it stays within a single UTC calendar day (CONS-2). Concretely: `if from.UTC().Day() != to.UTC().Day() { from = time.Date(to.UTC().Year(), to.UTC().Month(), to.UTC().Day(), 0, 0, 0, 0, time.UTC) }`. Log a warning when clamping happens.
- Send the HTTP request with `ctx`. Use a timeout (e.g. 10 s) via a per-request `context.WithTimeout` if `ctx` has none.
- Status code handling:
    - `200 OK` → decode body.
    - `404 Not Found` → return `[]domain.Flight{}, nil`.
    - Other → return wrapped error including status and a snippet of body.
- Decode body into `[]flightDataDTO`; map each to `domain.Flight` via `toDomain()`. Drop records where `toDomain` returns `false` (`ok == false`).

**Test cases (`client_test.go`):**

- `httptest.NewServer` returning canned `[]flightDataDTO` JSON → returns mapped `[]domain.Flight`.
- Server returning `404` → returns `[]domain.Flight{}, nil`.
- Server returning `500` → returns wrapped error.
- DTO with `null` callsign → dropped from result.
- DTO with `null` arrivalAirport → dropped from result.

For tests, build the client with a stub HTTP client (skip OAuth2 by injecting `http.DefaultClient`). The OAuth2 wiring is exercised end-to-end during manual smoke (Task 11).

**Avoid:**

- Spawning OAuth2 calls in unit tests.
- Returning `nil, nil` on empty results — return `[]domain.Flight{}, nil`.

**Verification:**

```bash
go test ./internal/infrastructure/opensky -race -count=1 -v
```

---

## Task 8 — OpenSky cache decorator

**Goal:** transparent Redis-backed cache wrapping any `domain.FlightSource`.

**Depends on:** Task 6, Task 7.

**Requirements covered:** REQ-NFR-5, CONS-3.
**Design references:** `DESIGN.md` §6.2.

**Files to create:**

- `internal/infrastructure/opensky/cache.go`
- `internal/infrastructure/opensky/cache_test.go`

**Implementation notes:**

- Type: `CachedClient struct { inner domain.FlightSource; rdb *redis.Client; ttl time.Duration }`.
- Constructor: `NewCachedClient(inner domain.FlightSource, rdb *redis.Client, ttl time.Duration) *CachedClient`.
- It must satisfy `domain.FlightSource`.
- Cache key format: `opensky:arrivals:{airport}:{from.Unix()}:{to.Unix()}`.
- Behavior:
    - Cache hit → unmarshal JSON, return.
    - Unmarshal fails OR cache miss → call `inner`, marshal result, `SET` with TTL (best-effort: log on Set error but still return the data), return.
- Marshal/unmarshal `[]domain.Flight` directly with `encoding/json`. Time values serialize cleanly via RFC 3339.

**Test cases (`cache_test.go`) — use `github.com/alicebob/miniredis/v2`:**

- First call → `inner.GetArrivals` is invoked once; result returned.
- Second call with same args → `inner.GetArrivals` is NOT invoked (cache hit).
- After TTL elapses (use miniredis `FastForward`) → `inner.GetArrivals` invoked again.
- Different `airport` parameter → different cache key, miss.

Implement an in-test fake `domain.FlightSource` with a call counter to assert behavior.

**Avoid:**

- Letting cache marshal failures silently corrupt data: a bad cache write must NOT cause the use case to fail.

**Verification:**

```bash
go test ./internal/infrastructure/opensky -race -count=1 -v
```

---

## Task 9 — Application layer (use cases)

**Goal:** `AllocateFlightsUseCase` and `ReportStatsUseCase`, with in-memory fake-repo tests.

**Depends on:** Task 3, Task 4, Task 6, Task 7.

**Requirements covered:** REQ-FR-2, REQ-FR-3, REQ-FR-4.
**Design references:** `DESIGN.md` §7, §10–§11.

**Files to create:**

- `internal/application/allocate_flights.go`
- `internal/application/allocate_flights_test.go`
- `internal/application/report_stats.go`
- `internal/application/report_stats_test.go` (optional but recommended)

**Implementation notes (allocate_flights.go):**

- Struct fields: `flights domain.FlightSource`, `gates domain.GateRepository`, `allocs domain.AllocationRepository`, `stats StatsRecorder`, `policy domain.AssignmentPolicy`, `duration time.Duration`, `lookback time.Duration`, `logger *slog.Logger`.
- Define `StatsRecorder` as an **interface** in this package that the application depends on, not as the concrete Redis type. This keeps the application layer testable. The interface needs only `IncAllocationSuccess(ctx)` and `IncAllocationException(ctx, reason)`.
- `Execute(ctx, airport string) (Result, error)` signature. `Result` includes counts of fetched/allocated/skipped/exceptions.
- Algorithm: implement `DESIGN.md` §7.2 step by step. Be precise on:
    - Step 1 (idempotency check before any work).
    - Step 6 (retry on `ErrDuplicateAllocation`, fall through to next candidate).
    - Step 7 (all candidates raced → `IncAllocationException("all_candidates_raced")`).
- Log one line per flight at `DEBUG` and a summary at `INFO` per cycle.

**Implementation notes (report_stats.go):**

- Same DI style.
- Define another small interface, e.g. `StatsReader`, with `GetTodayCounters(ctx) (success int64, exceptions map[string]int64, err error)` so the application layer can be tested without Redis.
- Build a `Report` struct with the fields from REQ-FR-4.

**Test cases (allocate_flights_test.go):**

Use in-memory fakes for repos. Scenarios:

1. Single flight, all gates free → 1 allocation created on best-fit gate; `IncAllocationSuccess` called once.
2. Single flight, all gates inactive or under maintenance → no allocation; `IncAllocationException("no_free_gate")` called.
3. Two flights with same `(icao24, observedAt)` returned by source (duplicate from cache or paging error) → only one allocation persisted.
4. Idempotency: run `Execute` twice with the same flight set → second run produces zero new allocations.
5. Best-fit verification: 3 free gates with different "next allocation" gaps → flight goes to the gate with the smallest gap.
6. Race simulation: a fake repo that returns `ErrDuplicateAllocation` on the first `Create` call but succeeds on the second → allocator uses the second-best candidate; result is `success`.

**Avoid:**

- Calling `time.Now()` inside the use case; accept a `nowFn func() time.Time` injected for tests, or compute `now` once at the top of `Execute`.
- Importing `redis` or `mongo` packages here — go through ports.

**Verification:**

```bash
go test ./internal/application -race -count=1 -v
```

---

## Task 10 — Scheduler wiring (gocron)

**Goal:** register the two cron jobs and run them under the application's context.

**Depends on:** Task 6, Task 9.

**Requirements covered:** REQ-FR-2, REQ-FR-4, REQ-FR-7 (`serve`).
**Design references:** `DESIGN.md` §11, ADR-6.

**Files to create:**

- `internal/infrastructure/scheduler/gocron.go`

**Implementation notes:**

- Use `github.com/go-co-op/gocron/v2`.
- Type: `Scheduler struct { s gocron.Scheduler; allocator *application.AllocateFlightsUseCase; reporter *application.ReportStatsUseCase; lock *redislock.SchedulerLock; cfg *config.Config; logger *slog.Logger }`.
- Constructor: `New(...) (*Scheduler, error)`. Build the gocron scheduler with `gocron.NewScheduler()`.
- Method `Start(ctx context.Context) error`: register both jobs, then call `s.s.Start()`. Return any registration error.
- Method `Shutdown(ctx context.Context) error`: call `s.s.Shutdown()`.
- Allocator job:
    - `gocron.DurationJob(cfg.Cron.AllocatorInterval)`.
    - Task: derive a per-tick `context.WithTimeout(ctx, AllocatorInterval)`; wrap in `lock.WithLock(jobCtx, "scheduler:allocator", cfg.Redis.LockTTL, func() error { ... })`; inside, call `allocator.Execute`. Log error if any.
- Reporter job:
    - `gocron.DurationJob(cfg.Cron.ReporterInterval)`.
    - Task: build `Report`, log it at `INFO` as a structured `slog.Any("report", r)`.

**Avoid:**

- Sharing one parent `ctx` across all ticks without per-tick timeout (long-running ticks would never get cancelled).
- Spawning goroutines manually; gocron handles concurrency.

**Verification:**

```bash
go build ./internal/infrastructure/scheduler/...
# Manual smoke after Task 11:
make serve
# Wait > AllocatorInterval and > ReporterInterval, observe both job summaries in logs.
```

---

## Task 11 — CLI commands (cobra)

**Goal:** the `migrate`, `serve`, `report` subcommands wired into a single binary, with the composition root in `cmd/scheduler/main.go`.

**Depends on:** Task 5, Task 9, Task 10.

**Requirements covered:** REQ-FR-7, REQ-NFR-10, AC-1, AC-2, AC-3, AC-10.
**Design references:** `DESIGN.md` §2.2, ADR-5.

**Files to create or modify:**

- `cmd/scheduler/main.go` (replaces the stub from Task 1)
- `internal/interfaces/cli/root.go`
- `internal/interfaces/cli/migrate.go`
- `internal/interfaces/cli/serve.go`
- `internal/interfaces/cli/report.go`

**Implementation notes:**

- `root.go` defines `rootCmd` (cobra.Command) named `scheduler`, with persistent flag `--config` (default `.env`). Sub-commands attach to it.
- `migrate.go` cmd:
    - Loads config; connects Mongo; runs `mongo.RunMigrations(ctx, db, cfg)`; prints "Migration completed: 20 gates seeded" or similar.
- `serve.go` cmd:
    - Builds the full DI graph (see "Composition root" below).
    - Calls `scheduler.Start(ctx)` where `ctx` comes from `signal.NotifyContext(rootCtx, os.Interrupt, syscall.SIGTERM)`.
    - Blocks on `<-ctx.Done()`, then calls `scheduler.Shutdown(...)` and disconnects clients with timeouts.
    - Logs a goodbye line.
- `report.go` cmd:
    - Builds a minimal subset of the DI graph (no scheduler).
    - Calls `reportUC.Execute(ctx)`.
    - Marshals `Report` to indented JSON, writes to `os.Stdout`, exits 0.

**Composition root (`cmd/scheduler/main.go`):**

```go
func main() {
    cli.Execute()  // delegates to cobra's rootCmd.Execute()
}
```

The actual wiring lives in a helper called from each command's `RunE`:

```
1. cfg, err := config.Load(cfg path)
2. logger := buildLogger(cfg.LogLevel)
3. mongoClient, mongoDB, err := mongoinfra.Connect(ctx, cfg.Mongo)
4. rdb, err := redisinfra.New(cfg.Redis)
5. lock := redisinfra.NewSchedulerLock(rdb)
6. stats := redisinfra.NewStatsRecorder(rdb)
7. flightSrc := opensky.NewCachedClient(opensky.New(cfg, logger), rdb, cfg.Redis.OpenSkyCacheTTL)
8. gateRepo := mongoinfra.NewGateRepository(mongoDB)
9. allocRepo := mongoinfra.NewAllocationRepository(mongoDB)
10. allocateUC := application.NewAllocateFlightsUseCase(flightSrc, gateRepo, allocRepo, stats, cfg.Allocation.Duration, cfg.OpenSky.LookbackHours, logger)
11. reportUC := application.NewReportStatsUseCase(gateRepo, allocRepo, stats, logger)
12. (serve only) scheduler := schedulerinfra.New(allocateUC, reportUC, lock, cfg, logger)
```

**Avoid:**

- Using `log.Fatal` outside the top-level cobra `RunE`. Return errors so cobra can format them.
- Forgetting to disconnect Mongo/Redis on shutdown.

**Verification:**

```bash
make build
make up
./bin/scheduler migrate
./bin/scheduler report      # JSON snapshot
./bin/scheduler serve &     # backgrounds it
sleep 90                    # wait > 1 allocator tick + 1 reporter tick
kill -INT $!                # Ctrl-C equivalent
wait                        # should return within 5 seconds
```

End-to-end functional smoke:

```bash
docker exec -it al-mongo mongosh airportlabs --eval 'db.allocations.countDocuments({})'
# > 0 if OpenSky returned data for EDDF in the lookback window
```

---

## Task 12 — README & polish

**Goal:** the deliverable is reviewable. README is complete, includes a real log excerpt, and contains the AI-vs-human contribution section per the challenge brief.

**Depends on:** all previous tasks.

**Requirements covered:** AC-11, all acceptance criteria from REQ-§6.

**Files to create or modify:**

- `README.md` (top-level)
- Optionally `Dockerfile` for parity with prod (multi-stage build).

**Implementation notes for README sections:**

1. **Title & one-liner.**
2. **Quick start** — exact commands from Task 11 verification.
3. **Architecture** — short paragraph + a link to `DESIGN.md`.
4. **Configuration** — table of every env var with default and description (mirror `.env.example`).
5. **Allocation algorithm** — 3-paragraph plain-English explanation; link to `DESIGN.md` §7 for the formal version.
6. **Testing** — `make test` and what it covers.
7. **A live log excerpt** — paste the JSON `serve` output from a real run against `EDDF`. Even a single allocator cycle and one reporter cycle suffice. This is the most convincing artifact for a reviewer.
8. **Production considerations** — three bullets: (i) Redlock makes it scale-out safe, (ii) the unique compound index gives atomicity without transactions, (iii) the algorithm is O(G·A) per flight; would need batching at airport scale.
9. **AI vs human contribution** — see template below.
10. **License** — pick MIT or unspecified, your call.

**AI/human section template:**

```markdown
## AI-vs-human contribution

This project was developed with AI assistance, per the challenge brief allowance. The split is:

### Generated or optimized with AI (Claude / Claude Code)
- Project bootstrap scaffolding (Makefile, docker-compose, .env.example, .gitignore).
- Boilerplate: cobra command setup, viper wiring, Mongo driver init, gocron job registration.
- DTO mapping (OpenSky FlightData ↔ domain.Flight), with hand-edited null handling.
- Test scaffolding (table-driven structure for AssignmentPolicy tests).
- README first draft (this file).

### Human (Alin)
- Architecture decisions: Clean Architecture layer boundaries; the rule that `internal/domain` imports nothing outside stdlib.
- Domain modeling: half-open interval semantics for overlap; the choice to model maintenance as a list of windows on the gate document; the decision to use OpenSky's `lastSeen` as `T`.
- The allocation algorithm: best-fit selection, retry-on-duplicate behavior, and the score function.
- Schema and atomicity strategy: the `(gateId, occupiesFrom)` unique compound index as a substitute for distributed transactions, combined with a Redlock for cycle-level mutual exclusion.
- Trade-off analysis (Mongo vs Postgres; Redis as hard dependency; first-fit vs best-fit). Each is recorded as an ADR in DESIGN.md §13.
- Test cases for the policy (edge cases identified manually, including the "completed allocation overlapping window" subtle case).
- Code review of all AI-generated output, including the rejection of an early proposal to add Redis caching with no TTL bound.
```

**Avoid:**

- Vague claims like "AI helped" — be specific about *what* was generated.
- Pasting the raw plan documents into the README. Link to them instead.

**Verification:**

```bash
# A reviewer following only the README must succeed:
git clone <repo>
cd <repo>
cp .env.example .env
# fill in OpenSky credentials
make up
make migrate
make serve &
sleep 60
make report
kill %1
make test
```

If all of the above runs cleanly and the report shows non-zero `totalGates` with `B8` listed under maintenance, the deliverable is done.

---

## Final sign-off checklist

Run before declaring complete:

```bash
gofmt -l .                         # no output
go vet ./...                       # no output
go test ./... -race -count=1       # all green
go build ./...                     # builds
make up && make migrate && make serve  # end-to-end works
```

Confirm each of AC-1 through AC-12 from `REQUIREMENTS.md` §6.
