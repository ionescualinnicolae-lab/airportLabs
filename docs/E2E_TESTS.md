# E2E Test Specification — AirportLabs Gate Scheduler

> **Tip document:** Specificație de testare end-to-end.  
> **Scope:** teste care exercită întregul stack (MongoDB + Redis + mock OpenSky) fără containere Kubernetes sau rețea externă.  
> **Companion:** `DESIGN.md`, `REQUIREMENTS.md`, `TASKS.md`.

---

## Cuprins

1. [Filozofie și scope](#1-filozofie-și-scope)
2. [Arhitectura setup-ului de test](#2-arhitectura-setup-ului-de-test)
3. [Infrastructură prerequisită](#3-infrastructură-prerequisită)
4. [Modificări de cod necesare](#4-modificări-de-cod-necesare)
5. [Componente de test (helpers)](#5-componente-de-test-helpers)
6. [Scenarii detaliate](#6-scenarii-detaliate)
7. [Makefile și rulare](#7-makefile-și-rulare)
8. [Gaps identificate față de requirements](#8-gaps-identificate-față-de-requirements)

---

## 1. Filozofie și scope

### Ce sunt testele E2E în acest proiect

Un test E2E exercită **toată codul de producție**, de la interfața CLI / use case până la MongoDB și Redis reale, cu un singur punct de control extern: **OpenSky este înlocuit cu un server HTTP de test** (`httptest.Server`) configurat per scenariu.

```
[Test goroutine]
      │
      ├─► AllocateFlightsUseCase / ReportStatsUseCase
      │         │
      │         ├─► CachedClient (Redis real)
      │         │         └─► MockOpenSkyServer (httptest, in-process)
      │         ├─► GateRepository (MongoDB real)
      │         └─► AllocationRepository (MongoDB real)
      │
      └─► Assert: stare MongoDB + contoare Redis
```

**Ce NU sunt:** smoke tests end-to-end contra OpenSky real (flaky, necesită credentials, nu se poate controla răspunsul).

### Principii de izolare

| Principiu | Implementare |
|---|---|
| Fiecare test pornește cu stare curată | `t.Cleanup` truncate `allocations`, flush cheile `stats:*` și `opensky:*` din Redis |
| Gate-urile NU sunt șterse între teste | `RunMigrations` rulat o singură dată în `TestMain`; gate-urile sunt stabile |
| Parallelism OFF | `t.Parallel()` interzis — Redis și Mongo sunt shared, cheile de stats sunt globale |
| Build tag | `//go:build integration` — nu se compilează la `make test` |

---

## 2. Arhitectura setup-ului de test

### 2.1 Diagrama setup per test

```
TestMain (rulat o singură dată)
  ├─ conectare Mongo → db "airportlabs_test"
  ├─ conectare Redis (flushdb selectiv)
  └─ RunMigrations → 20 gates seedate, B8 cu mentenanță

Per test:
  ├─ newMockOpenSky(t)        → httptest.Server configurat per scenariu
  ├─ buildTestConfig(mockURL) → cfg cu OPENSKY_BASE_URL = mock, Mongo/Redis = compose
  ├─ buildDIGraph(cfg)        → use cases + repos
  ├─ [preconditions]          → insert allocations, set maintenance etc.
  │
  ├─ SUT: uc.Execute(ctx, "EDDF")
  │
  ├─ Assert Mongo state
  ├─ Assert Redis counters
  └─ t.Cleanup: truncate allocations + flush stats keys
```

### 2.2 MockOpenSky

```go
type MockOpenSky struct {
    server    *httptest.Server
    // Per-request config: cheie = "airport:begin:end" → răspuns
    responses map[string]MockResponse
    // Wildcard: dacă nu există cheie exactă, se folosește asta
    defaultResponse MockResponse
    // Call counter
    mu    sync.Mutex
    calls []MockCall
}

type MockResponse struct {
    StatusCode int
    Body       string // JSON brut
}

type MockCall struct {
    Airport string
    Begin   int64  // Unix
    End     int64
}

func (m *MockOpenSky) CallCount() int { ... }
func (m *MockOpenSky) Calls() []MockCall { ... }
```

Serverul parsează query params `?airport=&begin=&end=` și returnează răspunsul configurat.

### 2.3 Structura fișierelor

```
test/e2e/
├── main_test.go          // TestMain: conectare infra, RunMigrations, cleanup global
├── helpers_test.go       // buildConfig, buildDIGraph, clearAllocations, clearRedisStats, newMockOpenSky
├── fixtures_test.go      // JSON fixtures pentru fiecare scenariu (OpenSky DTOs)
├── allocate_test.go      // Scenariile 1–5, 7, 10 (allocator)
├── opensky_test.go       // Scenariile 6, 8 (comportament client + cache)
└── report_test.go        // Scenariile 9, 11–12 (reporter)
```

---

## 3. Infrastructură prerequisită

### 3.1 Ce trebuie să fie pornit

```bash
make up        # mongo:7 + redis:7-alpine via compose
# SAU
make deploy    # include și al-scheduler (dar testele rulează independent de el)
```

### 3.2 Variabile de mediu pentru teste

Testele NU citesc `.env` (pot fi lipsă credentials OpenSky). Citesc variabile cu prefix `TEST_` sau folosesc defaults hardcodate pentru localhost:

```
MONGO_URI=mongodb://mongo:27017     # (în container Docker, resolve DNS compose)
MONGO_DATABASE=airportlabs_test    # bază separată față de prod! 
REDIS_ADDR=redis:6379
REDIS_DB=1                          # DB index separat față de prod (DB 0)
```

> **Important:** testele folosesc `MONGO_DATABASE=airportlabs_test` și `REDIS_DB=1` pentru a nu polua datele din development. Dacă `make deploy` rulează cu DB 0, testele scriu în DB 1.

### 3.3 Makefile target nou

```makefile
test-e2e:
    $(APP_RUN) go test ./test/e2e/... -tags integration -race -count=1 -v -timeout 120s
```

Folosește `APP_RUN` (container în rețeaua `airportlabs`) — poate rezolva `mongo` și `redis` ca hostname-uri.

---

## 4. Modificări de cod necesare

### 4.1 GAP: `opensky_error` nu este contorizat

**Problema:** când `GetArrivals` returnează eroare (ex: OpenSky 500), `Execute` propagă eroarea în sus fără să incrementeze niciun contor în Redis. Requirements spune că `opensky_error` trebuie contorizat per zi.

**Codul actual** (`allocate_flights.go`):
```go
arrivals, err := u.flights.GetArrivals(ctx, airport, windowFrom, now)
if err != nil {
    return Result{}, fmt.Errorf("fetching arrivals for %s: %w", airport, err)
    // ← opensky_error NU este înregistrat
}
```

**Fix necesar:**
```go
arrivals, err := u.flights.GetArrivals(ctx, airport, windowFrom, now)
if err != nil {
    u.stats.IncAllocationException(ctx, "opensky_error")
    res.Exceptions["opensky_error"]++
    u.logger.Error("opensky fetch failed", "airport", airport, "error", err)
    return res, nil  // ← returnăm result parțial, nu propagăm eroarea
}
```

Aceasta schimbă semantica: un tick cu eroare OpenSky NU mai face ca job-ul gocron să logheze ERROR — ci se comportă ca un tick normal cu 0 fetched. Se aliniază cu NFR-5 (serviciul NU se oprește la o eroare de fetch).

### 4.2 GAP: `gate_in_maintenance` nu este contorizat ca excepție separată

**Problema:** `gate_in_maintenance` este documentat ca tip de excepție Redis, dar nu este niciodată înregistrat. Când toate gate-urile eligibile sunt filtrate (unele din cauza mentenanței, altele ocupate), rezultatul final este `no_free_gate`.

**Decizie:** mentenanța este un motiv de filtrare a candidatelor, nu o excepție per zbor. Dacă zborul nu primește gate din cauza mentenanței + altele ocupate, excepția corectă este `no_free_gate`. **Nu necesită modificare** — documentul de requirements va fi clarificat. Scenariul 5 (Mentenanță) testează comportamentul existent.

### 4.3 Testabilitatea ferestrei de timp

**Problema:** `AllocateFlightsUseCase.Execute` calculează `now := time.Now().UTC()` intern. Testele E2E nu pot controla ce fereastră de timp se interogă — mock-ul trebuie să accepte orice `begin`/`end`.

**Soluție pentru mock:** `MockOpenSky` returnează același răspuns indiferent de fereastra de timp (`defaultResponse`). Nu verificăm parametrii `begin`/`end` în assertions — verificăm **starea finală** (alocări în Mongo, contoare Redis).

**Soluție alternativă** (opțională, mai curată): injectează `nowFn func() time.Time` în use case:
```go
type AllocateFlightsUseCase struct {
    ...
    nowFn func() time.Time  // default: time.Now
}
```
Aceasta permite teste deterministe cu timp fixat, dar necesită refactorizare.

### 4.4 Separarea bazei de date de test

Adaugă parametrul `database` la `Connect` sau permite override prin `MONGO_DATABASE` (deja există în config). Testele setează `MONGO_DATABASE=airportlabs_test`.

---

## 5. Componente de test (helpers)

### 5.1 `TestMain` — `main_test.go`

```go
//go:build integration

func TestMain(m *testing.M) {
    // 1. Încarcă config pentru test (mongo DB separat, redis DB separat)
    cfg := buildTestConfig("")  // fără mock URL la init

    // 2. Conectare infra
    mongoClient, db, _ = mongoinfra.Connect(context.Background(), cfg.Mongo)
    rdb, _ = redisinfra.New(cfg.Redis)

    // 3. Seed gates (idempotent — se poate rula de n ori)
    mongoinfra.RunMigrations(context.Background(), db, cfg)

    // 4. Rulează testele
    code := m.Run()

    // 5. Cleanup global (opțional — lasă datele pentru debugging)
    mongoClient.Disconnect(context.Background())
    rdb.Close()
    os.Exit(code)
}
```

### 5.2 `helpers_test.go`

```go
// buildTestConfig construiește un *config.Config cu OPENSKY_BASE_URL = mockURL
// și Mongo/Redis pointing la stack-ul compose.
func buildTestConfig(t *testing.T, mockURL string) *config.Config

// buildDIGraph construiește DI graph complet (repos, use cases) din cfg.
// Returnează structurile necesare pentru assertions și SUT.
func buildDIGraph(t *testing.T, cfg *config.Config) testGraph

type testGraph struct {
    AllocateUC *application.AllocateFlightsUseCase
    ReportUC   *application.ReportStatsUseCase
    GateRepo   domain.GateRepository
    AllocRepo  domain.AllocationRepository
    Stats      *redisinfra.StatsRecorder
    DB         *mongo.Database
    RDB        *redis.Client
}

// clearAllocations truncate colecția allocations (gate-urile rămân).
func clearAllocations(t *testing.T, db *mongo.Database)

// clearRedisStats șterge cheile stats:* și opensky:* pentru azi.
func clearRedisStats(t *testing.T, rdb *redis.Client)

// insertAllocation inserează direct o alocare în Mongo, ocolind use case-ul.
// Folosit pentru preconditions (ex: ocupă un gate înainte de test).
func insertAllocation(t *testing.T, db *mongo.Database, a domain.Allocation)

// countAllocations returnează numărul de documente din colecția allocations.
func countAllocations(t *testing.T, db *mongo.Database) int64

// findAllocationsByGate returnează alocările pentru un gate specific.
func findAllocationsByGate(t *testing.T, db *mongo.Database, gateID string) []domain.Allocation
```

### 5.3 `fixtures_test.go` — JSON pentru mock OpenSky

```go
// 3 zboruri valide pentru happy path
const fixtureThreeArrivals = `[
  {
    "icao24": "3c6468", "firstSeen": 1745824232,
    "estDepartureAirport": "EDDB", "lastSeen": 1745827117,
    "estArrivalAirport": "EDDF", "callsign": "CFG4086 ",
    "estDepartureAirportHorizDistance": 2584, "estDepartureAirportVertDistance": 47,
    "estArrivalAirportHorizDistance": 3480, "estArrivalAirportVertDistance": 57,
    "departureAirportCandidatesCount": 0, "arrivalAirportCandidatesCount": 5
  },
  {
    "icao24": "3c664e", "firstSeen": 1745820636,
    "estDepartureAirport": "LEBL", "lastSeen": 1745827018,
    "estArrivalAirport": "EDDF", "callsign": "DLH97F  ",
    "estDepartureAirportHorizDistance": 1568, "estDepartureAirportVertDistance": 19,
    "estArrivalAirportHorizDistance": 3047, "estArrivalAirportVertDistance": 88,
    "departureAirportCandidatesCount": 0, "arrivalAirportCandidatesCount": 5
  },
  {
    "icao24": "3c6426", "firstSeen": 1745823620,
    "estDepartureAirport": "EDDH", "lastSeen": 1745826940,
    "estArrivalAirport": "EDDF", "callsign": "CFG4180 ",
    "estDepartureAirportHorizDistance": 1552, "estDepartureAirportVertDistance": 46,
    "estArrivalAirportHorizDistance": 5556, "estArrivalAirportVertDistance": 95,
    "departureAirportCandidatesCount": 0, "arrivalAirportCandidatesCount": 5
  }
]`

// 1 zbor cu callsign null — trebuie eliminat de mapper
const fixtureNullCallsign = `[
  {
    "icao24": "aabbcc", "firstSeen": 1745820000,
    "estDepartureAirport": "EGLL", "lastSeen": 1745826000,
    "estArrivalAirport": "EDDF", "callsign": null,
    "estDepartureAirportHorizDistance": 100, "estDepartureAirportVertDistance": 10,
    "estArrivalAirportHorizDistance": 200, "estArrivalAirportVertDistance": 20,
    "departureAirportCandidatesCount": 1, "arrivalAirportCandidatesCount": 1
  }
]`

// 1 zbor valid — folosit pentru scenarii simple
const fixtureOneFlight = `[
  {
    "icao24": "abc123", "firstSeen": 1745820000,
    "estDepartureAirport": "EGLL", "lastSeen": 1745826000,
    "estArrivalAirport": "EDDF", "callsign": "BAW123  ",
    "estDepartureAirportHorizDistance": 500, "estDepartureAirportVertDistance": 30,
    "estArrivalAirportHorizDistance": 400, "estArrivalAirportVertDistance": 25,
    "departureAirportCandidatesCount": 1, "arrivalAirportCandidatesCount": 1
  }
]`
```

> **Notă despre `lastSeen`:** valorile Unix din fixtures sunt din trecut (2026-04-28). Use case-ul folosește `f.ObservedAt()` = `time.Unix(lastSeen, 0).UTC()` ca `occupiesFrom`. Dacă fereastra de alocare `[occupiesFrom, occupiesFrom + 90min)` este în trecut, allocatorul funcționează corect — policy nu verifică că fereastra este în viitor (se pot aloca gates retroactiv). Testele sunt corecte.

---

## 6. Scenarii detaliate

### Convenții

- **Precondition:** starea DB / Redis înainte de SUT.
- **SUT:** System Under Test — ce funcție / use case se apelează.
- **Assert:** ce se verifică după SUT.
- **t.Cleanup:** ce se curăță după test.

---

### Scenariu 1 — Happy path: 3 zboruri → 3 alocări

**Obiectiv:** verifică că allocatorul procesează corect 3 zboruri distincte de la OpenSky, creează câte o alocare per zbor și incrementează success counter.

**Precondition:**
- `clearAllocations` — colecția `allocations` goală
- `clearRedisStats` — counters la 0
- Mock OpenSky: `defaultResponse = {200, fixtureThreeArrivals}`

**SUT:**
```go
res, err := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
err == nil
res.Fetched == 3
res.Allocated == 3
res.SkippedIdempotent == 0
res.Exceptions == {}

countAllocations(db) == 3

Redis GET stats:allocations:success:TODAY == "3"

// Fiecare zbor e pe un gate diferit
alocări := findAllAllocations(db)
gateIDs := {a.GateID for a in alocări}
len(gateIDs) == 3  // nu s-au suprapus pe același gate
```

**Note de implementare:**
- Cele 3 zboruri au `lastSeen` diferit → `occupiesFrom` diferit → nu intră în conflict de idempotentă.
- Callsign-urile din fixture au trailing spaces (`"CFG4086 "`) → în Mongo trebuie salvat `"CFG4086"` (trimmed).

---

### Scenariu 2 — Idempotență: același set de zboruri, două run-uri

**Obiectiv:** al doilea `Execute` cu exact aceleași zboruri nu creează alocări duplicate.

**Precondition:** idem Scenariu 1.

**SUT:**
```go
res1, _ := allocateUC.Execute(ctx, "EDDF")
res2, _ := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
res1.Allocated == 3
res2.Allocated == 0
res2.SkippedIdempotent == 3   // FindByFlight a găsit alocările din run 1
res2.Exceptions == {}

countAllocations(db) == 3     // NU 6

Redis GET stats:allocations:success:TODAY == "3"  // NU 6
```

**De ce funcționează:** `FindByFlight(icao24, observedAt)` găsește alocarea din run 1. Dacă index-ul unic (flightIcao24, occupiesFrom) ar fi singurul mecanism, al doilea Create ar arunca `ErrDuplicateAllocation` — dar avem și `FindByFlight` ca primă linie de apărare (mai eficient).

---

### Scenariu 3 — No free gate: toate gate-urile ocupate

**Obiectiv:** când nu există niciun gate liber pentru fereastra zborului, excepția `no_free_gate` este contorizată în Redis.

**Precondition:**
- Inserează 19 alocări (A1..A10, B1..B9) care acoperă fereastra oricărui zbor din `fixtureOneFlight`
  - `occupiesFrom = time.Unix(1745826000, 0).UTC()` (= lastSeen din fixture)
  - `occupiesUntil = occupiesFrom + 90min`
  - Status = `scheduled`
- B10 este liber, DAR îl marcăm `inactive` (UpdateOne în Mongo setăm `status=inactive`)
- Mock: `defaultResponse = {200, fixtureOneFlight}`

**SUT:**
```go
res, err := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
err == nil
res.Fetched == 1
res.Allocated == 0
res.Exceptions == {"no_free_gate": 1}

countAllocations(db) == 19  // NU 20 (niciuna nouă)

Redis GET stats:allocations:exception:no_free_gate:TODAY == "1"
```

**Variantă alternativă (mai simplă):** în loc de `inactive`, ocupăm toate 20 gate-urile cu alocări → același rezultat, fără a modifica statusul unui gate.

---

### Scenariu 4 — Best-fit: gate-ul cu gap-ul cel mai mic

**Obiectiv:** dintre două gate-uri libere, allocatorul alege cel cu gap-ul cel mai mic față de următoarea alocare existentă.

**Setup:**
```
T = time.Unix(1745826000, 0).UTC()   // lastSeen din fixture = occupiesFrom
D = 90min                             // durata alocării
T+D = T + 90min

Gate A1: are o alocare existentă care începe la T+D+60min  → gap = 60min → score = 60min
Gate A2: are o alocare existentă care începe la T+D+20min  → gap = 20min → score = 20min  ← câștigă
Gate A3..A10, B1..B10: toate ocupate complet în [T, T+D)
```

**Precondition:**
- Inserează alocări pentru A1: `[T+D+60min, T+D+60min+90min)` (viitor, după fereastra noului zbor)
- Inserează alocări pentru A2: `[T+D+20min, T+D+20min+90min)` (viitor, după fereastra noului zbor)
- Inserează alocări pentru A3..B10: `[T, T+D)` (acoperă exact fereastra noului zbor → nu sunt eligibile)
- Mock: `defaultResponse = {200, fixtureOneFlight}`

**SUT:**
```go
res, err := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
res.Allocated == 1

alocări := findAllocationsByFlight(db, "abc123")
len(alocări) == 1
alocări[0].GateID == "A2"   // best-fit: gap 20min < 60min
```

**De ce este non-trivial:** A1 are un gap mai mare (mai mult spațiu liber), deci pare mai bun la prima vedere. Best-fit alege A2 (gap mai mic) tocmai pentru a minimiza fragmentarea — lasă A1 cu gap-ul mare disponibil pentru un zbor viitor mai lung.

---

### Scenariu 5 — Mentenanță: zborul nu e alocat pe gate-ul în mentenanță

**Obiectiv:** un gate în mentenanță care acoperă fereastra zborului este exclus din candidați.

**Precondition:**
- B8 are deja mentenanță din `RunMigrations` (demo seed). Dacă s-a expirat, inserăm manual una fresh:
  ```go
  // Upsert B8 maintenance: [T-1h, T+D+1h) — acoperă complet fereastra
  ```
- Toate gate-urile EXCEPT B8 și A1 sunt ocupate în fereastra zborului
- A1 este liber → trebuie să primească zborul (nu B8)
- Mock: `defaultResponse = {200, fixtureOneFlight}`

**SUT:**
```go
res, _ := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
res.Allocated == 1

alocări := findAllocationsByFlight(db, "abc123")
alocări[0].GateID != "B8"   // B8 a fost exclus
alocări[0].GateID == "A1"   // singurul liber și activ
```

**Variantă extremă (toate gate-urile ocupate sau B8 + rest inactive):**
```
res.Allocated == 0
res.Exceptions == {"no_free_gate": 1}
```
→ Demonstrează că mentenanța nu generează excepție separată, ci contribuie la `no_free_gate`.

---

### Scenariu 6 — OpenSky 404: niciun zbor în fereastră

**Obiectiv:** un 404 de la OpenSky (fereastră fără sosiri — situație normală) nu generează excepții și nu aruncă eroare.

**Precondition:**
- Mock: `defaultResponse = {404, ""}` sau `{404, "Not Found"}`

**SUT:**
```go
res, err := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
err == nil
res.Fetched == 0
res.Allocated == 0
res.Exceptions == {}

countAllocations(db) == 0

Redis: nicio cheie stats:allocations:* creată
```

---

### Scenariu 7 — OpenSky 500: eroare de server → opensky_error contorizat

**Obiectiv:** un 5xx de la OpenSky înregistrează excepția `opensky_error` în Redis și NU oprește serviciul (NFR-5).

> ⚠️ **Necesită fix de cod** — vezi §4.1. Testul trebuie scris împreună cu fix-ul.

**Precondition:**
- Mock: `defaultResponse = {500, "Internal Server Error"}`

**SUT:**
```go
res, err := allocateUC.Execute(ctx, "EDDF")
```

**Assert (după fix):**
```
err == nil                              // eroarea NU e propagată mai sus
res.Fetched == 0
res.Exceptions == {"opensky_error": 1}

Redis GET stats:allocations:exception:opensky_error:TODAY == "1"
```

**Assert (comportamentul curent, fără fix):**
```
err != nil   // eroarea e propagată — testul documentează bug-ul
```

---

### Scenariu 8 — Cache hit: al doilea apel nu lovește OpenSky

**Obiectiv:** `CachedClient` servește al doilea apel din Redis, mock-ul nu este apelat a doua oară.

**Precondition:**
- Mock configurat cu counter de apeluri
- `clearRedisStats` include și flush `opensky:arrivals:*` keys
- Mock: `defaultResponse = {200, fixtureOneFlight}`

**SUT:**
```go
// Apel 1: cache miss → mock lovit
res1, _ := allocateUC.Execute(ctx, "EDDF")

// Apel 2: aceeași fereastră de timp (în interiorul TTL de 60s)
res2, _ := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
mock.CallCount() == 1   // ← mock lovit O SINGURĂ DATĂ, nu de două ori

res1.Fetched == 1
res2.SkippedIdempotent == 1  // zborul e deja alocat (idempotency check)
```

**Subtilitate:** fereastra de timp se schimbă la fiecare apel (`now` evoluează). Cheia cache include `begin` și `end` ca Unix timestamps. Dacă cele două `Execute` se întâmplă la secunde diferite, cheile cache sunt diferite → cache miss pe apelul 2.

**Soluție:** fie injectăm `nowFn` (refactorizare §4.3), fie facem cele două apeluri în < 1 secundă și acceptăm că begin/end pot diferi cu 1s → chei diferite → două cache miss-uri → test fragil.

**Recomandare:** testul de cache se mută la nivel de unitate (`cache_test.go` existent cu `miniredis`) unde controlăm timpii. La nivel E2E testăm doar că alocarea reușește, nu că cache-ul e lovit.

---

### Scenariu 9 — Report după alocări: currentlyOccupied și counters corecte

**Obiectiv:** după ce allocatorul procesează 2 zboruri, raportul reflectă starea corectă.

**Precondition:**
- `clearAllocations`, `clearRedisStats`
- Mock: `defaultResponse = {200, fixtureTwoArrivals}` (variantă cu 2 zboruri, `lastSeen` = recent, astfel `OccupiesFrom <= now < OccupiesUntil`)

**SUT:**
```go
// Pas 1: allocator
res, _ := allocateUC.Execute(ctx, "EDDF")

// Pas 2: reporter
report, _ := reportUC.Execute(ctx)
```

**Assert:**
```
res.Allocated == 2

report.Airport == "EDDF"
report.TotalGates == 19  // (sau câte sunt active după migrate)
len(report.CurrentlyOccupied) == 2

// Mapare corectă callsign
report.CurrentlyOccupied[*].Flight ∈ {"DLH97F", "CFG4086"}  // trimmed

// Counters Redis propagate corect
report.AllocationsToday.Success == 2
report.AllocationsToday.Exceptions == {}

// B8 în mentenanță (seeded de migrate)
len(report.GatesUnderMaintenance) >= 1
report.GatesUnderMaintenance[0].GateID == "B8"
```

**Problemă cu `lastSeen` din fixtures:** valorile Unix sunt din trecut (2026-04-28). `OccupiesFrom = time.Unix(lastSeen, 0)` → în trecut. `OccupiesUntil = OccupiesFrom + 90min` → tot în trecut. Raportul verifică `OccupiesFrom <= now < OccupiesUntil` → **nu vor apărea în `currentlyOccupied`**.

**Fix pentru fixture:** folosim `lastSeen = time.Now().Unix() - 30*60` (acum minus 30 min) → fereastra `[now-30min, now+60min)` → zborul ESTE curent.

**Fixture dinamic (generat în test):**
```go
func fixtureDynamicFlight(icao24, callsign string) string {
    lastSeen := time.Now().UTC().Add(-30 * time.Minute).Unix()
    return fmt.Sprintf(`[{"icao24":"%s","lastSeen":%d,"callsign":"%s",
        "estArrivalAirport":"EDDF","estDepartureAirport":"EGLL",
        "firstSeen":%d,
        "estDepartureAirportHorizDistance":100,"estDepartureAirportVertDistance":10,
        "estArrivalAirportHorizDistance":200,"estArrivalAirportVertDistance":20,
        "departureAirportCandidatesCount":1,"arrivalAirportCandidatesCount":1}]`,
        icao24, lastSeen, callsign, lastSeen-3600)
}
```

---

### Scenariu 10 — Race / duplicate key: retry pe candidatul următor

**Obiectiv:** dacă primul candidat (`Create`) returnează `ErrDuplicateAllocation` (insert concurrent), allocatorul încearcă al doilea candidat și reușește.

**Precondition:**
- Toate gate-urile libere except A1 și A2
- A1 are scorul best-fit mai bun (gap mai mic) → va fi primul candidat
- Inserăm **manual** o alocare pe A1 cu același `(gateID="A1", occupiesFrom=T)` — simulăm că o altă replică a câștigat race-ul
- Mock: `defaultResponse = {200, fixtureOneFlight}` cu `lastSeen` = T

**SUT:**
```go
res, _ := allocateUC.Execute(ctx, "EDDF")
```

**Assert:**
```
res.Allocated == 1

alocări := findAllocationsByFlight(db, "abc123")
alocări[0].GateID == "A2"   // A1 a fost respins (duplicate), A2 a reușit

// Success counter = 1 (retry a reușit, nu e excepție)
Redis GET stats:allocations:success:TODAY == "1"
```

**Subtilitate:** pentru ca race-ul să fie replicat deterministic, inserăm manual alocarea pe A1 ÎNAINTE de Execute. Când allocatorul încearcă `Create` pe A1, MongoDB returnează duplicate key error → retry pe A2.

---

### Scenariu 11 — Migrate idempotent: re-run nu duplică date

**Obiectiv:** `RunMigrations` rulat de două ori produce același rezultat final.

**SUT:**
```go
res1, _ := mongoinfra.RunMigrations(ctx, db, cfg)
res2, _ := mongoinfra.RunMigrations(ctx, db, cfg)
```

**Assert:**
```
res1.GatesUpserted == 20
res1.IndexesCreated == 4
res1.MaintenanceSeed == true   // sau false dacă B8 deja avea maintenance

res2.GatesUpserted == 20       // idempotent — NU duplicate
res2.IndexesCreated == 4
res2.MaintenanceSeed == false  // B8 deja are fereastra din run1

// Stare finală în Mongo:
db.gates.countDocuments({}) == 20
db.gates.findOne({_id:"B8"}).maintenance.length == 1  // NU 2
```

---

### Scenariu 12 — Demo flow complet (demo showcase)

**Obiectiv:** reproducerea demonstrabilă a întregului flux, end-to-end, cu output human-readable.

**Flow:**
1. `RunMigrations` → 20 gates seedate, B8 cu mentenanță
2. Mock returnează 5 zboruri (fixture dinamic, `lastSeen` = acum - 30min)
3. `allocateUC.Execute` → 5 alocări
4. `reportUC.Execute` → raport complet

**Assert:**
```
// Gate-uri
report.TotalGates ∈ [19, 20]
len(report.GatesUnderMaintenance) == 1
report.GatesUnderMaintenance[0].GateID == "B8"

// Alocări curente
len(report.CurrentlyOccupied) == 5
report.AllocationsToday.Success == 5

// Nici o excepție
report.AllocationsToday.Exceptions == {}

// Alocările sunt pe gate-uri DIFERITE (best-fit a funcționat)
gateIDs := {o.GateID for o in report.CurrentlyOccupied}
len(gateIDs) == 5
```

**Valoare:** acest test poate fi rulat ca demo pentru un reviewer — produce output JSON complet verificabil.

---

## 7. Makefile și rulare

```makefile
# Rulează E2E (necesită make up sau make deploy pornit)
test-e2e:
    $(APP_RUN) go test ./test/e2e/... \
        -tags integration \
        -race -count=1 -v \
        -timeout 120s

# Varianta cu output JSON (pentru CI)
test-e2e-json:
    $(APP_RUN) go test ./test/e2e/... \
        -tags integration \
        -count=1 -json \
        -timeout 120s
```

**Ordinea recomandată înainte de `test-e2e`:**
```bash
make up          # pornește mongo + redis
# NU este nevoie de make migrate — TestMain face RunMigrations
make test-e2e
```

---

## 8. Gaps identificate față de requirements

| # | Gap | Severitate | Fix |
|---|---|---|---|
| G1 | `opensky_error` nu e contorizat în Redis când `GetArrivals` eșuează | **High** — documentat în requirements | Prinde eroarea în `Execute`, `IncAllocationException("opensky_error")`, returnează `(res, nil)` |
| G2 | `gate_in_maintenance` nu e contorizat ca excepție separată | Low — interpretare ambiguă în req | Clarificare doc: mentenanța filtrează candidații, excepția finală rămâne `no_free_gate` |
| G3 | `nowFn` nu e injectabil → testele de cache E2E sunt fragile | Medium — afectează determinismul | Adaugă `nowFn func() time.Time` în `AllocateFlightsUseCase`; default `time.Now` |
| G4 | Fixture `lastSeen` statice sunt în trecut → `currentlyOccupied` gol în report | Medium — reportul pare greșit | Generează fixture dinamic cu `lastSeen = now - 30min` |

---

## Rezumat scenarii

| # | Scenariu | Fișier | Necesită fix cod | Complexitate setup |
|---|---|---|---|---|
| 1 | Happy path: 3 zboruri → 3 alocări | `allocate_test.go` | Nu | Mică |
| 2 | Idempotență: run 2 → 0 alocări noi | `allocate_test.go` | Nu | Mică |
| 3 | No free gate: toate ocupate | `allocate_test.go` | Nu | Medie |
| 4 | Best-fit: gate cu gap minim ales | `allocate_test.go` | Nu | Mare |
| 5 | Mentenanță: B8 exclus din candidați | `allocate_test.go` | Nu | Medie |
| 6 | OpenSky 404: 0 fetched, 0 exceptions | `opensky_test.go` | Nu | Mică |
| 7 | OpenSky 500: opensky_error în Redis | `opensky_test.go` | **Da (G1)** | Mică |
| 8 | Cache hit: mock apelat o singură dată | `opensky_test.go` | Opțional (G3) | Medie |
| 9 | Report după alocări: currentlyOccupied corect | `report_test.go` | Da (G4 fixture) | Medie |
| 10 | Race / duplicate key → retry candidat următor | `allocate_test.go` | Nu | Mare |
| 11 | Migrate idempotent: re-run nu duplică | `report_test.go` | Nu | Mică |
| 12 | Demo flow complet | `report_test.go` | Da (G4 fixture) | Mare |
