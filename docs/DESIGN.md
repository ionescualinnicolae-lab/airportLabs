# DESIGN — AirportLabs Gate Scheduler

> **Document type:** Software Design Document (SDD).
> **Version:** 1.0.
> **Companion documents:** `REQUIREMENTS.md` (the "what"), `TASKS.md` (the executable work breakdown).
> **Cross-reference convention:** `REQ-FR-X` for functional requirements, `REQ-NFR-X` for non-functional, `DES-§X` for sections in this document, `ADR-X` for decision records in §13.

---

## 1. Overview

### 1.1 Architectural style

The system follows **Clean Architecture** (a.k.a. Hexagonal / Ports & Adapters). Four concentric layers, dependencies pointing inward only:

```
┌─────────────────────────────────────────────┐
│  interfaces/   ← CLI (cobra)                │
│  ┌─────────────────────────────────────┐    │
│  │  application/  ← use cases          │    │
│  │  ┌──────────────────────────┐       │    │
│  │  │  domain/  ← pure logic   │       │    │
│  │  └──────────────────────────┘       │    │
│  │  infrastructure/  ← adapters        │    │
│  │  (Mongo, Redis, OpenSky, scheduler) │    │
│  └─────────────────────────────────────┘    │
└─────────────────────────────────────────────┘
```

**Hard rule (REQ-NFR-1):** the `domain` package imports nothing outside the Go standard library. This is verifiable by `go list -deps -f '{{.ImportPath}}' ./internal/domain | grep -v '^[a-z]\+$'` returning only stdlib paths.

### 1.2 Runtime topology

The system is a single binary with three subcommands. The most important is `serve`, which runs two cron jobs concurrently:

- **Allocator cron** — every `CRON_ALLOCATOR_INTERVAL` (default 1 min): fetches OpenSky arrivals, allocates each flight to a gate.
- **Reporter cron** — every `CRON_REPORTER_INTERVAL` (default 5 min): emits structured stats to logs.

A signal handler shuts down both jobs on SIGINT / SIGTERM.

### 1.3 External dependencies

| Service | Role | Failure mode |
|---|---|---|
| MongoDB 7 | Primary data store: gates and allocations. | Hard dependency. Service exits on connection loss. |
| Redis 7 | Distributed lock, OpenSky cache, stats counters. | Hard dependency for `serve`. Allocator skips cycle if lock cannot be acquired. |
| OpenSky API | Source of arrival data. | Soft dependency. A failed call logs an error and the cycle exits cleanly (REQ-NFR-5). |

---

## 2. Component architecture

### 2.1 Package layout

```
cmd/scheduler/main.go           ← composition root (DI wiring)

internal/
├── config/                     ← viper-backed Config struct
├── domain/                     ← PURE: types, ports, policies
│   ├── gate.go
│   ├── flight.go
│   ├── allocation.go
│   ├── policy.go               ← AssignmentPolicy.CanAssign (the core)
│   ├── ports.go                ← Repository & FlightSource interfaces
│   └── errors.go
├── application/                ← use cases (orchestrate domain via ports)
│   ├── allocate_flights.go
│   └── report_stats.go
├── infrastructure/             ← adapters implementing ports
│   ├── opensky/
│   │   ├── client.go           ← OAuth2 + GET /flights/arrival
│   │   ├── cache.go            ← decorator: Redis-backed cache
│   │   └── dto.go              ← FlightData ↔ domain.Flight mapper
│   ├── mongo/
│   │   ├── connection.go
│   │   ├── gate_repo.go
│   │   ├── allocation_repo.go
│   │   └── migrations.go
│   ├── redis/
│   │   ├── client.go
│   │   ├── lock.go             ← redsync (Redlock) wrapper
│   │   └── stats.go            ← INCR helpers
│   └── scheduler/
│       └── gocron.go           ← registers cron jobs
└── interfaces/cli/             ← cobra commands
    ├── root.go
    ├── migrate.go
    ├── serve.go
    └── report.go
```

