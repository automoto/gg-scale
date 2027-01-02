.PHONY: help build fmt test coverage coverage-reports install-test-reporter test-ci check-test-suites check-e2e-buckets \
	test-integration test-integration-ci test-e2e test-e2e-a test-e2e-b test-e2e-ci \
	test-plugins e2e e2e-agones \
	lint check quint quint-docker sqlc-gen templ-generate openapi \
	proto proto-docker build-example-plugin build-agones-plugin seed \
	up down logs psql migrate migrate-new \
	up-full down-full \
	bootstrap-token \
	docker-image docker-push \
	preflight clean clean-full \
	ui-up ui-seed ui-down test-ui test-ui-fast test-ui-update e2e-ui ui-showcase

.DEFAULT_GOAL := help

FULL_STACK := docker compose -f compose/full.yml

# GHCR: ghcr.io/automoto/gg-scale. CI publishes every stable vX.Y.Z tag after the
# full test suite passes. `make docker-push TAG=vX.Y.Z` is a maintainer fallback and
# needs `docker login ghcr.io` with a GitHub token that has write:packages. No
# floating tags (`latest`) are published; deployments pin an explicit tag or digest.
DOCKER_IMAGE ?= ghcr.io/automoto/gg-scale
TAG          ?= dev
GIT_COMMIT   ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
RELEASE_TAG_PATTERN := ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$$
# Platforms baked into the pushed manifest. amd64 is required — the relay VMs
# (and other x86 hosts) exec the binary directly; arm64 keeps local Apple-Silicon
# pulls working. A plain `docker build` only emits the builder's native arch, so
# an arm64 laptop would otherwise push an amd64-incompatible image.
PLATFORMS    ?= linux/amd64,linux/arm64
# The race detector makes bcrypt about 10 times slower, and the password tests
# spend most of their time there. blowfish is pure computation with no shared
# state, so only that package is compiled without race instrumentation.
RACE_FLAGS := -race -gcflags=golang.org/x/crypto/blowfish=-race=false
INTEGRATION_PARALLEL ?= 8
INTEGRATION_TIMEOUT  ?= 5m
END_TO_END_TIMEOUT   ?= 15m
SQLC_VERSION ?= 1.31.1
E2E_BUCKETS := a,b

# Fast component integrations cover the common database and subprocess paths.
# Exhaustive cross-component scenarios and live-stack probes run separately so
# CI can execute both lanes concurrently after lint and unit tests pass.
INTEGRATION_TEST_PACKAGES := \
	./tests/integration/auth/... \
	./tests/integration/db/... \
	./tests/integration/fleet/... \
	./tests/integration/internal/... \
	./tests/integration/jobs/... \
	./tests/integration/managementapi/... \
	./tests/integration/players/... \
	./tests/integration/projectadmin/... \
	./tests/integration/rbac/... \
	./tests/integration/secretconvert/... \
	./tests/integration/secretseal/... \
	./tests/integration/tenant/... \
	./tests/integration/twofactor/... \
	./tests/integration/verifycode/...

END_TO_END_TEST_PACKAGES := \
	./tests/integration/controlpanel/... \
	./tests/integration/httpapi/... \
	./tests/integration/matchmaker/... \
	./tests/integration/migrate/... \
	./tests/e2e/...

help: ## List available targets
	@grep -hE '^[a-zA-Z0-9_-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-22s %s\n", $$1, $$2}'

# ─── Go ─────────────────────────────────────────────────────────────────

UNIT_TEST_FLAGS = $(RACE_FLAGS) -covermode=atomic -coverprofile=coverage/coverage.out

build: ## Compile all packages
	go build ./...

fmt: ## go fmt all packages
	go fmt ./...

test: ## Unit tests with -race
	go test $(RACE_FLAGS) ./...

coverage: install-test-reporter ## Unit tests with native Go and HTML coverage reports
	mkdir -p coverage
	go test $(UNIT_TEST_FLAGS) ./...
	$(MAKE) coverage-reports

coverage-reports: ## Generate an HTML report from the filtered native Go coverage profile
	./scripts/filter-coverage.sh coverage/coverage.out
	go tool cover -html=coverage/coverage.out -o coverage/coverage.html

