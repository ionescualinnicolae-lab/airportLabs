# Gate Scheduler — Analiză arhitecturală

## `make serve` vs `make allocate`

Ambele construiesc binarul Go (`./bin/scheduler`) în Docker, dar îl rulează cu comenzi diferite:

| | `make serve` | `make allocate` |
|---|---|---|
| **Mod** | Proces persistent (daemon) | One-shot (rulează o dată, iese) |
| **Cron** | DA — pornește 2 job-uri periodice | NU — un singur ciclu |
| **Lock Redis** | DA — Redlock la fiecare tick | NU — rulează direct |
| **Output** | Logs structurate + semnale OS | JSON pe stdout |
| **Când se oprește** | La SIGINT / SIGTERM | Imediat după ciclu |
| **Folosit în** | Producție / `docker compose up` | CI, debugging, demo |

**De ce "serve"?** Convenția standard din lumea serverelor/daemon-urilor — `serve` înseamnă că procesul rulează indefinit și "servește" job-uri periodic, spre deosebire de o comandă one-shot. Același pattern ca `rails server`, `flask run`, `http.ListenAndServe()`.

---

## Arhitectura componentelor

```
┌─────────────────────────────────────────────────────────────────┐
│                        make serve                               │
│                                                                 │
│  ┌─────────────────────────────────────────────────────────┐   │
│  │                   gocron Scheduler                      │   │
│  │                                                         │   │
│  │  ┌───────────────────────┐  ┌────────────────────────┐ │   │
│  │  │  Allocator Job        │  │  Reporter Job          │ │   │
│  │  │  interval: 1 min      │  │  interval: 5 min       │ │   │
│  │  │  + Redlock (Redis)    │  │  (read-only, no lock)  │ │   │
│  │  └──────────┬────────────┘  └───────────┬────────────┘ │   │
│  └─────────────┼───────────────────────────┼──────────────┘   │
└────────────────┼───────────────────────────┼────────────────────┘
                 │                           │
                 ▼                           ▼
    AllocateFlightsUseCase          ReportStatsUseCase
                 │                           │
    ┌────────────┼────────────┐   ┌──────────┼──────────┐
    │            │            │   │          │          │
    ▼            ▼            ▼   ▼          ▼          ▼
 OpenSky      MongoDB      Redis  MongoDB  MongoDB   Redis
 (flights)  (gates+alloc) (stats) (gates) (allocs) (counters)
```

---

## Fluxul Cron — cum funcționează

```
Timp real
─────────────────────────────────────────────────────────────────►

  T=0        T=1m       T=2m       T=3m       T=4m       T=5m
  │          │          │          │          │          │
  ▼          ▼          ▼          ▼          ▼          ▼
 [A]        [A]        [A]        [A]        [A]       [A][R]
  ↓          ↓          ↓          ↓          ↓          ↓  ↓
allocate  allocate   allocate  allocate   allocate  allocate report

[A] = Allocator tick (fiecare 1 minut)
[R] = Reporter tick (fiecare 5 minute)
```

### Mecanism Redlock (protecție multi-replică)

```
Replica A                  Redis                  Replica B
    │                        │                        │
    │── LOCK "scheduler" ───►│                        │
    │◄── OK (lock acquired) ─│                        │
    │                        │◄── LOCK "scheduler" ───│
    │                        │── ErrFailed ──────────►│
    │    [rulează ciclul]     │    [skip tick]         │
    │── UNLOCK ─────────────►│                        │
```

Dacă lock-ul e deja luat de altă replică → `ErrFailed` → tick-ul se ignoră pur și simplu (nu e eroare).

---

## Fluxul straight-forward (cazul fericit)

```
                    TICK (la fiecare 1 minut)
                           │
                           ▼
                  ┌─────────────────┐
                  │ Acquire Redlock │
                  │  (Redis, 30s)   │
                  └────────┬────────┘
                           │ lock OK
                           ▼
                  ┌─────────────────────────────────────┐
                  │ GetArrivals(airport, now-2h, now)   │
                  │                                     │
                  │  OpenSky API ──► Redis Cache (60s)  │
                  └────────┬────────────────────────────┘
                           │ N zboruri găsite
                           │
              ┌────────────▼────────────┐
              │   pentru fiecare zbor   │
              └────────────┬────────────┘
                           │
                           ▼
                  ┌─────────────────┐
                  │ FindByFlight()  │◄── zborul a mai fost
                  │ idempotency     │    alocat? → SKIP
                  └────────┬────────┘
                           │ nu există
                           ▼
                  ┌──────────────────────┐
                  │ FindAllActive(gates) │
                  │   (MongoDB)          │
                  └────────┬─────────────┘
                           │ lista porților active
                           ▼
              ┌────────────────────────────┐
              │  pentru fiecare poartă     │
              │                            │
              │  FindOverlapping(gate,     │
              │    occupiesFrom,           │
              │    occupiesFrom+1h30m)     │
              │                            │
              │  CanAssign(gate, overlaps) │
              │    ✓ gate.Status == active │
              │    ✓ nu e în mentenanță   │
              │    ✓ nu are overlap        │
              │         │                  │
              │      eligible!             │
              │         │                  │
              │  calcul best-fit score:    │
              │  gap până la next alloc    │
              └────────────┬───────────────┘
                           │ candidați sortați by score
                           ▼
                  ┌──────────────────────┐
                  │  allocs.Create(ctx,  │
                  │    Allocation{...})  │
                  │    (MongoDB upsert)  │
                  └────────┬─────────────┘
                           │ succes
                           ▼
                  ┌──────────────────────┐
                  │ IncAllocationSuccess │
                  │     (Redis)          │
                  └──────────────────────┘
```