### 2.2 Dependency injection

A small composition root in `cmd/scheduler/main.go` constructs the entire object graph by hand. No DI framework (no `fx`, no `dig`) — for a system this size, manual wiring is more readable.

```
Load config
  → Build slog logger
  → Connect Mongo
  → Connect Redis
  → Build SchedulerLock(redis)
  → Build StatsRecorder(redis)
  → Build OpenSkyClient(httpClient with OAuth2)
  → Wrap OpenSkyClient in CachedClient(redis, ttl)
  → Build GateRepository(mongo)
  → Build AllocationRepository(mongo)
  → Build AllocateFlightsUseCase(flightSrc, gateRepo, allocRepo, policy, stats, duration, logger)
  → Build ReportStatsUseCase(gateRepo, allocRepo, stats, logger)
  → Build Scheduler(allocator, reporter, lock, cfg, logger)
  → Hand control to selected cobra command
```

### 2.3 Layer interaction example

A typical allocator tick:

```
[scheduler/gocron] tick fires
  → [redis/lock] acquire "scheduler:allocator" with 30s TTL
      → [application/AllocateFlightsUseCase].Execute(ctx, "EDDF")
          → [domain.FlightSource].GetArrivals(ctx, "EDDF", from, to)
              → [opensky.CachedClient] tries Redis GET "opensky:arrivals:..."
                  miss → [opensky.Client].GetArrivals (OAuth2 → HTTP)
                       → SET cache, return
          → for each flight:
              → [domain.AllocationRepository].FindByFlight (skip if exists)
              → [domain.GateRepository].FindAllActive
              → for each gate: [domain.AllocationRepository].FindOverlapping
                              → [domain.AssignmentPolicy].CanAssign (pure)
              → pick best-fit candidate
              → [domain.AllocationRepository].Create (atomic insert)
              → [redis.StatsRecorder].IncAllocationSuccess
  → release Redlock
  → log structured cycle summary
```

---

## 3. Domain model

### 3.1 Type definitions (essentials)

```go
// gate.go
type GateStatus string
const (
    GateStatusActive   GateStatus = "active"
    GateStatusInactive GateStatus = "inactive"
)

type MaintenanceWindow struct {
    From, To time.Time
    Reason   string
}

type Gate struct {
    ID          string
    Terminal    string
    Status      GateStatus
    Maintenance []MaintenanceWindow
}

// flight.go
type Flight struct {
    ICAO24     string
    Callsign   string
    FirstSeen  time.Time
    LastSeen   time.Time
    DepAirport string
    ArrAirport string
}

// allocation.go
type AllocationStatus string
const (
    AllocationStatusScheduled AllocationStatus = "scheduled"
    AllocationStatusActive    AllocationStatus = "active"
    AllocationStatusCompleted AllocationStatus = "completed"
)

type Allocation struct {
    ID            string
    GateID        string
    FlightICAO24  string
    Callsign      string
    OccupiesFrom  time.Time
    OccupiesUntil time.Time
    Status        AllocationStatus
    ObservedAt    time.Time
    CreatedAt     time.Time
}
```

### 3.2 Behavior on domain types

Behavior is colocated with data on the domain types:

```go
func (m MaintenanceWindow) Overlaps(from, to time.Time) bool {
    return m.From.Before(to) && m.To.After(from)
}

func (g Gate) IsUnderMaintenance(from, to time.Time) bool { /* ... */ }

func (a Allocation) Overlaps(from, to time.Time) bool {
    return a.OccupiesFrom.Before(to) && a.OccupiesUntil.After(from)
}

func (f Flight) ObservedAt() time.Time { return f.LastSeen }
```

The overlap predicate is **half-open**: `[from, to)`. This makes adjacent intervals (one ending exactly when another starts) non-overlapping, which is the desired allocation behavior.

### 3.3 Ports (interfaces in `ports.go`)