install-test-reporter:
	GOBIN="$(CURDIR)/bin" go -C tools install tool

test-ci: install-test-reporter ## Unit tests with CI-readable JSON and JUnit reports
	mkdir -p test-results coverage
	./bin/gotestsum --format github-actions --junitfile test-results/junit.xml --jsonfile test-results/go-test.json -- $(UNIT_TEST_FLAGS) ./...
	$(MAKE) coverage-reports

check-test-suites: ## Verify every tagged test package belongs to a CI lane
	@actual="$$(go list -tags='integration e2e' ./tests/integration/... ./tests/e2e/... | LC_ALL=C sort)"; \
	integration="$$(go list -tags='integration e2e' $(INTEGRATION_TEST_PACKAGES) | LC_ALL=C sort)"; \
	end_to_end="$$(go list -tags='integration e2e' $(END_TO_END_TEST_PACKAGES) | LC_ALL=C sort)"; \
	configured="$$(printf '%s\n%s\n' "$$integration" "$$end_to_end" | LC_ALL=C sort -u)"; \
	overlap=""; \
	for package in $$integration; do \
		if printf '%s\n' "$$end_to_end" | grep -Fqx "$$package"; then overlap="$$overlap $$package"; fi; \
	done; \
	if [ -n "$$overlap" ]; then echo "tagged test package belongs to multiple suites:$$overlap"; exit 1; fi; \
	if [ "$$actual" != "$$configured" ]; then \
		echo "tagged test package is missing from a Makefile suite"; \
		echo "discovered:"; echo "$$actual"; \
		echo "configured:"; echo "$$configured"; \
		exit 1; \
	fi

check-e2e-buckets: check-test-suites ## Verify every end-to-end test belongs to exactly one lettered bucket
	./scripts/e2e-bucket.sh check "$(E2E_BUCKETS)" -- $(END_TO_END_TEST_PACKAGES)

test-integration: check-test-suites ## Fast integration tests (Postgres via Testcontainers; needs Docker)
	go test $(RACE_FLAGS) -tags=integration -parallel=$(INTEGRATION_PARALLEL) -timeout=$(INTEGRATION_TIMEOUT) $(INTEGRATION_TEST_PACKAGES)

test-integration-ci: check-test-suites install-test-reporter ## Fast integration tests with CI-readable reports
	mkdir -p test-results
	./bin/gotestsum --format github-actions --junitfile test-results/junit.xml --jsonfile test-results/go-test.json -- $(RACE_FLAGS) -tags=integration -parallel=$(INTEGRATION_PARALLEL) -timeout=$(INTEGRATION_TIMEOUT) $(INTEGRATION_TEST_PACKAGES)

test-e2e: check-test-suites ## Exhaustive and live-stack end-to-end tests; run after `make up`
	go test $(RACE_FLAGS) -tags='integration e2e' -parallel=$(INTEGRATION_PARALLEL) -timeout=$(END_TO_END_TIMEOUT) $(END_TO_END_TEST_PACKAGES)

test-e2e-a: check-e2e-buckets install-test-reporter ## End-to-end bucket A with CI-readable reports
	mkdir -p test-results/end-to-end-a
	pattern="$$(./scripts/e2e-bucket.sh pattern a "$(E2E_BUCKETS)" -- $(END_TO_END_TEST_PACKAGES))"; \
		./bin/gotestsum --format github-actions --junitfile test-results/end-to-end-a/junit.xml --jsonfile test-results/end-to-end-a/go-test.json -- $(RACE_FLAGS) -tags='integration e2e' -parallel=$(INTEGRATION_PARALLEL) -timeout=$(END_TO_END_TIMEOUT) -run="$$pattern" $(END_TO_END_TEST_PACKAGES)

test-e2e-b: check-e2e-buckets install-test-reporter ## End-to-end bucket B with CI-readable reports
	mkdir -p test-results/end-to-end-b
	pattern="$$(./scripts/e2e-bucket.sh pattern b "$(E2E_BUCKETS)" -- $(END_TO_END_TEST_PACKAGES))"; \
		./bin/gotestsum --format github-actions --junitfile test-results/end-to-end-b/junit.xml --jsonfile test-results/end-to-end-b/go-test.json -- $(RACE_FLAGS) -tags='integration e2e' -parallel=$(INTEGRATION_PARALLEL) -timeout=$(END_TO_END_TIMEOUT) -run="$$pattern" $(END_TO_END_TEST_PACKAGES)

