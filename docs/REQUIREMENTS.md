# REQUIREMENTS — AirportLabs Gate Scheduler

> **Document type:** Software Requirements Specification (SRS)
> **Version:** 1.0
> **Audience:** Reviewer at AirportLabs, future maintainers, AI coding assistants.
> **Companion documents:** `DESIGN.md` (how it is built), `TASKS.md` (executable work breakdown).

---

## 1. Introduction

### 1.1 Purpose

This document specifies the functional and non-functional requirements of a backend service that periodically fetches flight arrivals from the OpenSky Network REST API, allocates each arriving flight to a free airport gate according to configurable rules, and reports statistics about allocations and gate availability.

### 1.2 Scope

The system is a self-contained Go application composed of:

- A one-shot `migrate` command that initializes the database with a fixed number of gates.
- A long-running `serve` command that hosts two cron jobs (allocator and reporter).
- A one-shot `report` command for ad-hoc statistics.

The system has no public HTTP API, no UI, and no external consumers other than the OpenSky API.

### 1.3 Definitions

| Term | Definition |
|---|---|
| **Gate** | A physical airport stand, identified by a stable string ID (e.g. `A1`, `B8`). |
| **Flight** | A unique aircraft arrival event, identified by `(icao24, observedAt)`. |
| **Allocation** | An assignment of one flight to one gate for a closed time window `[occupiesFrom, occupiesUntil)`. |
| **T** | The reference timestamp at which a flight is considered "first observed", used as `occupiesFrom`. The system uses OpenSky's `lastSeen` field for this. |
| **Maintenance window** | A time interval during which a gate is unavailable, regardless of allocations. |
| **Allocation duration** | A configurable `time.Duration` for which a gate is held by a flight. Default `1h30m`. |
| **Cron tick** | A single execution of a scheduled job. |
| **ICAO 24-bit address** | Unique aircraft identifier in lowercase hexadecimal (e.g. `3c4b26`). |
| **ICAO airport code** | Four-letter airport identifier (e.g. `EDDF` for Frankfurt). |

### 1.4 References

- AirportLabs challenge brief (PDF): the original Romanian-language requirements document.
- OpenSky Network REST API: `https://openskynetwork.github.io/opensky-api/rest.html`
- OpenSky `/flights/arrival` endpoint: returns flights that arrived at a given airport within a given time interval.

---

## 2. Functional requirements

### FR-1 — Database initialization

The system shall provide a `migrate` command that, on first run against an empty database:

- Creates exactly `ALLOCATION_GATE_COUNT` gates (default 20), with stable, predictable identifiers (`A1..A10`, `B1..B10`).
- Creates the indexes required by FR-3 atomicity guarantees (see DES-§4.2).
- Seeds at least one gate (`B8`) with a maintenance window covering the next 24 hours, as a verifiable demonstration of FR-3c.

The command shall be idempotent: running it on a populated database shall not produce duplicates and shall not error.

### FR-2 — Flight ingestion

The system shall provide a recurring job (allocator cron) that, on each tick:

- Computes a time window `[T_now − OPENSKY_LOOKBACK_HOURS, T_now]` clamped to a single UTC calendar day (per OpenSky API constraint).
- Calls `GET {OPENSKY_BASE_URL}/flights/arrival?airport={ICAO}&begin=...&end=...` authenticated with OAuth2 client credentials.
- Maps each returned `FlightData` to a domain `Flight` value object.
- Discards records with `null` callsign or `null` arrival airport (data integrity).
- Treats a `404 Not Found` response as an empty result, not as an error.

The target airport ICAO code (`OPENSKY_AIRPORT_ICAO`) shall be configurable via environment variable.

### FR-3 — Flight-to-gate allocation

For each ingested flight, the allocator shall attempt to allocate the flight to a gate, subject to the following rules:

#### FR-3a — Duration

Each allocation shall hold its gate for a duration equal to `ALLOCATION_DURATION` (default `1h30m`, configurable globally via environment variable). The window is `[T, T + duration)` where `T = flight.lastSeen` (the timestamp the flight was observed arriving).

#### FR-3b — Single occupancy

A gate shall hold at most one allocation at any moment. Two allocations on the same gate are forbidden if their windows overlap (open-interval overlap: `a.from < b.until && a.until > b.from`). Adjacent allocations (`a.until == b.from`) are permitted.

#### FR-3c — Maintenance windows

A gate shall not be allocatable during any of its declared maintenance windows. The system shall support multiple non-overlapping maintenance windows per gate. Maintenance windows are declared at migration time (FR-1) and can be edited directly in the database; they are not modifiable via API.

#### FR-3d — Best-fit selection