```go
type GateRepository interface {
    FindAllActive(ctx) ([]Gate, error)
    FindByID(ctx, id) (*Gate, error)
}

type AllocationRepository interface {
    FindOverlapping(ctx, gateID, from, to) ([]Allocation, error)
    FindAllActive(ctx) ([]Allocation, error)
    FindByFlight(ctx, icao24, observedAt) (*Allocation, error)
    Create(ctx, a) error  // returns ErrDuplicateAllocation on unique-index violation
}

type FlightSource interface {
    GetArrivals(ctx, airport, from, to) ([]Flight, error)
}
```

### 3.4 Policy (the core)

`AssignmentPolicy.CanAssign` is **pure**: same inputs → same output, no I/O, no time.Now(). It receives the candidate gate, the existing allocations on that gate, the proposed `from` time, and the duration. It returns `nil` or one of `ErrGateInactive`, `ErrGateInMaintenance`, `ErrGateOccupied`.

This function is the single most-tested artifact in the codebase (REQ-FR-5).

### 3.5 Errors

```go
var (
    ErrGateInactive        = errors.New("gate is inactive")
    ErrGateInMaintenance   = errors.New("gate is under maintenance during requested window")
    ErrGateOccupied        = errors.New("gate is occupied during requested window")
    ErrNoFreeGate          = errors.New("no free gate could host this flight")
    ErrDuplicateAllocation = errors.New("flight already allocated for this observation timestamp")
)
```

Use `errors.Is` at call sites, never string comparison.

---

## 4. Data storage design

### 4.1 Collections

#### `gates`

One document per gate. Mostly static; the `maintenance` array can grow over time but is rarely written.

```js
{
  _id:        "B8",                  // string PK = gate label
  terminal:   "B",
  status:     "active",              // enum: active | inactive
  maintenance: [
    {
      from:    ISODate("2026-05-10T00:00:00Z"),
      to:      ISODate("2026-05-12T00:00:00Z"),
      reason:  "scheduled repairs"
    }
  ],
  createdAt:  ISODate("2026-04-28T08:00:00Z")
}
```

#### `allocations`

One document per gate-flight assignment. Hot collection, written by the allocator on every cycle.

```js
{
  _id:           ObjectId("..."),
  gateId:        "B8",
  flightIcao24:  "3c4b26",
  callsign:      "DLH123",
  occupiesFrom:  ISODate("2026-04-28T09:00:00Z"),
  occupiesUntil: ISODate("2026-04-28T10:30:00Z"),
  status:        "scheduled",
  observedAt:    ISODate("2026-04-28T09:00:00Z"),
  createdAt:     ISODate("2026-04-28T09:00:05Z")
}
```

### 4.2 Indexes

Created by the `migrate` command (REQ-FR-1).

```js
// allocations.uniq_gate_occupies_from
// Purpose: enforce ADR-1 (atomicity without transactions). A second insert with the same
// (gateId, occupiesFrom) raises a duplicate-key error, which the repository maps to
// domain.ErrDuplicateAllocation. The allocator's retry loop falls through to the next
// best-fit candidate.
db.allocations.createIndex(
  { gateId: 1, occupiesFrom: 1 },
  { unique: true, name: "uniq_gate_occupies_from" }
);

// allocations.gate_occupies_until
// Purpose: speed up FindOverlapping queries that filter by gate and check the upper bound.
db.allocations.createIndex(
  { gateId: 1, occupiesUntil: 1 },
  { name: "gate_occupies_until" }
);

// allocations.uniq_flight_observed_at
// Purpose: enforce REQ-FR-3e (allocator idempotency). A second insert with the same
// (flightIcao24, observedAt) is rejected.
db.allocations.createIndex(
  { flightIcao24: 1, observedAt: 1 },
  { unique: true, name: "uniq_flight_observed_at" }
);

// allocations.status
// Purpose: support reporter queries that count by status.
db.allocations.createIndex({ status: 1 }, { name: "status" });
```

### 4.3 Query patterns