### Best-fit scoring

Scorul = gap-ul de timp dintre `occupiesUntil` și primul zbor programat după pe acea poartă. Poarta cu cel mai mic gap câștigă — zborurile sunt "împachetate" eficient, lăsând porți libere cu slot-uri mari pentru zboruri viitoare.

```
Gate A:  ████░░░░░░░░[NOU]░░░░░░░░░░░░░░  ← gap mare = scor prost
Gate B:  ████░░░[NOU]████░░░░░░░░░░░░░░  ← gap mic = scor bun ✓
Gate C:  ████████████████░░░░░░░░░░░░░░  ← ocupat = eliminat
```

---

## Excepțiile și fluxurile de eroare

### 1. OpenSky API down

```
GetArrivals() → eroare
       │
       ▼
IncAllocationException("opensky_error")
       │
       ▼
Return Result cu Exceptions["opensky_error"]++
(nu aruncă eroare fatală — ciclul următor va reîncerca)
```

### 2. Toate porțile sunt ocupate (`no_free_gate`)

```
pentru fiecare poartă activă:
   CanAssign() → ErrGateOccupied
   → elimină candidatul

candidates = []  (listă goală)
       │
       maintenanceRejected == false?
       │ DA
       ▼
IncAllocationException("no_free_gate")
→ zborului nu i se poate aloca poartă
→ va fi reîncercat la tick-ul următor
```

### 3. Porți în mentenanță (`gate_in_maintenance`)

```
pentru fiecare poartă activă:
   CanAssign() → ErrGateInMaintenance
   → elimină candidatul, setează maintenanceRejected = true

candidates = []
       │
       maintenanceRejected == true?
       │ DA
       ▼
IncAllocationException("gate_in_maintenance")
```

> Dacă unele porți sunt în mentenanță și altele sunt ocupate, câștigă motivul `gate_in_maintenance` (are prioritate).

### 4. Race condition — altă replică a luat poarta (`all_candidates_raced`)

```
Replica A                              Replica B
    │                                      │
    │  candidați: [Gate1, Gate2]           │  candidați: [Gate1, Gate2]
    │                                      │
    │  Create(Gate1) ─── OK               │
    │                                      │  Create(Gate1) → ErrDuplicateAllocation
    │                                      │  Create(Gate2) → ErrDuplicateAllocation
    │                                      │
    │                              IncAllocationException("all_candidates_raced")
```

### Rezumat excepții

| Excepție | Cauza |
|---|---|
| `opensky_error` | API extern down / autentificare eșuată |
| `no_free_gate` | Toate porțile active sunt ocupate |
| `gate_in_maintenance` | Singurele porți disponibile sunt în mentenanță |
| `all_candidates_raced` | Concurență multi-replică, toate luate |
| *(skip: SkippedIdempotent)* | Zborul a mai fost alocat într-un tick anterior |

---

## Policy de asignare — ordinea verificărilor

```
CanAssign(gate, existingAllocs, from, to)
           │
           ▼
   gate.Status == "active"?
       │ NU → ErrGateInactive  (porți "inactive" complet ignorate)
       │ DA
       ▼
   gate.IsUnderMaintenance(from, to)?
       │ DA → ErrGateInMaintenance
       │ NU
       ▼
   există alloc (non-completed) care Overlaps(from, to)?
       │ DA → ErrGateOccupied
       │ NU
       ▼
      nil (OK — poarta e eligibilă)
```

---

## Ciclul complet `make serve`

```
STARTUP
  │
  ├─ Connect MongoDB
  ├─ Connect Redis
  ├─ Build OpenSky CachedClient
  ├─ Build AllocateFlightsUseCase
  ├─ Build ReportStatsUseCase
  └─ Start gocron
         │
         ├── Job 1: Allocator (1 min)
         │     ├─ Acquire Redlock
         │     ├─ GetArrivals (OpenSky + Redis cache)
         │     ├─ pentru fiecare zbor:
         │     │     ├─ idempotency check
         │     │     ├─ FindAllActive(gates)
         │     │     ├─ CanAssign per gate
         │     │     ├─ best-fit scoring
         │     │     └─ Create allocation (cu retry pe duplicate-key)
         │     └─ Release Redlock
         │
         └── Job 2: Reporter (5 min)
               ├─ FindAllActive(gates)
               ├─ FindAllActive(allocs)
               ├─ GetTodayCounters(Redis)
               └─ Emit Report:
                    - total/active gates
                    - free/busy gates
                    - gates under maintenance
                    - allocations today (success + exceptions)
                    - currently occupied list
         │
         [blocăm pe <-ctx.Done()]
         │
SIGINT / SIGTERM
  │
  ├─ ShutdownWithContext(15s) — așteptăm job-urile în curs
  ├─ Redis.Close()
  └─ MongoDB.Disconnect()
```