test-e2e-ci: check-test-suites install-test-reporter ## End-to-end tests with CI-readable reports; run after `make up`
	mkdir -p test-results
	./bin/gotestsum --format github-actions --junitfile test-results/junit.xml --jsonfile test-results/go-test.json -- $(RACE_FLAGS) -tags='integration e2e' -parallel=$(INTEGRATION_PARALLEL) -timeout=$(END_TO_END_TIMEOUT) $(END_TO_END_TEST_PACKAGES)

e2e: test-e2e ## Alias for test-e2e

# Needs a live k3s+Agones cluster: run the bw-ops dev/fleet-agones stack
# first (the fleet feature is beta, not part of GA).
e2e-agones: ## Beta: Agones backend test against a live cluster
	AGONES_E2E=1 go test -tags=agones_e2e -timeout=180s ./tests/integration/fleet/agones/...

# Already included in `make test-integration`; exists so the plugin path can
# be exercised in isolation while iterating on the supervisor. The tests
# build the Agones plugin, which takes longer on a cold build cache.
test-plugins: ## Plugin subprocess integration test in isolation
	go test $(RACE_FLAGS) -tags=integration -timeout=180s ./tests/integration/fleet/plugin/...

lint: ## golangci-lint
	golangci-lint run

check: lint test ## Local CI mirror: lint + unit tests

# Checks that run at the same time (QUINT_JOBS or JOBS). Each uses 2 TLC
# workers, so 2 jobs use 4 cores.
QUINT_JOBS ?= $(or $(JOBS),4)

quint: ## Model-check the Quint models in specs/quint (needs Node.js and Java 21+). QUINT_JOBS=<n> (or JOBS=<n>) sets the checks that run at the same time
	JOBS=$(QUINT_JOBS) ./specs/quint/check.sh $(QUINT_FILTER)

QUINT_IMAGE ?= ggscale-quint:local

quint-docker: ## Same as `make quint`, in Docker (no Node.js or Java on the host). QUINT_FILTER=<part of a module name> narrows the run
	docker build -q -t $(QUINT_IMAGE) - < specs/quint/Dockerfile
	docker run --rm -e QUINT=quint -e JOBS=$(QUINT_JOBS) -v $(CURDIR)/specs/quint:/work -v ggscale-quint-cache:/root/.quint $(QUINT_IMAGE) ./check.sh $(QUINT_FILTER)

# ─── Codegen ────────────────────────────────────────────────────────────

# Regenerates internal/db/sqlc/ from sqlc.yaml + internal/db/queries/.
# Runs sqlc in Docker so contributors don't need a host install.
sqlc-gen: ## Regenerate sqlc queries (Docker, pinned version)
	docker run --rm -v $(PWD):/src -w /src sqlc/sqlc:$(SQLC_VERSION) generate

# No version pin here: `go tool` resolves the generator from the `tool` directive
# in go.mod, the same file that pins the templ runtime. Both come from one module,
# so Dependabot bumps them together and they cannot drift. A `go run ...@vX.Y.Z`
# pin is invisible to Dependabot — that is how this sat on v0.2.543. Re-run this
# target and commit the result whenever templ is bumped.
templ-generate: ## Regenerate *_templ.go control panel templates
	go tool templ generate

# Regenerates openapi.yaml (the /v1 JSON API spec, used for SDK generation)
# directly from the huma-registered /v1 operations — the spec is emitted from
# the handlers themselves, so it cannot drift. See docs/openapi-generation.md.
openapi: ## Regenerate openapi.yaml from the /v1 routes
	@go run ./cmd/openapi-dump openapi.yaml

# Regenerates internal/fleet/plugin/proto/*.pb.go from fleet.proto. The
# generated files are committed so CI does not need protoc; this target only
# runs when the .proto schema changes. Requires protoc (brew install protobuf)
# plus protoc-gen-go and protoc-gen-go-grpc on $PATH ($GOPATH/bin after
# `go install google.golang.org/protobuf/cmd/protoc-gen-go@latest` and
# `go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest`).
proto: ## Regenerate fleet plugin gRPC stubs (needs protoc)
	PATH="$$PATH:$$(go env GOPATH)/bin" protoc \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		internal/fleet/plugin/proto/fleet.proto