| Use case | Filter | Expected index | Notes |
|---|---|---|---|
| Find overlapping allocations on a gate | `{gateId, status: {$ne:"completed"}, occupiesFrom: {$lt:to}, occupiesUntil: {$gt:from}}` | `gate_occupies_until` (partial) | Mongo will scan by gate, range-filter on time. Acceptable at challenge scale. |
| Find allocation by `(icao24, observedAt)` | `{flightIcao24, observedAt}` | `uniq_flight_observed_at` | Index lookup. |
| Find all active allocations | `{status: {$in: ["scheduled","active"]}}` | `status` | Reporter only. |
| Insert allocation | n/a | `uniq_gate_occupies_from` | Duplicate-key error → domain error. |

---

## 5. External integrations

### 5.1 OpenSky authentication

OpenSky deprecated HTTP Basic Auth. The system uses **OAuth2 client credentials** (RFC 6749 §4.4):

```
Token endpoint: https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token
Grant type:     client_credentials
Auth method:    HTTP Basic with (client_id, client_secret) in Authorization header
```

Implementation uses `golang.org/x/oauth2/clientcredentials`, which returns an `*http.Client` that automatically attaches and refreshes the bearer token. No manual token management.

### 5.2 Arrivals endpoint

```
GET https://opensky-network.org/api/flights/arrival
    ?airport=EDDF
    &begin=1745836800
    &end=1745923200
Authorization: Bearer <token>
```

**Response** (`200 OK`): JSON array of `FlightData` objects.

**Empty result** (`404 Not Found`): treated as empty array, not as error (CONS-2 / REQ-FR-2).

**Time window constraint** (CONS-2): `[begin, end]` must span at most one UTC calendar day. The allocator clamps `from = max(now − lookback, midnight_today_utc)`.

### 5.3 DTO mapping

```go
type flightDataDTO struct {
    Icao24              string  `json:"icao24"`
    FirstSeen           int64   `json:"firstSeen"`           // Unix seconds
    LastSeen            int64   `json:"lastSeen"`
    EstDepartureAirport *string `json:"estDepartureAirport"`
    EstArrivalAirport   *string `json:"estArrivalAirport"`
    Callsign            *string `json:"callsign"`
}

func (d flightDataDTO) toDomain() (domain.Flight, bool) {
    // Records with null callsign or null arrivalAirport are dropped (REQ-FR-2 data integrity).
    if d.Callsign == nil || d.EstArrivalAirport == nil {
        return domain.Flight{}, false
    }
    return domain.Flight{
        ICAO24:     d.Icao24,
        Callsign:   strings.TrimSpace(*d.Callsign),
        FirstSeen:  time.Unix(d.FirstSeen, 0).UTC(),
        LastSeen:   time.Unix(d.LastSeen, 0).UTC(),
        ArrAirport: *d.EstArrivalAirport,
        DepAirport: derefOrEmpty(d.EstDepartureAirport),
    }, true
}
```

DTOs live exclusively in `infrastructure/opensky/dto.go`. Nothing outside that package knows the shape of `flightDataDTO`. This enforces REQ-NFR-7.

---

## 6. Redis layer

Redis serves three distinct purposes in this system. Each is justified individually below.

### 6.1 Distributed lock (Redlock)

**Purpose:** prevent concurrent allocator runs across multiple replicas (REQ-NFR-6, REQ-FR-3f).

**Implementation:** `github.com/go-redsync/redsync/v4` over `github.com/redis/go-redis/v9`.

**Pattern:**

```go
mu := rs.NewMutex("scheduler:allocator",
    redsync.WithExpiry(cfg.Redis.LockTTL),    // default 30s
    redsync.WithTries(1),                     // single attempt: contended → skip cycle
)
if err := mu.LockContext(ctx); err != nil {
    logger.Info("allocator lock contended; another replica is running")
    return nil
}
defer mu.UnlockContext(ctx)
// ... perform allocation cycle
```

**Failure modes:**