When more than one gate is eligible for a given flight, the system shall select the gate that minimizes the post-window gap to the next existing allocation (best-fit policy; see DES-§7). Rationale: minimize fragmentation.

#### FR-3e — Idempotency

The system shall not produce duplicate allocations for the same `(flight.icao24, flight.lastSeen)` pair, even if the cron job runs multiple times against the same OpenSky data. Duplicates are detected via a unique compound index (see DES-§4.2).

#### FR-3f — Atomicity

If two allocator instances run concurrently, they shall not both succeed in allocating the same gate to overlapping flights. The system shall provide this guarantee via a unique compound index on `(gateId, occupiesFrom)` and a Redlock-based scheduler-level lock (see DES-§8).

### FR-4 — Statistics reporting

The system shall provide a recurring job (reporter cron) and an equivalent one-shot CLI command (`report`) that produce a snapshot of:

- `totalGates` — number of gate documents.
- `activeGates` — gates with `status = "active"`.
- `gatesUnderMaintenance` — gates currently inside a maintenance window.
- `gatesCurrentlyFree` — active gates with no scheduled or active allocation overlapping `T_now`.
- `gatesCurrentlyBusy` — `activeGates − gatesCurrentlyFree − gatesUnderMaintenance`.
- `activeAllocations` — allocations whose window contains `T_now`.
- `scheduledAllocations` — allocations whose window starts after `T_now`.
- `allocationsSuccessToday` — count of successful allocations since 00:00 UTC today.
- `allocationsExceptionToday` — map of exception reason to count, since 00:00 UTC today.

The reporter cron shall log this snapshot at `INFO` level using structured logging. The `report` CLI command shall print the snapshot to stdout as pretty JSON and exit 0.

### FR-5 — Testing

The system shall include automated tests that exercise the most important business logic. At minimum, this includes:

- A table-driven unit test of the allocation policy (`AssignmentPolicy.CanAssign`) covering: free gate, inactive gate, overlapping maintenance, adjacent-but-not-overlapping maintenance, overlapping allocation in mid-window, allocation ending exactly at window start, and a completed allocation overlapping the window (which must be ignored).

The test target shall achieve 100% statement coverage of the policy function.

### FR-6 — Configuration

All operational parameters shall be configurable via environment variables, with sensible defaults documented in `.env.example`. No hard-coded URLs, durations, intervals, or credentials in source code.

### FR-7 — CLI surface

The system shall expose a single binary with three subcommands:

- `migrate` — runs FR-1, exits.
- `serve` — runs FR-2, FR-3, and FR-4 continuously until `SIGINT` or `SIGTERM`.
- `report` — runs FR-4 once, prints to stdout, exits.

All subcommands shall load the same `.env` configuration.

---

## 3. Non-functional requirements

### NFR-1 — Clarity & maintainability

The code shall be organized in Clean / Hexagonal Architecture with explicit separation between:

- A pure `domain` layer (no third-party imports).
- An `application` layer (use cases) that depends only on `domain`.
- An `infrastructure` layer (Mongo, Redis, HTTP, OAuth2) that implements `domain` ports.
- An `interfaces` layer (CLI) that wires the rest.

Cyclic imports across layers shall be impossible by construction. See DES-§2.

### NFR-2 — Idempotency

All side-effecting operations shall be safely re-runnable: the migration, the allocator cycle, the reporter cycle. This is enforced by FR-1 (idempotent upserts) and FR-3e (idempotent allocations).

### NFR-3 — Observability

Every cron tick shall produce one structured log line summarizing its outcome (success, exceptions, counts, duration). Logs shall be emitted via `log/slog` (stdlib), JSON formatter in production, text formatter in development. Log level shall be configurable via `LOG_LEVEL`.

### NFR-4 — Configurability

Every operational knob (poll interval, lookback window, allocation duration, lock TTL, cache TTL, etc.) shall be configurable via environment variable. See FR-6.

### NFR-5 — Resilience to OpenSky outages

A failed OpenSky API call shall not crash the service. The allocator cycle shall log the error, increment an exception counter, and exit cleanly. The next cycle shall retry from scratch.

### NFR-6 — Scale-out readiness

The codebase shall be safe to deploy as multiple replicas without code changes. This is achieved by FR-3f (atomicity) and the Redlock-based scheduler lock (DES-§8). The system is intentionally tested at single-instance scale; multi-instance is supported but not exercised in this challenge.

### NFR-7 — Type safety

The codebase shall not pass raw `bson.M` or `map[string]any` across layer boundaries. Every value crossing a port shall be a typed Go struct. DTOs are strictly local to the infrastructure layer that owns them.