PROTO_IMAGE ?= ggscale-proto:local

# Same as `make proto`, in Docker with the pinned protoc and plugin versions
# of internal/fleet/plugin/proto/Dockerfile, so nothing is installed on the
# host and the output is the same on each computer.
proto-docker: ## Regenerate fleet plugin gRPC stubs in Docker (no protoc on the host)
	docker build -q -t $(PROTO_IMAGE) - < internal/fleet/plugin/proto/Dockerfile
	docker run --rm -v $(CURDIR):/src -w /src $(PROTO_IMAGE) protoc \
		--go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		internal/fleet/plugin/proto/fleet.proto

# Drop the result at $$GGSCALE_PLUGIN_DIR/ggscale-fleet-example and run core
# with FLEET_BACKEND=plugin:example to exercise the plugin path end-to-end.
build-example-plugin: ## Build the reference fleet plugin
	go build -o bin/ggscale-fleet-example ./examples/ggscale-fleet-example

# Put the result in $$FLEET_PLUGIN_DIR as ggscale-fleet-agones and run core
# with FLEET_BACKEND=plugin:agones.
build-agones-plugin: ## Build the Agones fleet plugin
	go build -o bin/ggscale-fleet-agones ./cmd/ggscale-fleet-agones

seed: ## Seed dev data (destructive: -force)
	go run ./scripts/ggscale-seed -force

# ─── Simple stack (self-hosting) ────────────────────────────────────────

up: preflight ## Basic stack: server + Postgres + Mailpit
	docker compose up -d --build --wait

down: ## Stop the basic stack
	docker compose down --remove-orphans

logs: ## Tail ggscale-server logs
	docker compose logs -f --tail=200 ggscale-server

psql: ## psql shell into the dev Postgres
	docker compose exec postgres psql -U ggscale -d ggscale

migrate: ## Run pending DB migrations
	docker compose run --rm migrate

