.PHONY: up down deploy logs build migrate serve report allocate test test-e2e test-e2e-json test-mongo demo demo-clean fmt vet clean

# All Go toolchain invocations run inside an official golang container so the
# host machine only needs Docker. Module/build caches are persisted in named
# volumes to avoid re-downloading deps between invocations.
GO_IMAGE      ?= golang:1.23
GO_MOD_CACHE  := al-go-mod-cache
GO_BUILD_CACHE:= al-go-build-cache
APP_NETWORK   := airportlabs

GO_BASE := docker run --rm \
	-v "$(CURDIR)":/app -w /app \
	-v $(GO_MOD_CACHE):/go/pkg/mod \
	-v $(GO_BUILD_CACHE):/root/.cache/go-build \
	-e GOFLAGS=-buildvcs=false \
	$(GO_IMAGE)

# Same as GO_BASE but joined to the compose network and seeded with .env so
# the binary can resolve `mongo`/`redis` and read configuration.
APP_RUN := docker run --rm -i \
	--network $(APP_NETWORK) \
	--env-file .env \
	-v "$(CURDIR)":/app -w /app \
	$(GO_IMAGE)

## Dev targets (only mongo + redis, binary mounted from host)
up:
	docker compose up -d mongo redis

down:
	docker compose down

logs:
	docker compose logs -f

build:
	$(GO_BASE) go build -o bin/scheduler ./cmd/scheduler

migrate: build
	$(APP_RUN) ./bin/scheduler migrate

serve: build
	$(APP_RUN) ./bin/scheduler serve

report: build
	$(APP_RUN) ./bin/scheduler report

allocate: build
	$(APP_RUN) ./bin/scheduler allocate

## Demo target — runs a full cycle with mocksky (no real OpenSky credentials needed)
# Starts mongo + redis + mocksky, seeds gates, runs one allocation cycle, prints report.
# Flight definitions: demo/flights.json   Config: .env.demo
APP_RUN_DEMO := docker run --rm -i \
	--network $(APP_NETWORK) \
	--env-file .env.demo \
	-v "$(CURDIR)":/app -w /app \
	-v $(GO_MOD_CACHE):/go/pkg/mod \
	-v $(GO_BUILD_CACHE):/root/.cache/go-build \
	-e GOFLAGS=-buildvcs=false \
	$(GO_IMAGE)

demo: build
	docker compose build mocksky
	docker compose up -d --wait mongo redis mocksky
	$(APP_RUN_DEMO) ./bin/scheduler migrate
	$(APP_RUN_DEMO) ./bin/scheduler allocate
	$(APP_RUN_DEMO) ./bin/scheduler report

# Drops demo collections/keys, then re-runs the demo from scratch.
demo-clean: build
	docker compose build mocksky
	docker compose up -d --wait mongo redis mocksky
	docker run --rm --network $(APP_NETWORK) mongo:7 \
		mongosh mongodb://mongo:27017/airportlabs_demo \
		--quiet --eval "db.allocations.drop(); db.gates.drop(); print('demo db cleared')"
	docker run --rm --network $(APP_NETWORK) redis:7-alpine \
		redis-cli -h redis -n 2 FLUSHDB
	$(APP_RUN_DEMO) ./bin/scheduler migrate
	$(APP_RUN_DEMO) ./bin/scheduler allocate
	$(APP_RUN_DEMO) ./bin/scheduler report

## Deployment target (builds Docker image + starts full stack)
# Builds the scheduler Docker image and starts mongo, redis, and the scheduler
# as persistent compose services. Run `make migrate` once before the first
# deploy to seed the gate inventory.
deploy:
	docker compose up -d --build

## Test targets
test:
	$(GO_BASE) go test ./... -race -count=1

# E2E tests require `make up` (mongo + redis) to be running first.
test-e2e:
	docker run --rm -i \
		--network $(APP_NETWORK) \
		--env-file .env \
		-v "$(CURDIR)":/app -w /app \
		-v $(GO_MOD_CACHE):/go/pkg/mod \
		-v $(GO_BUILD_CACHE):/root/.cache/go-build \
		-e GOFLAGS=-buildvcs=false \
		$(GO_IMAGE) go test ./test/e2e/... \
			-tags integration -race -count=1 -v -timeout 120s

test-e2e-json:
	docker run --rm -i \
		--network $(APP_NETWORK) \
		--env-file .env \
		-v "$(CURDIR)":/app -w /app \
		-v $(GO_MOD_CACHE):/go/pkg/mod \
		-v $(GO_BUILD_CACHE):/root/.cache/go-build \
		-e GOFLAGS=-buildvcs=false \
		$(GO_IMAGE) go test ./test/e2e/... \
			-tags integration -count=1 -json -timeout 120s

# Mongo repo integration tests — requires only `make up` (mongo), no Redis, no .env.
test-mongo:
	docker run --rm -i \
		--network $(APP_NETWORK) \
		-e MONGO_URI=mongodb://mongo:27017 \
		-v "$(CURDIR)":/app -w /app \
		-v $(GO_MOD_CACHE):/go/pkg/mod \
		-v $(GO_BUILD_CACHE):/root/.cache/go-build \
		-e GOFLAGS=-buildvcs=false \
		$(GO_IMAGE) go test ./internal/infrastructure/mongo/... \
			-tags integration -race -count=1 -v -timeout 60s

fmt:
	$(GO_BASE) gofmt -w .

vet:
	$(GO_BASE) go vet ./...

clean:
	rm -rf bin/ coverage.out cover.out