- Redis down → `LockContext` errors → cycle is skipped, error is logged (REQ-NFR-5).
- Lock holder crashes mid-cycle → TTL expires after 30 s → next replica picks up.
- Cycle takes longer than TTL → another replica may start; the unique compound index on `allocations` prevents double-allocation. Log a warning if this happens.

### 6.2 OpenSky response cache (decorator)

**Purpose:** cushion OpenSky rate limits (CONS-3).

**Implementation:** decorator pattern on `domain.FlightSource`.

```go
type CachedClient struct {
    inner domain.FlightSource
    rdb   *redis.Client
    ttl   time.Duration
}

func (c *CachedClient) GetArrivals(ctx, airport, from, to) ([]domain.Flight, error) {
    key := fmt.Sprintf("opensky:arrivals:%s:%d:%d", airport, from.Unix(), to.Unix())
    if raw, err := c.rdb.Get(ctx, key).Bytes(); err == nil {
        var flights []domain.Flight
        if json.Unmarshal(raw, &flights) == nil {
            return flights, nil
        }
    }
    flights, err := c.inner.GetArrivals(ctx, airport, from, to)
    if err != nil {
        return nil, err
    }
    if raw, err := json.Marshal(flights); err == nil {
        _ = c.rdb.Set(ctx, key, raw, c.ttl).Err()
    }
    return flights, nil
}
```

**Wiring:** `flightSrc := opensky.NewCachedClient(opensky.New(...), rdb, cfg.Redis.OpenSkyCacheTTL)`.

**Why decorator and not a service-internal flag:** the use case receives `domain.FlightSource` and cannot tell whether caching is in play. This keeps the application layer pure and lets the cache be added or removed at composition time.

**TTL choice:** 5 min default. OpenSky data updates in nightly batches (CONS-4), so 5 min is conservatively safe.

### 6.3 Stats counters

**Purpose:** support REQ-FR-4 reporter without expensive aggregation queries on Mongo.

**Pattern:** the allocator increments daily counters on success and on each exception type:

```go
INCR stats:allocations:success:2026-04-28
INCR stats:allocations:exception:no_free_gate:2026-04-28
INCR stats:allocations:exception:gate_in_maintenance:2026-04-28
```

The reporter `MGET`s these keys and merges with Mongo-derived numbers (`activeAllocations`, `scheduledAllocations`).

**TTL:** keys are not expired automatically. A future cleanup job could prune keys older than 30 days; out of scope here.