migrate-new: ## New migration pair: make migrate-new NAME=<descriptor>
	@test -n "$(NAME)" || (echo "usage: make migrate-new NAME=<descriptor>" && exit 1)
	@last=$$(ls db/migrations/*.up.sql | sed -E 's|.*/([0-9]+)_.*|\1|' | sort -n | tail -1); \
	  next=$$(printf "%04d" $$((10#$$last + 1))); \
	  touch db/migrations/$${next}_$(NAME).up.sql db/migrations/$${next}_$(NAME).down.sql; \
	  echo "created db/migrations/$${next}_$(NAME).up.sql"; \
	  echo "created db/migrations/$${next}_$(NAME).down.sql"

bootstrap-token: ## Print ./data/bootstrap.token (sudo cat only if needed)
	@bash scripts/bootstrap-token.sh

clean: ## Stop the basic stack and delete its volumes
	docker compose down -v --remove-orphans

# ─── Fleet feature (beta, not part of GA) ───────────────────────────────
# The k3s + Agones fleet stack and its e2e tests live in the bw-ops repo
# (dev/fleet-agones/) — they depend on external manifests and clusters.

# ─── Full dev stack (base + prometheus) ─────────────────────────────────

up-full: preflight ## Contributor stack: base + Prometheus
	$(FULL_STACK) up -d --wait

down-full: ## Stop the full stack
	$(FULL_STACK) down --remove-orphans

clean-full: ## Stop the full stack and delete its volumes
	$(FULL_STACK) down -v --remove-orphans

# ─── Container image (ggscale-server) ────────────────────────────────────

docker-image: ## Build $(DOCKER_IMAGE):$(TAG) locally (host arch only; TAG defaults to dev)
	docker build \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg RELEASE=$(TAG) \
		-t $(DOCKER_IMAGE):$(TAG) \
		.

docker-push: ## Push a multi-arch ($(PLATFORMS)) manifest to GHCR; requires TAG=vX.Y.Z
	@printf '%s\n' '$(TAG)' | grep -Eq '$(RELEASE_TAG_PATTERN)' \
		|| (echo "usage: make docker-push TAG=vX.Y.Z -- TAG='$(TAG)' is not a stable release tag; nothing pushed" && exit 1)
	docker buildx inspect ggscale-builder >/dev/null 2>&1 \
		|| docker buildx create --name ggscale-builder --driver docker-container --use
	docker buildx build \
		--builder ggscale-builder \
		--platform $(PLATFORMS) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg RELEASE=$(TAG) \
		-t $(DOCKER_IMAGE):$(TAG) \
		--push .

# ─── Misc ───────────────────────────────────────────────────────────────

preflight: ## Verify docker daemon + .env before `up`
	@bash scripts/preflight.sh

# ─── UI tests (Playwright in Docker; separate stack, ports 18080/15432) ─

UI_COMPOSE  := docker compose -p ggscale-ui -f docker-compose.yml -f tests/ui/compose.yml
UI_IMAGE    ?= mcr.microsoft.com/playwright:v1.65.2-noble@sha256:d25b33f3d4d72b7cdc149823ebe8ced8df5d9cd2ceb543cfc92e1bfac071d2e5
UI_RUN      := docker run --rm --ipc=host --network ggscale-ui_default -v $(CURDIR)/tests/ui:/work -w /work -e BASE_URL=http://ggscale-server:8080 $(UI_IMAGE) sh -c
UI_ARGS     ?=
# A --project in UI_ARGS replaces the default browser projects.
UI_PROJECTS = $(if $(filter --project=%,$(UI_ARGS)),,--project=chromium-desktop --project=chromium-phone)
# Install node packages only when the lock file changed (node_modules stays in tests/ui).
UI_NPM      := [ "$$(cat node_modules/.lock-sha 2>/dev/null)" = "$$(sha1sum package-lock.json)" ] || { npm ci && sha1sum package-lock.json > node_modules/.lock-sha; }

ui-up: ## Start the UI test stack (separate from the dev stack)
	$(UI_COMPOSE) up -d --build --wait

ui-seed: ## Seed fixed demo data into the UI test stack
	DATABASE_URL='postgres://ggscale:ggscale@localhost:15432/ggscale?sslmode=disable' \
		go run ./scripts/ggscale-seed -force -rand-seed 1 -now 2026-01-15T12:00:00Z

ui-down: ## Stop the UI test stack and delete its volumes
	$(UI_COMPOSE) down -v --remove-orphans

test-ui: ui-down ui-up ## Browser tests on a fresh UI test stack (needs Docker)
	$(UI_RUN) '$(UI_NPM) && npx playwright test --project=fresh --pass-with-no-tests $(filter-out --project=%,$(UI_ARGS))'
	$(MAKE) ui-seed
	$(UI_RUN) '$(UI_NPM) && npx playwright test --project=setup $(UI_PROJECTS) $(UI_ARGS)'
	@echo "Report: tests/ui/playwright-report/index.html"

test-ui-fast: ## Re-seed and run browser tests on the running UI stack (no rebuild: only for test-file changes)
	$(MAKE) ui-seed
	$(UI_RUN) '$(UI_NPM) && npx playwright test --project=setup $(UI_PROJECTS) $(UI_ARGS)'

e2e-ui: ui-down ui-up ## Feature smoke tests in the browser on a fresh UI test stack (needs Docker)
	$(MAKE) ui-seed
	$(UI_RUN) '$(UI_NPM) && npx playwright test --project=setup $(UI_PROJECTS) --grep @smoke $(UI_ARGS)'
	@echo "Report: tests/ui/playwright-report/index.html"

ui-showcase: ui-down ui-up ## Screenshots for docs and the website, saved in tests/ui/showcase (needs Docker)
	$(MAKE) ui-seed
	$(UI_RUN) '$(UI_NPM) && SHOWCASE=1 npx playwright test --project=setup --project=chromium-desktop --project=chromium-phone --grep @showcase'
	@echo "Screenshots: tests/ui/showcase"

test-ui-update: override UI_ARGS += --update-snapshots
test-ui-update: test-ui ## Same as test-ui, but rewrite the screenshot baselines