### NFR-8 — Time correctness

All timestamps stored in the database, passed across layers, or compared in logic shall be in UTC. Local timezone handling, if any, exists only at presentation boundaries (CLI output formatting).

### NFR-9 — Test executability

Tests shall pass under `go test ./... -race -count=1`. Tests shall not require network access, OpenSky credentials, or running containers (use httptest, miniredis, in-memory fakes).

### NFR-10 — Build & run simplicity

A reviewer shall be able to clone the repository, copy `.env.example` to `.env`, fill in OpenSky credentials, and run `make up && make migrate && make serve` to see the system working end-to-end.

---

## 4. Constraints

### CONS-1 — OpenSky authentication

OpenSky deprecated HTTP Basic Auth. The system shall use the OAuth2 client-credentials flow against `auth.opensky-network.org`. Credentials are obtained from the OpenSky account page → API Clients.

### CONS-2 — OpenSky time-window limits

The `/flights/arrival` endpoint requires the `[begin, end]` interval to span at most a single UTC calendar day. The system shall clamp its lookback window accordingly.

### CONS-3 — OpenSky rate limits

Rate limits are aggressive (anonymous limited; authenticated higher but finite). The system mitigates rate-limit risk via Redis-backed response caching (DES-§6.2).

### CONS-4 — OpenSky data freshness

OpenSky's `/flights/arrival` endpoint serves data from a nightly batch — it is not a real-time schedule. The "first observed timestamp" `T` is therefore historical, not future. This is acceptable for this challenge; the system treats whatever time OpenSky returns as ground truth.

### CONS-5 — Storage technology

MongoDB 7 is the primary data store. The system shall not require Mongo replica sets or transactions. Atomicity is provided via unique compound indexes (DES-§4.2) and a distributed Redlock (DES-§8).

### CONS-6 — Redis availability

Redis is a hard dependency: the allocator does not run without an acquired Redlock. If Redis is unavailable, the allocator shall log an error and skip the cycle (NFR-5).

### CONS-7 — Single-airport scope

The system polls exactly one airport per process instance, controlled by `OPENSKY_AIRPORT_ICAO`. Multi-airport support is out of scope (see §5).

---

## 5. Out of scope

The following are intentionally not part of this challenge and shall not be implemented:

- HTTP / GraphQL / gRPC API for external consumers.
- Web UI or admin dashboard.
- Multi-airport support in a single process.
- User authentication, RBAC, audit logging.
- Reshuffling: moving previously-scheduled allocations to make room for new flights.
- Departure tracking: only arrivals are processed.
- Real-time push (WebSocket, SSE).
- Persistent message queue between OpenSky and the allocator.
- Distributed tracing / OpenTelemetry.
- Production-grade alerting / paging.
- Kubernetes manifests, Helm charts, Terraform.
- CI/CD pipelines.
- Performance benchmarking under load.

These are valuable extensions and may be discussed during interview, but are outside the deliverable.

---

## 6. Acceptance criteria

The deliverable is considered complete when **all** of the following hold:

| ID | Criterion | Source |
|---|---|---|
| AC-1 | `make up && make migrate && make serve` runs without errors against `EDDF`. | NFR-10 |
| AC-2 | After 2 minutes of `serve`, at least one allocation document exists in Mongo. | FR-2, FR-3 |
| AC-3 | `make report` prints a JSON snapshot with all fields from FR-4. | FR-4, FR-7 |
| AC-4 | `make test` passes with `-race -count=1`. | NFR-9 |
| AC-5 | `policy_test.go` covers all edge cases listed in FR-5. Statement coverage of `policy.go` is 100%. | FR-5 |
| AC-6 | `go vet ./...` and `gofmt -l .` produce no output. | NFR-1 |
| AC-7 | Re-running `make migrate` on a populated database does not duplicate gates and does not error. | FR-1 (idempotency) |
| AC-8 | Re-running the allocator cron against the same OpenSky data does not duplicate allocations. | FR-3e |
| AC-9 | Attempting to allocate a flight to `B8` while `B8` is in maintenance produces an exception logged with reason `gate_in_maintenance`, and no allocation is written. | FR-3c |
| AC-10 | Stopping `serve` with `Ctrl+C` shuts down within 5 seconds without goroutine leaks. | NFR-1 |
| AC-11 | The README clearly distinguishes AI-generated work from human contribution. | Challenge brief, "Notă privind utilizarea AI" |
| AC-12 | The `domain` package compiles with no third-party imports (only stdlib). | NFR-1 |

---

## 7. Open questions

None at the start of implementation. All decisions are recorded in `DESIGN.md` §13 (ADRs).
