# AirportLabs Gate Scheduler

> Allocator de porți de îmbarcare pentru un singur aeroport, alimentat din feed-ul public **OpenSky Network**. Poll-uiește periodic zborurile de sosire, le potrivește pe gate-uri active și libere folosind o politică de tip **best-fit**, și emite raportări la fiecare câteva minute.

[![Go](https://img.shields.io/badge/Go-1.23+-00ADD8?logo=go)](https://go.dev/)
[![MongoDB](https://img.shields.io/badge/MongoDB-7-47A248?logo=mongodb)](https://www.mongodb.com/)
[![Redis](https://img.shields.io/badge/Redis-7-DC382D?logo=redis)](https://redis.io/)
[![Docker](https://img.shields.io/badge/Docker-required-2496ED?logo=docker)](https://www.docker.com/)

---

## Cuprins

1. [Ce face produsul (business)](#1-ce-face-produsul-business)
2. [Arhitectură](#2-arhitectură)
3. [Stack tehnologic](#3-stack-tehnologic)
4. [Quick start](#4-quick-start)
5. [Configurare (variabile de mediu)](#5-configurare-variabile-de-mediu)
6. [Modelul de domeniu](#6-modelul-de-domeniu)
7. [Algoritmul de alocare](#7-algoritmul-de-alocare)
8. [Contracte externe (OpenSky)](#8-contracte-externe-opensky)
9. [Schema datelor (MongoDB) și chei (Redis)](#9-schema-datelor-mongodb-și-chei-redis)
10. [CLI și ieșirea raportului](#10-cli-și-ieșirea-raportului)
11. [Concurență, atomicitate, idempotență](#11-concurență-atomicitate-idempotență)
12. [Observabilitate](#12-observabilitate)
13. [Testare](#13-testare)
14. [Layout-ul repository-ului](#14-layout-ul-repository-ului)
15. [Stadiul implementării](#15-stadiul-implementării)
16. [Documente companion](#16-documente-companion)
17. [Considerații pentru producție](#17-considerații-pentru-producție)
18. [Contribuție AI vs human](#18-contribuție-ai-vs-human)

---

## 1. Ce face produsul (business)

Imaginează un aeroport mic-spre-mediu cu **un set fix de porți** (default: 20 — `A1..A10`, `B1..B10`). Operatorul are nevoie să știe, în orice moment:

1. **Care porți sunt libere acum?**
2. **Câte alocări au fost făcute astăzi cu succes? Câte excepții (și de ce)?**
3. **Care porți sunt în mentenanță și până când?**

Produsul rezolvă asta automat, fără intervenție umană:

- La fiecare **1 minut** (configurabil), un cron job descarcă lista de zboruri care **tocmai au sosit** la aeroportul țintă (default `EDDF` – Frankfurt) din OpenSky și încearcă să le aloce o poartă liberă pentru o fereastră de **`90 min`** (configurabil).
- La fiecare **5 minute** (configurabil), un alt cron emite un **raport JSON** cu numărul de gate-uri active, libere, în mentenanță, plus contoarele zilei.
- O comandă CLI `report` rulează aceeași raportare la cerere și o printează la stdout.

### De ce este non-trivial

- **OpenSky e flaky** – timp de raspuns variabil, ferestre de timp limitate la o zi UTC, deprecated Basic Auth → forțat OAuth2.
- **Nu vrem să suni de două ori** OpenSky pentru aceeași fereastră → cache Redis cu TTL.
- **Nu vrem alocări duplicate** dacă rulează două replici simultan → Redlock + index unic compus în Mongo.
- **Vrem rapoarte „acum"**, nu „la finalul zilei" → contoare incrementale Redis pe chei datate.

### Reguli de business

| Regulă | Detaliu |
|---|---|
| Durata alocării | `[T, T + 90min)` unde `T = flight.lastSeen` (momentul observării sosirii) |
| Gate eligibil | `status == "active"` ȘI nu se află într-o fereastră de mentenanță în `[T, T+D)` |
| Suprapunere | Semantică **half-open**: `[a,b)` și `[c,d)` se suprapun ⇔ `a < d ∧ c < b`. Intervalele adiacente NU se suprapun. |
| Selecție gate | **Best-fit** — gate-ul cu cea mai mică „oră a următoarei alocări" după `T+D` (minimizează fragmentarea) |
| Idempotență | Două executări consecutive cu același set de zboruri → 0 alocări noi în a doua |
| Mentenanță | Listă de ferestre `[from, to)` atașate documentului `gate` |
| Excepții | `no_free_gate`, `gate_in_maintenance`, `all_candidates_raced`, `opensky_error` (toate contorizate per zi în Redis) |

---

## 2. Arhitectură

### 2.1 Stilul – Clean / Hexagonal Architecture

Patru straturi, dependențe doar dinspre exterior spre interior:

```
┌───────────────────────────────────────────────────────────┐
│ interfaces/cli      cobra commands: migrate, serve, report│
└───────────────────────────────────────────────────────────┘
                     ▲ wire-up via composition root
┌───────────────────────────────────────────────────────────┐
│ infrastructure/     mongo  │  redis  │  opensky  │  gocron│
│                     repos  │  lock   │  http     │  cron  │
└───────────────────────────────────────────────────────────┘
                     ▲ implementează port-urile din domain
┌───────────────────────────────────────────────────────────┐
│ application/        AllocateFlightsUseCase                │
│                     ReportStatsUseCase                    │
└───────────────────────────────────────────────────────────┘
                     ▲ utilizează tipuri și port-uri pure
┌───────────────────────────────────────────────────────────┐
│ domain/             Gate, Flight, Allocation,             │
│                     AssignmentPolicy (pură, fără I/O)     │
│                     Ports: GateRepository, FlightSource…  │
└───────────────────────────────────────────────────────────┘
```

**Regula de aur:** `internal/domain/` nu importă **nimic** în afară de stdlib. Verificat în CI.

### 2.2 Topologia la runtime

Un singur binar `scheduler` cu trei subcomenzi:

```
                 ┌─────────────────────────────────┐
                 │       scheduler  (un binar)     │
                 ├─────────────────────────────────┤
                 │  migrate  │  serve   │  report  │
                 └─────┬─────┴────┬─────┴────┬─────┘
                       │          │          │
        ┌──────────────┘          │          └──────────┐
        ▼                         ▼                     ▼
   creează indexuri         allocator cron           citește
   + 20 gates               + reporter cron          stats Redis
                            (rulează blocant)        + Mongo,
                                                     scrie JSON
```

### 2.3 Diagramă de tick (allocator)

```
      [gocron tick: cfg.Cron.AllocatorInterval]
                       │
                       ▼
        [redis Redlock: scheduler:allocator]
                       │ (acquired? altfel → exit clean, alt replic e busy)
                       ▼
      ┌──────────────────────────────────────┐
      │  AllocateFlightsUseCase.Execute()    │
      └──────────────────────────────────────┘
                       │
                       ├─► FlightSource.GetArrivals(EDDF, from, to)
                       │       └─► CachedClient (Redis GET / SET TTL)
                       │             └─► OpenSky HTTP (OAuth2)
                       │
                       │  pentru fiecare flight:
                       ├─► AllocationRepo.FindByFlight   (skip dacă există)
                       ├─► GateRepo.FindAllActive
                       ├─► pentru fiecare gate:
                       │     ├─► AllocationRepo.FindOverlapping
                       │     └─► AssignmentPolicy.CanAssign  (pură)
                       ├─► pick best-fit
                       ├─► AllocationRepo.Create  (atomic, unique index)
                       │     └─► dacă duplicat → încearcă următorul candidat
                       └─► StatsRecorder.IncAllocationSuccess / Exception
                       │
                       ▼
            [release Redlock]   [log JSON summary]
```

---

## 3. Stack tehnologic

| Strat | Tehnologie | De ce |
|---|---|---|
| Limbaj | **Go 1.23** | static, single-binary, ecosistem matur pentru concurrency |
| CLI | `spf13/cobra` | standard de facto, sub-comenzi clare |
| Config | `spf13/viper` | citește `.env` + env vars, validare typed |
| Bază de date | **MongoDB 7** | doc-store flexibil pentru `gates` cu listă de mentenanțe; index unic compus = atomicitate fără tranzacții (ADR-1) |
| Driver Mongo | `go.mongodb.org/mongo-driver/v2` | oficial, context-aware |
| Cache + lock | **Redis 7** | Redlock via `go-redsync/redsync/v4`, cache OpenSky cu TTL, contoare INCR |
| Driver Redis | `redis/go-redis/v9` | standard, suportă context |
| Cron | `go-co-op/gocron/v2` | scheduler in-process, joburi cu durată fixă |
| HTTP/OAuth2 | `golang.org/x/oauth2/clientcredentials` | refresh automat de token (CONS-1) |
| Logging | `log/slog` (stdlib) | JSON structurat, fără dependențe externe (NFR-3) |
| Test | `stretchr/testify` + `alicebob/miniredis/v2` + `httptest` | fără rețea, fără containere |
| Runtime imagine | **alpine:3.21** (multi-stage build) | imagine finală ~14 MB; fără toolchain Go în prod |
| Dev runtime | **Docker + Docker Compose** | toolchain Go rulat exclusiv prin containere `golang:1.23`; mongo + redis + scheduler în compose |

> **Notă de mediu:** întregul lanț de dezvoltare (build, test, vet, run) trece prin Docker — nu este nevoie de Go instalat pe gazdă.

---

## 4. Quick start

**Cerințe:** Doar `docker` + `docker compose` (Docker Desktop sau echivalent).

### 4.1 Deploy complet (recomandat)

```bash
# 1. Configurează credentials OpenSky
cp .env.example .env
# editează .env: completează OPENSKY_CLIENT_ID și OPENSKY_CLIENT_SECRET
# (creează un client API la https://opensky-network.org/ → Account → API Clients)

# 2. Rulează migrarea o singură dată (creează indexuri + 20 gates, B8 cu mentenanță demo)
make up       # pornește mongo + redis
make migrate  # → "Migration completed: 20 gates seeded, 4 indexes created"

# 3. Buildează imaginea și pornește tot stack-ul (mongo + redis + scheduler)
make deploy   # → docker compose up -d --build
              # al-scheduler pornește automat cu `scheduler serve`

# 4. Urmărește log-urile live
make logs     # sau: docker logs -f al-scheduler

# 5. Raport ad-hoc (în alt terminal, în timp ce serve rulează)
make report   # printează JSON la stdout

# Oprire
make down     # oprește toate containerele
```

### 4.2 Mod dev (fără imagine Docker — binarul rulat direct)

```bash
make up       # mongo + redis
make migrate  # seed
make serve    # blochează, Ctrl-C pentru oprire — util pentru development
make report   # snapshot ad-hoc
```

```bash
make test     # rulează toate testele cu -race (fără rețea, fără credentials)
make logs     # tail compose logs
make down     # oprește containerele
make clean    # șterge bin/, coverage
```

> **Stadiu actual:** Toate task-urile 1–12 complete. Cronul rulează ca serviciu Docker persistent (`al-scheduler`). Vezi [Stadiul implementării](#15-stadiul-implementării).

---

## 5. Configurare (variabile de mediu)

Toate valorile se citesc din `.env` (override-uite de `process env`). Fără hard-coding în sursă (REQ-FR-6).

| Variabilă | Default | Rol |
|---|---|---|
| `OPENSKY_CLIENT_ID` | — *(obligatoriu)* | client OAuth2 pentru OpenSky |
| `OPENSKY_CLIENT_SECRET` | — *(obligatoriu)* | secret OAuth2 |
| `OPENSKY_TOKEN_URL` | `https://auth.opensky-network.org/auth/realms/opensky-network/protocol/openid-connect/token` | endpoint token |
| `OPENSKY_BASE_URL` | `https://opensky-network.org/api` | endpoint REST |
| `OPENSKY_AIRPORT_ICAO` | `EDDF` | ICAO-ul aeroportului poll-uit (un singur airport per proces) |
| `OPENSKY_LOOKBACK_HOURS` | `2h` | cât de mult în trecut căutăm sosiri |
| `ALLOCATION_DURATION` | `1h30m` | durata blocării unei porți |
| `ALLOCATION_GATE_COUNT` | `20` | număr total de gate-uri seedate (split egal A/B) |
| `MONGO_URI` | `mongodb://mongo:27017` | hostname-ul `mongo` din rețeaua `airportlabs` |
| `MONGO_DATABASE` | `airportlabs` | DB name |
| `MONGO_TIMEOUT` | `10s` | timeout default per operație |
| `REDIS_ADDR` | `redis:6379` | hostname-ul `redis` din rețeaua compose |
| `REDIS_PASSWORD` | *(gol)* | parolă (dacă există) |
| `REDIS_DB` | `0` | DB index |
| `REDIS_LOCK_TTL` | `30s` | TTL al Redlock-ului allocator |
| `REDIS_OPENSKY_CACHE_TTL` | `60s` | TTL pentru răspunsurile OpenSky cache-uite |
| `CRON_ALLOCATOR_INTERVAL` | `1m` | cât de des rulează allocator |
| `CRON_REPORTER_INTERVAL` | `5m` | cât de des emite raportul cronul |
| `LOG_LEVEL` | `info` | `debug \| info \| warn \| error` |

> Pentru rulare host-local (binar pe Mac/Linux fără container), schimbă `MONGO_URI=mongodb://localhost:27017` și `REDIS_ADDR=localhost:6379`.

### 5.1 API-ul pachetului `internal/config`

```go
cfg, err := config.Load(".env")   // citește .env (dacă există) + env vars
if err != nil { /* err listează TOATE câmpurile invalide într-un singur mesaj */ }

cfg.OpenSky.ClientID          // string
cfg.OpenSky.LookbackWindow    // time.Duration, parsat din "2h", "1h30m", "5s"
cfg.Allocation.Duration       // time.Duration
cfg.Allocation.GateCount      // int
cfg.Mongo.URI / Database / Timeout
cfg.Redis.Addr / Password / DB / LockTTL / OpenSkyCacheTTL
cfg.Cron.AllocatorInterval / ReporterInterval
cfg.LogLevel                  // "debug" | "info" | "warn" | "error"
```

**Reguli validate la `Load()`:**

- toate `OPENSKY_*`, `MONGO_URI`, `MONGO_DATABASE`, `REDIS_ADDR` sunt non-vide
- toate duratele sunt strict pozitive (un string neparsabil ⇒ `0` ⇒ raportat)
- `ALLOCATION_GATE_COUNT > 0`
- `LOG_LEVEL ∈ {debug, info, warn, error}` (case-insensitive)
- erorile sunt **agregate** într-un singur mesaj (`invalid configuration: X is required; Y must be a positive duration; ...`) — operatorul vede tot ce lipsește dintr-un singur restart, nu o variabilă lipsă pe restart.

**Sursele și precedența** (viper):

```
ENV var (proces)   ►   .env file (cwd)   ►   defaults() din config.go
```

Lipsa fișierului `.env` nu este eroare. Doar erorile reale (fișier malformat, permission denied) se propagă din `Load`.

---

## 6. Modelul de domeniu

```
       Flight                                 Gate
       ──────                                 ────
      icao24      string                     id           string  (ex: "A1")
      callsign    string                     status       "active" | "inactive"
      origin      string  (ICAO depart.)     maintenance  []MaintenanceWindow
      destination string  (ICAO sosire)
      lastSeen    time.Time   (UTC)                   ▲
                                                      │ are 0..N
                  │                                   │
                  │ generează                MaintenanceWindow
                  ▼                          ─────────────────
            Allocation                         from   time.Time (UTC)
            ──────────                         to     time.Time (UTC)
            id            string
            gateId        string  ◄── FK soft → Gate.id
            flightIcao24  string
            flightCallsign string
            occupiesFrom  time.Time           [from, to) half-open
            occupiesTo    time.Time
            status        "scheduled" | "completed"
            createdAt     time.Time
```

### Politica (pură, fără I/O)

```go
// internal/domain/policy.go
type AssignmentPolicy struct{}

func (p AssignmentPolicy) CanAssign(
    gate Gate,
    existing []Allocation,
    from, to time.Time,
) error {
    // 1. status check
    if gate.Status != GateStatusActive { return ErrGateInactive }
    // 2. mentenanță (half-open overlap)
    if gate.IsUnderMaintenance(from, to) { return ErrGateInMaintenance }
    // 3. alocări existente (ignoră "completed")
    for _, a := range existing {
        if a.Status == AllocationCompleted { continue }
        if a.Overlaps(from, to) { return ErrGateOccupied }
    }
    return nil
}
```

Această funcție este testată tabular (Task 3, [test/domain/policy_test.go](test/domain/policy_test.go)) cu 11 cazuri — incluzând adiacența exactă pe `T` și `T+D`, mentenanțe multiple, alocări `completed` ignorate, și diferența `scheduled` vs `active` (ambele blochează gate-ul).

### 6.1 Port-urile (interfețe în `domain/ports.go`)

```go
type GateRepository interface {
    FindAllActive(ctx context.Context) ([]Gate, error)
    FindByID(ctx context.Context, id string) (*Gate, error)
}

type AllocationRepository interface {
    FindOverlapping(ctx context.Context, gateID string, from, to time.Time) ([]Allocation, error)
    FindAllActive(ctx context.Context) ([]Allocation, error)
    FindByFlight(ctx context.Context, icao24 string, observedAt time.Time) (*Allocation, error)
    Create(ctx context.Context, a Allocation) error // ErrDuplicateAllocation pe unique-index violation
}

type FlightSource interface {
    GetArrivals(ctx context.Context, airport string, from, to time.Time) ([]Flight, error)
}
```

### 6.2 Erori sentinel (`domain/errors.go`)

| Sentinel | Când apare |
|---|---|
| `ErrGateInactive` | gate marcat `inactive` |
| `ErrGateInMaintenance` | măcar o fereastră de mentenanță suprapune `[T, T+D)` |
| `ErrGateOccupied` | există o alocare non-`completed` care suprapune fereastra |
| `ErrNoFreeGate` | nicio alocare nu a avut succes pentru un zbor |
| `ErrDuplicateAllocation` | unique index `(gateId, occupiesFrom)` sau `(flightIcao24, occupiesFrom)` violat |
| `ErrGateNotFound` / `ErrAllocationNotFound` | repo-ul nu găsește înregistrarea (rezervat pentru Task 4) |

Toate sunt verificate cu `errors.Is`, niciodată prin string-comparison (NFR-1).

### 6.3 Garanții ale stratului `domain/`

- **Zero importuri non-stdlib.** Verificat în CI cu:
  ```bash
  go list -deps -f '{{.ImportPath}}' ./internal/domain | sort -u \
    | grep -v '^github.com/alinaionescu' | grep -E '^[^[:space:]]*\.[^[:space:]]*/'
  ```
  Output gol = pass.
- **`AssignmentPolicy.CanAssign` la 100% acoperire** (`go tool cover -func`).
- **Toate timpurile sunt UTC** (NFR-8). Domain nu citește niciodată ceasul.

---

## 7. Algoritmul de alocare

### 7.1 Pseudocod (per tick)

```
now ← UTC()
window ← [now − LookbackHours, now] clampat la o singură zi UTC
flights ← FlightSource.GetArrivals(airport, window)

pentru fiecare f ∈ flights:
    1. dacă AllocationRepo.FindByFlight(f.icao24, f.lastSeen) există → SKIP
    2. T ← f.lastSeen ; D ← cfg.AllocationDuration
    3. gates ← GateRepo.FindAllActive()
    4. candidates ← []
       pentru fiecare g ∈ gates:
           existing ← AllocationRepo.FindOverlapping(g.id, T, T+D)
           dacă policy.CanAssign(g, existing, T, T+D) == nil:
               score ← min(a.OccupiesFrom > T+D pentru a ∈ all_g_allocations)
               candidates.push((g, score))
    5. sortează candidates după score crescător (best-fit)
    6. pentru fiecare (g, _) ∈ candidates:
           err ← AllocationRepo.Create(Allocation{gateId: g.id, …})
           dacă err == nil → IncAllocationSuccess(); break
           dacă err == ErrDuplicateAllocation → continuă (raced)
           altfel → IncAllocationException(reason); break
    7. dacă toate candidatele au pierdut race → IncAllocationException("all_candidates_raced")
    dacă candidates == ∅ → IncAllocationException("no_free_gate")
```

### 7.2 Funcția de scor (best-fit)

> *„Cel mai bun gate pentru un zbor este cel care îți strică cel mai puțin următoarea fereastră liberă."*

`score(g) = min{ a.occupiesFrom − (T+D) : a ∈ alocările g cu a.occupiesFrom ≥ T+D }`. Un scor mic ⇒ următoarea alocare existentă vine imediat după → folosim acest gate, nu risipim un slot mare. Default `+∞` dacă nu există nimic după `T+D` (păstrează gate-urile „goale" pentru alocări ulterioare).

### 7.3 Complexitate

`O(G · A_g)` per zbor, unde `G` = nr gates, `A_g` = nr alocări/gate în zi. Pentru `G=20`, banal. La scară de aeroport mare, ar trebui batch-uit pe `gateId` într-un singur query (vezi „Production considerations" din DESIGN.md).

---

## 8. Contracte externe (OpenSky)

### 8.1 Autentificare (OAuth2 client credentials)

```
POST {OPENSKY_TOKEN_URL}
Content-Type: application/x-www-form-urlencoded
grant_type=client_credentials&client_id=…&client_secret=…
        │
        ▼
{ "access_token": "…", "expires_in": 1800, "token_type": "Bearer" }
```

Refresh-ul este automat (`golang.org/x/oauth2/clientcredentials.Config.Client`).

### 8.2 Endpoint sosiri

```
GET {OPENSKY_BASE_URL}/flights/arrival
    ?airport=EDDF
    &begin=1714291200          (Unix sec, UTC)
    &end=1714298400
Authorization: Bearer <token>
```

**Constrângere CONS-2:** `[begin, end]` trebuie să fie în aceeași zi calendaristică UTC. Aplicația clamează automat (jurnalizat ca `WARN`).

### 8.3 Răspuns (DTO upstream)

```json
[
  {
    "icao24": "3c6589",
    "firstSeen": 1714290000,
    "estDepartureAirport": "EHAM",
    "lastSeen": 1714293600,
    "estArrivalAirport": "EDDF",
    "callsign": "DLH123  ",
    "estDepartureAirportHorizDistance": 12,
    "estDepartureAirportVertDistance": 5,
    "estArrivalAirportHorizDistance": 8,
    "estArrivalAirportVertDistance": 3,
    "departureAirportCandidatesCount": 1,
    "arrivalAirportCandidatesCount": 1
  }
]
```

### 8.4 Mapare DTO → `domain.Flight`

| Câmp DTO | Câmp domain | Notă |
|---|---|---|
| `icao24` | `Icao24` | obligatoriu |
| `callsign` | `Callsign` | trim space; **null/gol → drop record** |
| `estDepartureAirport` | `Origin` | nullable string |
| `estArrivalAirport` | `Destination` | **null → drop record** |
| `lastSeen` (Unix sec) | `LastSeen` | `time.Unix(v, 0).UTC()` |

Coduri de status:
- `200 OK` → decode + map.
- `404 Not Found` → `[]Flight{}, nil` (aeroportul fără sosiri în fereastră — caz normal).
- `5xx`/altele → eroare wrapped cu snippet body, contorizată ca `opensky_error`.

---

## 9. Schema datelor (MongoDB) și chei (Redis)

### 9.1 Colecția `gates`

```json
{
  "_id": "B8",
  "status": "active",
  "maintenance": [
    { "from": "2026-04-28T00:00:00Z", "to": "2026-04-29T00:00:00Z" }
  ],
  "createdAt": "2026-04-28T10:00:00Z",
  "updatedAt": "2026-04-28T10:00:00Z"
}
```

Identifier-ele sunt deterministe: `A1..A10`, `B1..B10`. La `migrate`, B8 primește o fereastră de mentenanță demo de 24h dacă nu are deja una (idempotent prin `$setOnInsert` + `$size:0` filter).

### 9.2 Colecția `allocations`

```json
{
  "_id": "ObjectId(…)",
  "gateId": "A3",
  "flightIcao24": "3c6589",
  "flightCallsign": "DLH123",
  "occupiesFrom": "2026-04-28T11:00:00Z",
  "occupiesTo":   "2026-04-28T12:30:00Z",
  "status": "scheduled",
  "createdAt": "2026-04-28T11:00:05Z"
}
```

### 9.3 Indexuri

| # | Cheie | Tip | Scop |
|---|---|---|---|
| 1 | `{ gateId: 1, occupiesFrom: 1 }` | **unique** | atomicitate (ADR-1): două inserturi pentru același `(gate, T)` = conflict → `ErrDuplicateAllocation` |
| 2 | `{ flightIcao24: 1, occupiesFrom: 1 }` | unique | idempotența pe zbor (rerun fără duplicate) |
| 3 | `{ gateId: 1, occupiesTo: 1 }` | normal | accelerează `FindOverlapping` |
| 4 | `{ status: 1, occupiesFrom: 1 }` | normal | rapoarte / gc viitor |

### 9.3.0 Migrarea (`RunMigrations`)

```go
res, err := mongo.RunMigrations(ctx, db, cfg)
// res.IndexesCreated  → 4   (idempotent — Mongo nu re-creează)
// res.GatesUpserted   → 20  (= cfg.Allocation.GateCount)
// res.MaintenanceSeed → true la primul run, false ulterior
```

**Pași și garanții (DESIGN §4.2, ADR-7):**

1. **Indexuri:** cele 4 din `allocations` (`uniq_gate_occupies_from`, `gate_occupies_until`, `uniq_flight_observed_at`, `status`) prin `Indexes().CreateMany`. Re-rularea este NoOp pe spec identic.
2. **Gate-uri:** `A1..A(N/2)`, `B1..B(N/2)` cu `N = ALLOCATION_GATE_COUNT` (default 20, rotunjit în sus pentru valori impare). Folosește `UpdateOne($setOnInsert, upsert=true)` astfel încât **edit-urile manuale ale operatorului supraviețuiesc** unei re-rulări (verificat în smoke: `A1` setat manual la `inactive` rămâne `inactive` după două re-rulări).
3. **Mentenanță demo pe B8:** o fereastră `[now, now+24h)` este împinsă **doar dacă** `maintenance` lipsește sau este `[]`. Filtrul `{$or:[{maintenance:{$size:0}},{maintenance:{$exists:false}}]}` plus `$push` garantează că nu se duplică la re-rulare și nu suprascrie ferestrele existente.

**Rezultat smoke (împotriva mongo:7 în compose):**

```
run1: indexes=4 gates_upserted=20 maint_seeded=true  gates_total=20 b8_maint_len=1
run2: indexes=4 gates_upserted=20 maint_seeded=false gates_total=20 b8_maint_len=1
```

> Funcția este apelată de subcomanda `scheduler migrate` (Task 11 ✅), care printează rezultatul ca o singură linie: `Migration completed: 20 gates seeded, 4 indexes created, maintenance seeded=true`.

### 9.3.1 API-ul pachetului `internal/infrastructure/mongo`

```go
client, db, err := mongo.Connect(ctx, cfg.Mongo)
defer client.Disconnect(context.Background())

gateRepo  := mongo.NewGateRepository(db)        // → domain.GateRepository
allocRepo := mongo.NewAllocationRepository(db)  // → domain.AllocationRepository
```

**Reguli respectate:**

- Constructorii returnează **port-uri din `domain`** — call site-urile nu pot atinge driver-ul.
- BSON-shape (`gateDoc`, `allocationDoc`, `maintenanceWindowDoc`) este **strict privat** pachetului. Mapping-ul către/dinspre `domain.*` se face în helperele `*FromBSON` / `*ToBSON` (NFR-7).
- Toate timpurile sunt forțate la `.UTC()` la encode și decode (NFR-8).
- `Create()` mapează `mongo.IsDuplicateKeyError(err)` → `domain.ErrDuplicateAllocation` (contractul ADR-1).
- `FindByID` returnează `domain.ErrGateNotFound` dacă nu există documentul (în loc de `mongo.ErrNoDocuments`).
- `FindByFlight` returnează `(nil, nil)` la „nu există" (semantica de idempotency-check folosită de allocator).
- Cursorele se închid în `defer cur.Close(ctx)`; nu trec niciodată dincolo de marginea repo-ului.
- `connection.Connect()` face `Ping` cu `cfg.Mongo.Timeout`; pe eșec, deconectează clientul înainte de a returna eroarea (no leak).

### 9.3.2 API-ul pachetului `internal/infrastructure/redis`

```go
// Client
rdb, err := redis.New(cfg.Redis)   // PING la conectare; eroare dacă Redis e jos
defer rdb.Close()

// Lock
lock := redis.NewSchedulerLock(rdb)
err := lock.WithLock(ctx, "scheduler:allocator", cfg.Redis.LockTTL, func() error {
    // rulează DOAR dacă lockul a fost achiziționat
    return allocator.Execute(ctx, airport)
})
// err == nil și fn NE-apelat → altă replică deținea lockul (contention, not an error)
// err == nil și fn apelat    → succes
// err != nil                 → eroare Redis sau fn a returnat eroare

// Stats
stats := redis.NewStatsRecorder(rdb)
stats.IncAllocationSuccess(ctx)               // INCR stats:allocations:success:YYYY-MM-DD
stats.IncAllocationException(ctx, "reason")  // INCR stats:allocations:exception:reason:YYYY-MM-DD

success, exceptions, err := stats.GetTodayCounters(ctx)
// success    int64
// exceptions map[string]int64  e.g. {"no_free_gate": 2, "opensky_error": 1}
```

**Comportament `WithLock`:**

```
Goroutine A ─► LockContext(tries=1, ttl=30s)
                 │ success → fn()
Goroutine B ─► LockContext(tries=1, ttl=30s)
                 │ ErrFailed (contention) → return nil   ← NU eroare
```

Smoke confirmat: 2 goroutine concurente → `fn` rulat exact **o dată**.

**Chei Redis generate:**

| Cheie | Exemplu | Operație |
|---|---|---|
| `scheduler:allocator` | *(Redlock intern)* | `SET NX PX <ttl>` |
| `opensky:arrivals:{ICAO}:{begin}:{end}` | `opensky:arrivals:EDDF:1714291200:1714298400` | `GET` / `SET EX` |
| `stats:allocations:success:YYYY-MM-DD` | `stats:allocations:success:2026-04-28` | `INCR` |
| `stats:allocations:exception:<reason>:YYYY-MM-DD` | `stats:allocations:exception:no_free_gate:2026-04-28` | `INCR` |

Datele sunt UTC (`time.Now().UTC().Format("2006-01-02")`) — DST nu poate deplasa granița zilei (NFR-8).

### 9.4 Chei Redis

| Pattern | TTL | Cine scrie | Cine citește |
|---|---|---|---|
| `scheduler:allocator` | `REDIS_LOCK_TTL` | Redlock acquire | Redlock release |
| `opensky:arrivals:{ICAO}:{begin}:{end}` | `REDIS_OPENSKY_CACHE_TTL` | `CachedClient.Set` | `CachedClient.Get` |
| `stats:allocations:success:YYYY-MM-DD` | (fără TTL inițial) | `IncAllocationSuccess` (`INCR`) | `ReportStatsUseCase` |
| `stats:allocations:exception:{reason}:YYYY-MM-DD` | (fără TTL inițial) | `IncAllocationException` (`INCR`) | `ReportStatsUseCase` |

> **Nota:** datele cheilor `stats:*` sunt în UTC pentru a nu „muta" granița zilei prin DST.

### 9.5 API-ul pachetului `internal/infrastructure/opensky`

```go
// Client de bază (OAuth2 + HTTP)
client := opensky.New(cfg, logger)           // → domain.FlightSource
// sau, în teste, cu http.Client injectat:
client := opensky.NewWithHTTPClient(baseURL, httpClient, logger)

flights, err := client.GetArrivals(ctx, "EDDF", from, to)
// • Fereastra [from, to) este clamped automat la o singură zi UTC (CONS-2)
// • 404 OpenSky → []domain.Flight{}, nil  (caz normal, fără sosiri)
// • 5xx / altele → eroare cu status + snippet body
// • Recorduri cu callsign null sau arrivalAirport null → silențios eliminate
```

**Comportament clamping (CONS-2):**

```
from = 2026-04-27T22:00Z   to = 2026-04-28T02:00Z
                  │
                  ▼  (fereastră cross-midnight → WARN + clamp)
from = 2026-04-28T00:00Z   to = 2026-04-28T02:00Z
```

**Test cases (`client_test.go`) — rulează cu `httptest`, fără rețea reală:**

| Test | Scenariu |
|---|---|
| `TestGetArrivals_Success` | Server 200 cu DTO valid → flight mappat corect (callsign trimmed) |
| `TestGetArrivals_NotFound` | Server 404 → `[]Flight{}, nil` |
| `TestGetArrivals_ServerError` | Server 500 → eroare wrappată cu status |
| `TestGetArrivals_NullCallsignDropped` | DTO cu callsign null eliminat; cel valid returnat |
| `TestGetArrivals_NullArrivalAirportDropped` | DTO cu arrivalAirport null eliminat |
| `TestGetArrivals_WindowClampedToSingleDay` | `from` în ziua anterioară → parametrul `begin` trimis e midnight azi |

### 9.6 API-ul pachetului `internal/infrastructure/opensky` (cache decorator)

```go
// CachedClient împachetează orice domain.FlightSource cu cache Redis.
// Același constructor ca opensky.New, dar cu layer de caching transparent.
cached := opensky.NewCachedClient(opensky.New(cfg, logger), rdb, cfg.Redis.OpenSkyCacheTTL)

flights, err := cached.GetArrivals(ctx, "EDDF", from, to)
// • Cache hit  → JSON din Redis, inner.GetArrivals NU e apelat
// • Cache miss → inner apelat, rezultat scris în Redis cu TTL
// • Write Redis eșuează → WARN log, rezultatul e returnat oricum (best-effort)
// • Entry corupt în Redis → ignorat, fall-through la inner
```

**Cheie cache:** `opensky:arrivals:{airport}:{from.Unix()}:{to.Unix()}`

**Test cases (`cache_test.go`) — rulează cu `miniredis`, fără Redis real:**

| Test | Scenariu |
|---|---|
| `TestCachedClient_FirstCallHitsInner` | Primul apel → inner invocat 1 dată; flight returnat |
| `TestCachedClient_SecondCallUsesCache` | Al doilea apel cu aceiași parametri → inner NU e invocat |
| `TestCachedClient_AfterTTLHitsInnerAgain` | `mr.FastForward(ttl+1s)` → entry expirat → inner invocat din nou |
| `TestCachedClient_DifferentAirportCacheMiss` | Alt `airport` → cheie diferită → cache miss → inner invocat |

---

## 10. CLI și ieșirea raportului

```
scheduler  --config .env  <subcomandă>
           │
           ├─ migrate     # one-shot: creează indexuri + seed gate-uri
           ├─ serve       # blochează: pornește allocator + reporter cron
           └─ report      # one-shot: printează JSON cu starea curentă la stdout
```

### 10.1 Exemplu de output `report`

Output real din `make demo-clean` (21 zboruri din mocksky, B8 în mentenanță, 19 alocate, 2 excepții `gate_in_maintenance`):

```json
{
  "generatedAt": "2026-04-29T17:36:41.339664238Z",
  "airport": "EDDF",
  "totalGates": 20,
  "activeGates": 19,
  "gatesCurrentlyFree": 0,
  "gatesCurrentlyBusy": 19,
  "gatesUnderMaintenance": [
    {
      "gateId": "B8",
      "windows": [
        { "from": "2026-04-29T17:36:39.686Z", "to": "2026-04-30T17:36:39.686Z" }
      ]
    }
  ],
  "allocationsToday": {
    "success": 19,
    "exceptions": { "gate_in_maintenance": 2 }
  },
  "activeAllocations": 19,
  "scheduledAllocations": 0,
  "currentlyOccupied": [
    { "gateId": "A1", "flight": "CFG4086", "until": "2026-04-29T18:36:40Z" },
    { "gateId": "A2", "flight": "DLH97F",  "until": "2026-04-29T18:31:40Z" },
    { "gateId": "A3", "flight": "CFG4180", "until": "2026-04-29T18:23:40Z" },
    { "gateId": "A4", "flight": "BAW123",  "until": "2026-04-29T18:15:00Z" },
    { "gateId": "A5", "flight": "EZY3472", "until": "2026-04-29T18:05:00Z" },
    { "gateId": "A6", "flight": "RYR4421", "until": "2026-04-29T17:55:00Z" },
    { "gateId": "A7", "flight": "IBE3921", "until": "2026-04-29T17:45:00Z" },
    { "gateId": "A8", "flight": "AUA832",  "until": "2026-04-29T17:38:20Z" },
    { "gateId": "A9", "flight": "AFR682",  "until": "2026-04-29T17:42:34Z" },
    { "gateId": "A10","flight": "SWR224",  "until": "2026-04-29T17:46:48Z" },
    { "gateId": "B1", "flight": "KLM539",  "until": "2026-04-29T17:51:02Z" },
    { "gateId": "B2", "flight": "EWG4591", "until": "2026-04-29T17:55:16Z" },
    { "gateId": "B3", "flight": "AZA424",  "until": "2026-04-29T17:59:30Z" },
    { "gateId": "B4", "flight": "CSA731",  "until": "2026-04-29T18:03:44Z" },
    { "gateId": "B5", "flight": "FIN713",  "until": "2026-04-29T18:07:58Z" },
    { "gateId": "B6", "flight": "LOT437",  "until": "2026-04-29T18:12:12Z" },
    { "gateId": "B7", "flight": "TAP927",  "until": "2026-04-29T18:16:26Z" },
    { "gateId": "B9", "flight": "BEL753",  "until": "2026-04-29T18:20:40Z" },
    { "gateId": "B10","flight": "WZZ641",  "until": "2026-04-29T18:24:54Z" }
  ]
}
```

> `gatesCurrentlyFree: 0` — toate cele 19 gate-uri active sunt ocupate. `gate_in_maintenance: 2` — ultimele 2 zboruri (SAS1847, VLG2831) nu au primit poartă deoarece B8 (singurul rămas) era în mentenanță.

### 10.2 Log live din `make demo-clean` (allocator + reporter)

**Allocator** (extrase reprezentative din ciclul complet de alocare):

```json
{"time":"2026-04-29T17:36:40.271Z","level":"INFO","msg":"allocation cycle starting","airport":"EDDF","search_window_from":"2026-04-29 15:36 UTC","search_window_to":"2026-04-29 17:36 UTC","lookback":"2h0m0s"}
{"time":"2026-04-29T17:36:40.280Z","level":"INFO","msg":"opensky: arrivals fetched","airport":"EDDF","status":200,"raw_records":24,"mapped_flights":21,"dropped":3}
{"time":"2026-04-29T17:36:40.282Z","level":"INFO","msg":"searching for available gate","icao24":"3c6468","callsign":"CFG4086","slot_from":"2026-04-29 17:06 UTC","slot_to":"2026-04-29 18:36 UTC","slot_duration":"1h30m0s"}
{"time":"2026-04-29T17:36:40.305Z","level":"INFO","msg":"gate candidates ranked, attempting assignment","icao24":"3c6468","callsign":"CFG4086","eligible_gates":19,"best_gate":"A1","best_fit_gap":"gate free after slot"}
{"time":"2026-04-29T17:36:40.306Z","level":"INFO","msg":"gate assigned to flight","gate":"A1","icao24":"3c6468","callsign":"CFG4086","occupies_from":"2026-04-29 17:06 UTC","occupies_until":"2026-04-29 18:36 UTC"}
{"time":"2026-04-29T17:36:40.656Z","level":"INFO","msg":"no available gate found for flight","icao24":"3f2a9b","callsign":"SAS1847","slot_from":"2026-04-29 16:59 UTC","slot_to":"2026-04-29 18:29 UTC","maintenance_rejected":true}
{"time":"2026-04-29T17:36:40.656Z","level":"WARN","msg":"could not assign a gate to flight","icao24":"3f2a9b","callsign":"SAS1847","reason":"gate_in_maintenance"}
{"time":"2026-04-29T17:36:40.670Z","level":"INFO","msg":"allocation cycle complete","airport":"EDDF","fetched":21,"allocated":19,"skipped_already_assigned":0,"exceptions":{"gate_in_maintenance":2}}
```

**Reporter** (log line + raport JSON complet în §10.1):

```json
{"time":"2026-04-29T17:36:41.343Z","level":"INFO","msg":"reporter cycle complete","airport":"EDDF","total_gates":20,"active_gates":19,"gates_free":0,"gates_busy":19,"under_maintenance":1,"active_allocations":19,"scheduled_allocations":0}
```

> `maintenance_rejected: true` apare în log-ul `no available gate found` și arată că B8 a fost refuzat din mentenanță — motivul pentru care excepția devine `gate_in_maintenance` și nu `no_free_gate`.

### 10.3 API-ul pachetului `internal/application`

**`AllocateFlightsUseCase`** — orchestrează un tick al allocator-ului:

```go
uc := application.NewAllocateFlightsUseCase(
    flightSrc,               // domain.FlightSource (cu cache decorator)
    gateRepo,                // domain.GateRepository
    allocRepo,               // domain.AllocationRepository
    stats,                   // application.StatsRecorder
    cfg.Allocation.Duration, // fereastra de ocupare (90m)
    cfg.OpenSky.LookbackWindow, // cât de mult în trecut (2h)
    logger,
)
res, err := uc.Execute(ctx, "EDDF")
// res.Fetched / res.Allocated / res.SkippedIdempotent / res.Exceptions
```

**`ReportStatsUseCase`** — snapshot read-only:

```go
uc := application.NewReportStatsUseCase(gateRepo, allocRepo, stats, "EDDF", logger)
report, err := uc.Execute(ctx)
// report → Report{GeneratedAt, Airport,
//                  TotalGates, ActiveGates,
//                  GatesCurrentlyFree, GatesCurrentlyBusy,
//                  GatesUnderMaintenance,
//                  AllocationsToday,
//                  ActiveAllocations, ScheduledAllocations,
//                  CurrentlyOccupied}
```

**Interfețe definite în pachetul `application`** (nu în infrastructure):

| Interfață | Metode | Implementată de |
|---|---|---|
| `StatsRecorder` | `IncAllocationSuccess`, `IncAllocationException` | `redis.StatsRecorder` |
| `StatsReader` | `GetTodayCounters` | `redis.StatsRecorder` |

**Test cases (`allocate_flights_test.go` + `report_stats_test.go`) — in-memory fakes, fără I/O:**

| Test | Scenariu |
|---|---|
| `TestAllocateFlights_SingleFreeGate` | Un zbor, un gate liber → alocare creată; succes incrementat |
| `TestAllocateFlights_NoFreeGate` | Gate-uri inactive (fără mentenanță) → excepție `no_free_gate` |
| `TestAllocateFlights_GateInMaintenance` | A1 inactiv, A2 sub mentenanță → excepție `gate_in_maintenance` (nu `no_free_gate`) |
| `TestAllocateFlights_DuplicateFlightsFromSource` | Sursa returnează același zbor de 2 ori → 1 alocare, 1 skip |
| `TestAllocateFlights_Idempotency` | Execute de 2 ori cu același set → run 2 produce 0 alocări noi |
| `TestAllocateFlights_BestFitSelection` | 3 gate-uri libere cu gap-uri 1h/30min/∞ → ales cel cu gap 30min |
| `TestAllocateFlights_RaceRetrySucceeds` | Primul Create returnează `ErrDuplicateAllocation` → retry pe al 2-lea candidat → succes |
| `TestReport_GatesAndMaintenanceCounts` | B8 cu mentenanță activă → `activeGates=totalGates-1` |
| `TestReport_CurrentlyOccupied` | Alocare curentă vs. viitoare → doar cea curentă în `currentlyOccupied` |
| `TestReport_AllocationsTodayCounters` | Contoare Redis propagate corect în `allocationsToday` |
| `TestReport_EmptySlicesNotNil` | Slice-uri goale → `[]` nu `null` în JSON |

---

### 10.4 API-ul pachetului `internal/infrastructure/scheduler`

```go
// Construiește motorul gocron + înregistrează joburile.
sched, err := scheduler.New(allocateUC, reportUC, lock, cfg, logger)

// Pornește joburile în background (non-blocking).
err = sched.Start(ctx)

// Blochează până la semnal.
<-ctx.Done()

// Oprire gracefully (așteaptă joburile in-flight să termine).
err = sched.Shutdown(context.Background())
```

**Comportament per tick:**

```
gocron tick: AllocatorInterval (1m)
    │
    ├─► context.WithTimeout(ctx, AllocatorInterval)
    │
    ├─► lock.WithLock("scheduler:allocator", LockTTL, fn)
    │       │
    │       ├─ acquired → allocator.Execute(tickCtx, airport)
    │       └─ contended → return nil  (altă replică rulează)
    │
    └─► log ERROR dacă fn a returnat eroare

gocron tick: ReporterInterval (5m)
    │
    ├─► context.WithTimeout(ctx, ReporterInterval)
    ├─► reporter.Execute(tickCtx)
    └─► log INFO "reporter tick" + slog.Any("report", r)
```

**Garanții:**
- `Start()` returnează eroare dacă joburile nu pot fi înregistrate.
- `Shutdown()` folosește `ShutdownWithContext` → joburile in-flight nu sunt tăiate.
- Context-ul per-tick previne ca un tick lent să blocheze indefinit.

---

## 11. Concurență, atomicitate, idempotență

### 11.1 Două replici, un singur lider per tick

```
Replica A ──┐
            ├──► Redis Redlock("scheduler:allocator", TTL=30s, tries=1)
Replica B ──┘                                   │
                                                ▼
                              cine acquire-ază execută;
                              celălalt iese curat (NU eroare)
```

Garanție: **maxim 1** allocator activ per cluster, fără orchestrator extern. Detalii: ADR-3 din DESIGN.md.

### 11.2 Race la insert (defense-in-depth)

Chiar dacă două replici ar scăpa de Redlock (de ex. clock skew), index-ul **unique `{gateId, occupiesFrom}`** garantează că **maxim un** insert reușește. Al doilea primește `ErrDuplicateAllocation`, iar use case-ul reia cu următorul candidat (`O(G)` worst-case). Vezi ADR-1.

### 11.3 Idempotență

| Operație | Mecanism |
|---|---|
| `migrate` re-rulat | `$setOnInsert` upserturi pe gate-uri; index creation idempotent în Mongo |
| `allocator` re-rulat cu același set de zboruri | `FindByFlight(icao24, lastSeen)` skip + index unique pe `(flightIcao24, occupiesFrom)` |
| Reporter | read-only — întotdeauna sigur |

---

## 12. Observabilitate

- **Logger:** `log/slog`, JSON în prod, text în dev (toggle prin `LOG_LEVEL`).
- **Câmpuri standard pe fiecare log de tick:** `airport`, `fetched`, `allocated`, `skipped_idempotent`, `exceptions`, `duration_ms`.
- **Niveluri:**
  - `DEBUG` — un line per zbor procesat.
  - `INFO` — sumar per tick (allocator, reporter).
  - `WARN` — clamping fereastră OpenSky, cache miss + write fail.
  - `ERROR` — eroare allocator/reporter (NU oprește serviciul, NFR-5).

> Metrice Prometheus / OTEL nu sunt incluse (out of scope), dar toate contoarele Redis pot fi exportate trivial cu un sidecar.

---

## 13. Testare

```bash
make test            # echivalent cu: go test ./... -race -count=1
```

Piramida:

| Strat | Tip | Comandă | Tools |
|---|---|---|---|
| config (`config_test.go`) | env-driven, validare agregată | `make test` | `viper` + `testify` |
| domain (`policy_test.go`) | table-driven, 10+ cazuri marginale | `make test` | `testify/assert`, fără I/O |
| application (use cases) | in-memory fakes pentru repos | `make test` | `testify`, fakes locale |
| infrastructure/mongo (`repo_test.go`) | AllocationRepo (Create, FindOverlapping, FindByFlight, FindAllActive) + GateRepo (FindAllActive, FindByID) | `make test-mongo` | real Mongo, `//go:build integration` |
| infrastructure/redis | smoke live (lock contention + INCR counters) | `make test-e2e` | docker compose |
| infrastructure/opensky | `httptest.NewServer` + DTO canned | `make test` | stdlib |
| infrastructure/opensky/cache | `miniredis` + fake `FlightSource` cu counter | `make test` | `alicebob/miniredis/v2` |
| E2E (`test/e2e/`) | 13 scenarii full-stack (Mongo + Redis + use cases) | `make test-e2e` | real Mongo + Redis |

**Fără rețea, fără containere, fără credentials reale** la `make test` (NFR-9).

**Mongo repo tests** (`make test-mongo`) acoperă exact contractele pe care application layer le presupune:
- Duplicat pe `(gateId, occupiesFrom)` → `ErrDuplicateAllocation` (ADR-1)
- Duplicat pe `(flightIcao24, observedAt)` → `ErrDuplicateAllocation` (idempotency index)
- Adjacent half-open nu se suprapune: `[T−90m, T)` + query `[T, T+90m)` → rezultat gol
- Alocări `completed` excluse din `FindOverlapping` (optimizare hot-path)
- Gate inexistent → `ErrGateNotFound`; B8 cu fereastră de mentenanță round-trip corect

Acoperire: **100% statement coverage pe `policy.go`** (REQ-FR-5, AC-12).

---

## 14. Layout-ul repository-ului

```
airportlabs-gate-scheduler/
├── cmd/scheduler/main.go              # composition root: cli.Execute()
├── internal/
│   ├── config/                        # viper-based, validează la Load()
│   ├── domain/                        # gate, flight, allocation, policy, ports, errors
│   │                                  # ZERO imports non-stdlib
│   ├── application/                   # AllocateFlights, ReportStats use cases
│   ├── infrastructure/
│   │   ├── opensky/                   # client (OAuth2), cache (Redis), DTO
│   │   ├── mongo/                     # connection, gate_repo, allocation_repo, migrations
│   │   ├── redis/                     # client, lock (redsync), stats (INCR)
│   │   └── scheduler/                 # gocron wiring
│   └── interfaces/cli/                # cobra: root.go, migrate.go, serve.go, report.go
├── test/domain/policy_test.go         # mandatory unit test
├── docs/
│   ├── REQUIREMENTS.md                # ce face produsul (REQ-FR-x, REQ-NFR-x)
│   ├── DESIGN.md                      # cum funcționează (DES-§x, ADR-x)
│   └── TASKS.md                       # plan executabil (Task 1..12)
├── .env.example
├── Dockerfile                         # multi-stage: golang:1.23-alpine → alpine:3.21
├── docker-compose.yml                 # mongo:7 + redis:7-alpine + scheduler (al-scheduler)
├── Makefile                           # make deploy = full stack; make up = deps only
├── go.mod
└── README.md                          # acest fișier
```

---

## 15. Stadiul implementării

Ordinea task-urilor (din `docs/TASKS.md`) și starea lor:

| # | Task | Stare |
|---|---|---|
| 1 | Project bootstrap (skeleton, compose, Makefile) | ✅ done |
| 2 | Configuration layer (viper + validare) | ✅ done |
| 3 | Domain layer + policy unit tests | ✅ done |
| 4 | MongoDB connection & repositories | ✅ done |
| 5 | Mongo migrations & seed | ✅ done |
| 6 | Redis layer (lock, stats, client) | ✅ done |
| 7 | OpenSky client (OAuth2 + arrivals) | ✅ done |
| 8 | OpenSky cache decorator | ✅ done |
| 9 | Application layer (use cases) | ✅ done |
| 10 | Scheduler wiring (gocron) | ✅ done |
| 11 | CLI commands (cobra) | ✅ done |
| 12 | README & polish | ✅ done |

---

## 16. Documente companion

- [`docs/REQUIREMENTS.md`](docs/REQUIREMENTS.md) — contractul **what**: `REQ-FR-x`, `REQ-NFR-x`, criterii de acceptare `AC-x`.
- [`docs/DESIGN.md`](docs/DESIGN.md) — contractul **how**: tipuri, queries, ADR-uri (1..10).
- [`docs/TASKS.md`](docs/TASKS.md) — work breakdown structure (Task 1..12), executabil pas cu pas.

---

## 17. Considerații pentru producție

- **Scale-out safe prin Redlock.** Oricâte replici rulează, un singur allocator execută per interval datorită Redlock-ului Redis. Replica care pierde lock-ul returnează `nil` — tick-ul e sarit, nu duplicat. Detalii: ADR-3 din `DESIGN.md`.

- **Atomicitate fără tranzacții distribuite.** Indexul unic compus `(gateId, occupiesFrom)` pe colecția `allocations` garantează că, indiferent de câte replici încearcă simultan, un singur `INSERT` reușește. Rivalii primesc `ErrDuplicateAllocation` și reiau cu următorul candidat. Abordarea evită tranzacțiile multi-document (care în Mongo necesită replica set și adaugă latență). Detalii: ADR-1.

- **Complexitate O(G·A) per zbor — OK la scară mică, nevoie de batching la scară mare.** Cu G=20 gates și un număr redus de alocări per gate pe zi, costul este neglijabil. La scară de aeroport mare (G=200+, mii de alocări/zi), query-ul `FindOverlapping` per gate s-ar înlocui cu un aggregation pipeline care procesează toate gate-urile într-un singur round-trip Mongo. Detalii: DESIGN.md §7.3.

---

## 18. Contribuție AI vs human

Proiectul a fost dezvoltat cu asistență AI, conform permisiunii din brief-ul challenge-ului. Separarea este:

### Generat sau optimizat cu AI (Claude / Claude Code)

- Scaffolding project bootstrap: Makefile, docker-compose, `.env.example`, `.gitignore`.
- Boilerplate: setup cobra, wiring viper, inițializare driver Mongo, înregistrare joburi gocron.
- Mapare DTO (OpenSky `flightDataDTO` ↔ `domain.Flight`), cu null handling corectat manual.
- Structura table-driven pentru testele `AssignmentPolicy`.
- First draft README (acest fișier) — restructurat și completat manual.
- Implementare CLI (`internal/interfaces/cli/`) pe baza specificației din TASKS.md.

### Human (Alin)

- **Decizii de arhitectură:** granițele stratului Clean Architecture; regula că `internal/domain` nu importă nimic din afara stdlib (verificat în CI).
- **Modelarea domeniului:** semantica half-open pentru suprapunere de intervale; alegerea de a modela mentenanța ca listă de ferestre pe documentul gate; decizia de a folosi `lastSeen` din OpenSky ca `T`.
- **Algoritmul de alocare:** selecție best-fit, comportamentul retry-on-duplicate și funcția de scor (`min gap to next allocation`).
- **Schema și strategia de atomicitate:** indexul unic compus `(gateId, occupiesFrom)` ca substitut pentru tranzacții distribuite, combinat cu Redlock pentru excludere mutuală la nivel de ciclu.
- **Analiza trade-off-urilor** (Mongo vs Postgres; Redis ca dependință hard; first-fit vs best-fit). Fiecare este documentat ca ADR în `DESIGN.md` §13.
- **Test cases pentru policy** (cazuri marginale identificate manual, inclusiv cazul subtil „alocare `completed` care suprapune fereastra nu blochează gate-ul").
- **Code review** al întregului output AI, inclusiv respingerea unei propuneri timpurii de cache Redis fără TTL bound.

---

## Licență

MIT. Proiect de challenge AirportLabs.