**Why not Mongo aggregate queries:** for a hot counter incremented O(flights/min), Redis `INCR` is ~10x cheaper than a Mongo update. This is a CQRS-lite separation: Mongo is the source of truth (full allocation history), Redis is the read-side projection (today's running totals).

---

## 7. Allocation algorithm

### 7.1 Goal

Given a flight `F` and a fleet of gates, allocate `F` to the best-fit gate, or report no gate is available.

**"Best fit"** = the gate whose post-window gap to its next allocation is smallest. This minimizes fragmentation: we prefer to fill small gaps before opening up large empty stretches.

### 7.2 Pseudocode

```
INPUT: Flight F, time T = F.ObservedAt(), Duration D
WINDOW = [T, T + D)

1. existing = AllocationRepo.FindByFlight(F.ICAO24, T)
   if existing != nil → return SKIP (idempotent, REQ-FR-3e)

2. gates = GateRepo.FindAllActive()
   candidates = []

3. for gate g in gates:
       overlapping = AllocationRepo.FindOverlapping(g.ID, WINDOW.Start, WINDOW.End)
       err = AssignmentPolicy.CanAssign(g, overlapping, T, D)
       if err == nil:
           score = computeScore(g, overlapping, WINDOW)
           candidates.append((g, score))

4. if candidates is empty:
       StatsRecorder.IncAllocationException("no_free_gate")
       return ErrNoFreeGate

5. sort candidates by score ascending  // smaller gap = tighter fit = preferred

6. for (g, _) in candidates:
       err = AllocationRepo.Create(allocation)
       if err == ErrDuplicateAllocation:
           // race lost (someone allocated this gate at exactly this from-time)
           continue with next candidate
       if err == nil:
           StatsRecorder.IncAllocationSuccess()
           return SUCCESS
       if err == other:
           return err  // bubble up

7. // all candidates exhausted by races
   StatsRecorder.IncAllocationException("all_candidates_raced")
   return ErrNoFreeGate
```

### 7.3 The score function

```go
func computeScore(gate domain.Gate, existing []domain.Allocation, windowEnd time.Time) float64 {
    // Find the smallest gap to the next allocation that starts after our window ends.
    var nextStart time.Time
    for _, a := range existing {
        if a.OccupiesFrom.After(windowEnd) {
            if nextStart.IsZero() || a.OccupiesFrom.Before(nextStart) {
                nextStart = a.OccupiesFrom
            }
        }
    }
    if nextStart.IsZero() {
        // No follow-on allocation: maximally wasteful for best-fit. Worst score.
        return math.Inf(1)
    }
    return nextStart.Sub(windowEnd).Seconds()
}
```

**Lower score wins.** Gates with no follow-on allocation receive `+Inf` and are picked last. Gates that fit snugly before another allocation are preferred.

### 7.4 Edge cases

These are the cases the unit test must cover (REQ-FR-5):

| Scenario | Expected behavior |
|---|---|
| Gate is `inactive` | `ErrGateInactive` |
| Maintenance window covers part of `[T, T+D)` | `ErrGateInMaintenance` |
| Maintenance ends exactly at `T` | OK (half-open interval) |
| Maintenance starts exactly at `T+D` | OK (half-open interval) |
| Existing scheduled allocation overlaps middle of window | `ErrGateOccupied` |
| Existing allocation ends exactly at `T` | OK (adjacent, not overlapping) |
| Existing allocation starts exactly at `T+D` | OK (adjacent, not overlapping) |
| Existing `completed` allocation overlaps window | OK (history is ignored) |

### 7.5 Complexity

For G gates and A allocations per gate:

- Per flight: O(G) Mongo queries (one `FindOverlapping` per gate) + O(G·A) overlap checks in memory.
- Per cycle: O(F·G) Mongo queries where F = flights returned by OpenSky.

At challenge scale (G = 20, F ≤ 100/min), this is well under 2k Mongo queries/min — negligible. For a real airport with hundreds of gates and thousands of flights, we would batch `FindAllOverlapping` into a single query; out of scope here.

---

## 8. Concurrency & atomicity

The system has two forms of concurrency to defend against:

### 8.1 Concurrent allocator instances

**Defense:** Redlock on `scheduler:allocator` (DES-§6.1). At most one replica runs an allocation cycle at a time.

### 8.2 Concurrent inserts on the same gate (defense-in-depth)

Even with the Redlock, we cannot rule out a clock skew or expired-lock scenario where two replicas briefly overlap. The unique compound index on `allocations(gateId, occupiesFrom)` (DES-§4.2) provides defense-in-depth: at most one insert with the same `(gate, from)` succeeds; the second fails with `ErrDuplicateAllocation`, which the algorithm handles by trying the next candidate (DES-§7.2 step 6).

### 8.3 Why no Mongo transactions

Mongo transactions require a replica set, which complicates local development and is heavyweight for a single document write. The unique-index pattern achieves atomicity for our specific need (no two overlapping allocations on the same start time) without that operational cost. See ADR-1.

### 8.4 Idempotency

Three idempotency guarantees:

1. `migrate` is idempotent: it uses `UpdateOne(upsert: true)` keyed by gate `_id`.
2. The allocator skips flights already allocated, queried via `FindByFlight(icao24, observedAt)`.
3. The unique index `uniq_flight_observed_at` provides defense-in-depth if the explicit check is bypassed by a race.

---

## 9. Configuration

### 9.1 Sources

`viper` reads, in order of precedence:

1. Process environment variables.
2. A `.env` file in the working directory (development convenience).

Required variables fail fast at startup with a typed error. See `.env.example` in the repo for the complete list.

### 9.2 Validation

The `config.Load` function returns a fully-typed `*config.Config` struct or an error listing all missing/invalid fields. No nil checks needed downstream.

```go
type Config struct {
    OpenSky    OpenSkyConfig
    Allocation AllocationConfig
    Mongo      MongoConfig
    Redis      RedisConfig
    Cron       CronConfig
    LogLevel   string
}
```

---

## 10. Error handling strategy

### 10.1 Error types

Three categories:

- **Domain errors** — sentinel `var Err... = errors.New(...)` in `domain/errors.go`. Caller uses `errors.Is`.
- **Infrastructure errors** — wrapped with `fmt.Errorf("operation: %w", err)` to preserve cause.
- **Usage errors** (CLI, config) — printed to stderr with `os.Exit(1)`.

### 10.2 Cron error policy

A cron tick that errors does **not** crash `serve`. The error is logged at `ERROR` level with full context, and the next tick runs normally. This is REQ-NFR-5.

### 10.3 Allocation error policy

Per-flight allocation errors are aggregated into the cycle summary (success count, per-reason exception count) but do not abort the cycle. The next flight is processed.

---

## 11. Logging & observability

### 11.1 Library

Standard library `log/slog`. JSON handler in production (set by `LOG_LEVEL` and an internal default), text handler when stderr is a TTY.

### 11.2 Structured fields

Every log entry includes:

- `time` (RFC 3339)
- `level`
- `msg`

Cron summary entries additionally include:

- `job` = `"allocator"` | `"reporter"`
- `airport` (allocator only)
- `flights_fetched`, `allocated`, `skipped_duplicate`, `exception_no_gate`, `exception_other`
- `duration_ms`

Per-flight allocation log:

- `flight_icao24`, `callsign`, `chosen_gate` (on success)
- `flight_icao24`, `reason` (on exception)

### 11.3 Reporter output

The reporter logs the full snapshot as a structured object once per tick. The same structure is what `report` prints to stdout as JSON.

---

## 12. Testing

### 12.1 Test pyramid

| Layer | Test type | Location |
|---|---|---|
| Domain (policy) | Unit, table-driven | `test/domain/policy_test.go` (visibility) |
| Domain (overlap, types) | Unit | next to source |
| Application (use cases) | Unit with in-memory fakes | `internal/application/*_test.go` |
| Infrastructure (Mongo) | Optional integration | not required |
| Infrastructure (Redis) | Optional, with `miniredis` | not required |
| Infrastructure (OpenSky) | Unit with `httptest` | `internal/infrastructure/opensky/client_test.go` |

### 12.2 Mandatory test (REQ-FR-5)

`policy_test.go` is table-driven, covers every case in DES-§7.4, and achieves 100% statement coverage of `policy.go`. This is the single non-negotiable test.

### 12.3 Strategy notes

- **Time is injected, not read.** Tests pass `time.Time` values explicitly; production code receives `time.Now()` from a single edge.
- **Repos are faked, not mocked.** In-memory implementations of the domain ports are simpler than mock libraries and exercise the same surface.
- **No network in tests.** `httptest.NewServer` for OpenSky, `miniredis` for Redis if Redis tests are added.

---

## 13. Architectural Decision Records

### ADR-1 — Atomicity via unique index, not Mongo transactions

**Context:** The allocator must guarantee that no two flights are allocated to the same gate at overlapping times.

**Options considered:**

- **A.** Mongo transactions over a replica set.
- **B.** Distributed lock per gate (Redlock).
- **C.** Unique compound index on `(gateId, occupiesFrom)` + duplicate-key handling.

**Decision:** **C**. It requires no replica set, no per-gate lock contention, and gives correct behavior for the specific concurrent-insert scenario we need to defend against. Combined with the cycle-level Redlock (DES-§8.1), we have defense-in-depth.

**Consequences:** the algorithm must handle `ErrDuplicateAllocation` by trying the next best-fit candidate (DES-§7.2 step 6).

### ADR-2 — MongoDB over PostgreSQL

**Context:** Either could serve this workload.

**Decision:** **MongoDB**, per stakeholder preference. The flexible `maintenance[]` array is ergonomic, and JSON-shaped document mapping reduces glue code.

**Consequences:** No `SELECT FOR UPDATE`. We compensate via ADR-1.

### ADR-3 — Redis as a hard dependency, not optional

**Context:** Redis serves three orthogonal purposes (lock, cache, counters). Each could be replaced (Mongo lease, no cache, Mongo aggregations). Should Redis be optional?

**Decision:** **Hard dependency.** Making it optional triples the wiring complexity and obscures which problems Redis actually solves. If Redis is unavailable, the allocator skips its cycle (REQ-NFR-5), which is correct degraded behavior.

**Consequences:** local dev requires `redis` container. `docker-compose.yml` makes this trivial.

### ADR-4 — No DI framework

**Context:** Go has `fx`, `dig`, `wire`. Worth using one?

**Decision:** **No.** The composition root in `cmd/scheduler/main.go` is ~50 lines of straightforward wiring. A framework would add cognitive load and runtime reflection without saving code at this size.

### ADR-5 — Cobra subcommands, not separate binaries

**Context:** `migrate` / `serve` / `report` could be separate binaries.

**Decision:** **One binary, three subcommands.** Simplifies `Makefile`, CI, container image. Cobra is idiomatic in Go CLIs.

### ADR-6 — `gocron/v2` over `robfig/cron`

**Context:** Two popular Go cron libraries.

**Decision:** **`gocron/v2`**. Type-safe API, modern, actively maintained, supports `DurationJob` natively (we don't need cron expressions for "every 1 minute").

### ADR-7 — `log/slog` over `zerolog` / `zap`

**Context:** Multiple structured loggers exist.

**Decision:** **stdlib `log/slog`**. Available since Go 1.21, no dependency, JSON+text handlers built in. For this scope, third-party loggers add no value.

### ADR-8 — Best-fit, not first-fit

**Context:** First-fit is simpler.

**Decision:** **Best-fit.** Same complexity (we already iterate all gates; we just sort instead of break). Demonstrates that allocation strategy is a deliberate choice, not an accident. See DES-§7.

**Consequences:** A single sort per flight; negligible cost.

### ADR-9 — No reshuffling

**Context:** Could move scheduled allocations to make room for new flights.

**Decision:** **Out of scope.** Reshuffling has real-world operational cost (gate-change announcements to passengers) and trends toward bin-packing, which is NP-hard offline. A single-step reshuffle could be implemented as an extension; documented as out-of-scope in REQ-§5.

### ADR-10 — Half-open interval semantics

**Context:** Should adjacent allocations (`a.until == b.from`) be considered overlapping?

**Decision:** **No.** Use half-open intervals `[from, to)`. Adjacent allocations are valid. This matches real-world airport operations (a gate is freed at the moment the previous flight pushes back).

**Consequences:** `Overlaps` is implemented as `a.From.Before(b.To) && a.To.After(b.From)` — strictly less-than/greater-than, not less-or-equal.

---

## 14. Project structure (full tree)

See REQUIREMENTS.md §1.2 and DES-§2.1. Reproduced for convenience:

```
airportlabs-gate-scheduler/
├── cmd/scheduler/main.go
├── internal/
│   ├── config/config.go
│   ├── domain/                    (gate, flight, allocation, policy, ports, errors)
│   ├── application/               (allocate_flights, report_stats)
│   ├── infrastructure/
│   │   ├── opensky/               (client, cache, dto)
│   │   ├── mongo/                 (connection, gate_repo, allocation_repo, migrations)
│   │   ├── redis/                 (client, lock, stats)
│   │   └── scheduler/             (gocron)
│   └── interfaces/cli/            (root, migrate, serve, report)
├── test/domain/policy_test.go
├── .env.example
├── docker-compose.yml
├── Makefile
├── go.mod
└── README.md
```
