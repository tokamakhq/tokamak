# Tokamak service Makefile.
#
# Scope: anything that lives inside tokamak-services: service setup (.env,
# dirs), Go build and tooling, code quality, Swagger generation, and the
# in-tree test suites. Compose lifecycle, image builds, and DB ops live in
# infra/docker/tokamak/Makefile. CLI build lives in tokamak-cli/.
#
# Common targets:
#   make setup             - Create .env from config/env.dev.example, scaffold dirs
#   make build             - Build and compile gateway/core/auth/billing services
#   make test              - Run short Go tests for contract and core
#   make swagger           - Regenerate OpenAPI/Swagger docs from core/cmd/gateway
#   make wire              - Regenerate Wire DI in core/internal/bootstrap/runtime
#   make lint              - Run vet, route manifest, header, depguard, split lints

GO_SERVICES_DIR := services
CONTRACT_DIR    := $(GO_SERVICES_DIR)/contract
TOOLS_DIR       := $(GO_SERVICES_DIR)/tools
GATEWAY_DIR     := $(GO_SERVICES_DIR)/gateway
AUTH_DIR        := $(GO_SERVICES_DIR)/auth
BILLING_DIR     := $(GO_SERVICES_DIR)/billing
CORE_DIR        := $(GO_SERVICES_DIR)/core
LITE_DIR        := $(GO_SERVICES_DIR)/lite
BIN_DIR         := $(GO_SERVICES_DIR)/bin
SWAG_VERSION    ?= v1.8.12
# swag type-checks the services with the Go it runs on, and `go run pkg@version`
# runs outside any module, so pin it to the toolchain the services build with.
SWAG_GOTOOLCHAIN ?= $(shell awk '/^toolchain/ {print $$2}' services/core/go.mod)
# Where `setup` writes the environment file (POSIX shells). The isolated
# onboarding e2e points it at a throwaway file instead of tokamak-services/.env.
ENV_FILE        ?= .env
GOEXE           ?= $(shell go env GOEXE 2>/dev/null)

# ============================================================================
# SETUP & ENVIRONMENT
# ============================================================================

.PHONY: setup check-deps install-deps

setup:
	@echo "Setting up tokamak service environment..."
ifeq ($(OS),Windows_NT)
# $(OS) is Windows_NT whenever make runs on Windows, but make's SHELL is
# whatever is on PATH — usually sh.exe from Git Bash, not cmd.exe. cmd-only
# syntax (`if not exist ... (...)`) is a sh parse error there:
#   /usr/bin/sh: -c: syntax error near unexpected token `('
# Shell out to PowerShell explicitly instead, matching the `wait-api` target
# in infra/docker/tokamak/Makefile. This works under sh.exe and cmd.exe alike.
	@powershell -NoProfile -Command "if (Test-Path .env) { Write-Host '  .env exists' } else { Copy-Item 'config\env.dev.example' '.env'; Write-Host '  .env created' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_BILLING_INTERNAL_TOKENS=.' -Quiet) { Write-Host '  billing internal API token present' } else { Add-Content .env ('TOKAMAK_BILLING_INTERNAL_TOKENS=' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  billing internal API token generated' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_BILLING_OPS_TOKENS=.' -Quiet) { Write-Host '  billing ops API token present' } else { Add-Content .env ('TOKAMAK_BILLING_OPS_TOKENS=' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  billing ops API token generated' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET=.' -Quiet) { Write-Host '  billing dev webhook secret present' } else { Add-Content .env ('TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET=whsec_' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  billing dev webhook secret generated' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET=.' -Quiet) { Write-Host '  Airwallex dev webhook secret present' } else { Add-Content .env ('TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET=' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  Airwallex dev webhook secret generated' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS=.' -Quiet) { Write-Host '  billing deposit binding secret present' } else { Add-Content .env ('TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS=' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  billing deposit binding secret generated' }"
	@powershell -NoProfile -Command "if (Select-String -Path .env -Pattern '^TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY=.' -Quiet) { Write-Host '  provider-key encryption key present' } else { Add-Content .env ('TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY=' + [guid]::NewGuid().ToString('N') + [guid]::NewGuid().ToString('N')); Write-Host '  provider-key encryption key generated' }"
	@powershell -NoProfile -Command "New-Item -ItemType Directory -Force -Path backups, logs | Out-Null"
else
	@if [ ! -f "$(ENV_FILE)" ]; then cp config/env.dev.example "$(ENV_FILE)" && echo "  .env created"; else echo "  .env exists"; fi
	@if grep -q '^TOKAMAK_BILLING_INTERNAL_TOKENS=.' "$(ENV_FILE)" 2>/dev/null; then \
	  echo "  billing internal API token present"; \
	else \
	  tok=$$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom 2>/dev/null | od -An -tx1 | tr -d ' \n'); \
	  if [ -n "$$tok" ]; then \
	    printf 'TOKAMAK_BILLING_INTERNAL_TOKENS=%s\n' "$$tok" >> "$(ENV_FILE)"; \
	    echo "  billing internal API token generated"; \
	  else \
	    echo "  WARNING: no openssl and no /dev/urandom; set TOKAMAK_BILLING_INTERNAL_TOKENS by hand (openssl rand -hex 32) or billing leaves /internal/v1 unregistered"; \
	  fi; \
	fi
	@# The provider-side secrets compose.billing-dev.yml requires (Stripe's and
	@# Airwallex's webhook secrets, the binding secret, the ops token). Same
	@# reasoning as the internal token: generated per checkout, never committed.
	@# The Claude Pool cipher key also encrypts organizations' own provider keys
	@# (bring your own key); compose.byok-dev.yml requires it.
	@for pair in "TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET:whsec_" "TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET:" "TOKAMAK_BILLING_DEPOSIT_BINDING_SECRETS:" "TOKAMAK_BILLING_OPS_TOKENS:" "TOKAMAK_CLAUDE_POOL_TOKEN_ENCRYPTION_KEY:"; do \
	  var=$${pair%%:*}; prefix=$${pair#*:}; \
	  if grep -q "^$$var=." "$(ENV_FILE)" 2>/dev/null; then \
	    echo "  $$var present"; \
	  else \
	    tok=$$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom 2>/dev/null | od -An -tx1 | tr -d ' \n'); \
	    if [ -n "$$tok" ]; then \
	      printf '%s=%s%s\n' "$$var" "$$prefix" "$$tok" >> "$(ENV_FILE)"; echo "  $$var generated"; \
	    else \
	      echo "  WARNING: could not generate $$var; set it by hand (openssl rand -hex 32) before using compose.billing-dev.yml"; \
	    fi; \
	  fi; \
	done
	@mkdir -p backups logs
endif
	@echo "  Service environment ready"

check-deps:
	@echo "Checking dependencies..."
	@go version >/dev/null 2>&1 || echo "Go not found"
	@docker --version >/dev/null 2>&1 || echo "Docker not found (needed for compose targets in infra/docker/tokamak)"
	@echo "Dependency check complete"

install-deps: swagger-install
	@echo "  Development dependencies installed"

# ============================================================================
# BUILD
# ============================================================================

.PHONY: build build-workspace build-gateway build-core build-auth build-billing clean-build prepare-bin

build: build-workspace build-gateway build-core build-auth build-billing

build-workspace:
	@echo "Building contract/tools/core modules and service binaries..."
	@$(MAKE) -C $(GO_SERVICES_DIR) build
	@echo "  Module build complete"

prepare-bin:
ifeq ($(OS),Windows_NT)
	@powershell -NoProfile -Command "New-Item -ItemType Directory -Force -Path '$(BIN_DIR)' | Out-Null"
else
	@mkdir -p $(BIN_DIR)
endif

build-gateway: prepare-bin
	@echo "Building tokamak-gateway..."
	@cd $(GATEWAY_DIR) && go build -o ../bin/gateway$(GOEXE) ./cmd/gateway
	@echo "  Built: $(BIN_DIR)/gateway$(GOEXE)"

build-core: prepare-bin
	@echo "Building tokamak-core..."
	@cd $(CORE_DIR) && go build -o ../bin/core$(GOEXE) ./cmd/core
	@echo "  Built: $(BIN_DIR)/core$(GOEXE)"

build-auth: prepare-bin
	@echo "Building tokamak-auth..."
	@cd $(AUTH_DIR) && go build -o ../bin/auth$(GOEXE) ./cmd/auth
	@echo "  Built: $(BIN_DIR)/auth$(GOEXE)"

build-billing: prepare-bin
	@echo "Building tokamak-billing..."
	@cd $(BILLING_DIR) && go build -o ../bin/billing$(GOEXE) ./cmd/billing
	@echo "  Built: $(BIN_DIR)/billing$(GOEXE)"

clean-build:
ifeq ($(OS),Windows_NT)
	@powershell -NoProfile -Command "Remove-Item -LiteralPath '$(BIN_DIR)' -Recurse -Force -ErrorAction SilentlyContinue"
else
	@rm -rf $(BIN_DIR)
endif

# ============================================================================
# SWAGGER / CODEGEN
# ============================================================================

.PHONY: swagger doc swagger-combine swagger-combine-check swagger-install swagger-auth swagger-all wire gormgen rbac-manifest

swagger doc:
	@echo "Generating Swagger documentation (core)..."
	@cd $(CORE_DIR) && GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/swaggo/swag/cmd/swag@$(SWAG_VERSION) init \
		--dir ../gateway/cmd/gateway,./internal/bootstrap/httpserver,./internal/handlers,./internal/requests,./internal/responses \
		--generalInfo main.go \
		--output ./swagger \
		--parseDependency \
		--parseInternal
	@echo "  Core Swagger generated at $(CORE_DIR)/swagger/"

# Per-service swagger generation. Each service produces its own
# swagger.json + swagger.yaml + docs.go alongside the service binary.
# Aggregation into a single document for the gateway happens via the
# `swagger-combine` target (see Step 2 of the OpenAPI plan).
swagger-auth:
	@echo "Generating Swagger documentation (auth)..."
	@cd $(AUTH_DIR) && GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/swaggo/swag/cmd/swag@$(SWAG_VERSION) init \
		--dir ./cmd/auth,./internal/http \
		--generalInfo main.go \
		--output ./swagger \
		--parseDependency \
		--parseInternal
	@echo "  Auth Swagger generated at $(AUTH_DIR)/swagger/"

# swagger-all generates per-service specs and then merges them into
# $(CORE_DIR)/swagger/swagger-combined.json so the gateway can serve
# the unified document.
swagger-all: swagger swagger-auth swagger-combine

swagger-combine:
	@echo "Merging per-service swagger documents..."
	@cd $(TOOLS_DIR) && go run ./swaggermerge \
		--core ../../$(CORE_DIR)/swagger/swagger.json \
		--auth ../../$(AUTH_DIR)/swagger/swagger.json \
		--out  ../../$(CORE_DIR)/swagger/swagger-combined.json
	@echo "  Combined swagger written to $(CORE_DIR)/swagger/swagger-combined.json"

# The combined document is what ServeCombinedSwagger actually serves, and it is
# derived from the per-service swagger.json files by a tool nobody runs on its
# own. Two PRs in a row shipped swagger.json changes without it, so the
# check rides on the target CI enforces. Structural comparison: whitespace and
# key order do not count as drift.
swagger-combine-check:
	@echo "Checking swagger-combined.json against the per-service specs..."
	@cd $(TOOLS_DIR) && go run ./swaggermerge --check \
		--core ../../$(CORE_DIR)/swagger/swagger.json \
		--auth ../../$(AUTH_DIR)/swagger/swagger.json \
		--out  ../../$(CORE_DIR)/swagger/swagger-combined.json
	@echo "  Combined swagger up to date"

swagger-install:
	@echo "Installing swag..."
	@go install github.com/swaggo/swag/cmd/swag@$(SWAG_VERSION)
	@echo "  swag installed"

wire:
	@echo "Regenerating Wire DI..."
	@cd $(CORE_DIR) && GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/google/wire/cmd/wire@v0.7.0 ./internal/bootstrap/runtime
	@echo "  Wire generated"

# gormgen introspects a live schema. With GORMGEN_DSN set it uses that database
# as-is (a libpq keyword DSN whose search_path resolves the core schema, e.g.
# "host=... user=... password=... dbname=... sslmode=disable search_path=llm_api,public").
# Otherwise it starts a throwaway pgvector Postgres 18 on a random loopback port,
# applies every core *.up.sql with {{SCHEMA}} substituted, runs gormgen, and removes
# the container on exit. Needs docker for the throwaway path.
GORMGEN_PG_IMAGE ?= pgvector/pgvector:pg18
GORMGEN_SCHEMA   ?= llm_api

gormgen:
	@echo "Generating GORM gen code..."
	@set -eu; \
	if [ -n "$${GORMGEN_DSN:-}" ]; then \
		cd $(CORE_DIR) && DB_POSTGRESQL_WRITE_DSN="$$GORMGEN_DSN" go run cmd/gormgen/gormgen.go; \
	else \
		command -v docker >/dev/null || { echo "gormgen: docker is required (or set GORMGEN_DSN)" >&2; exit 1; }; \
		cid=$$(docker run -d --rm -e POSTGRES_PASSWORD=gormgen -e POSTGRES_DB=gormgen \
			-p 127.0.0.1::5432 $(GORMGEN_PG_IMAGE)); \
		trap 'docker rm -f "$$cid" >/dev/null 2>&1 || true' EXIT INT TERM; \
		port=$$(docker port "$$cid" 5432/tcp | head -n1 | sed 's/.*://'); \
		psql_q() { docker exec -i -e PGOPTIONS="-c search_path=$(GORMGEN_SCHEMA),public" "$$cid" \
			psql -h 127.0.0.1 -U postgres -d gormgen -q -v ON_ERROR_STOP=1 "$$@"; }; \
		i=0; until psql_q -c 'SELECT 1' >/dev/null 2>&1; do \
			i=$$((i+1)); [ $$i -le 60 ] || { echo "gormgen: postgres did not become ready" >&2; exit 1; }; sleep 1; \
		done; \
		psql_q -c 'CREATE SCHEMA $(GORMGEN_SCHEMA)' >/dev/null; \
		for f in $(CORE_DIR)/migrations/*.up.sql; do \
			sed 's/{{SCHEMA}}/$(GORMGEN_SCHEMA)/g' "$$f" | psql_q -1 >/dev/null || { echo "gormgen: migration $$f failed" >&2; exit 1; }; \
		done; \
		cd $(CORE_DIR) && DB_POSTGRESQL_WRITE_DSN="host=127.0.0.1 port=$$port user=postgres password=gormgen dbname=gormgen sslmode=disable search_path=$(GORMGEN_SCHEMA),public" \
			go run cmd/gormgen/gormgen.go; \
	fi

rbac-manifest:
	@echo "Generating RBAC permission call-site manifest..."
	@cd $(TOOLS_DIR) && go run ./rbacmanifest ../
	@echo "  RBAC manifest generated"

# ============================================================================
# CODE QUALITY
# ============================================================================

.PHONY: fmt lint vet routemanifest-check forbiddenheader-check depguard-check billingclass-check split-shell-lints

fmt:
	@echo "Formatting Go code..."
	@cd $(CONTRACT_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(TOOLS_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(GATEWAY_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(AUTH_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(BILLING_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(CORE_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@cd $(LITE_DIR) && gofmt -w $$(go list -f '{{.Dir}}' ./...)
	@echo "  Code formatted"

# CI runs the same target so local and CI signals stay aligned.
lint: vet routemanifest-check forbiddenheader-check depguard-check billingclass-check swagger-combine-check split-shell-lints

vet:
	@echo "Running go vet..."
	@cd $(CONTRACT_DIR) && go vet ./...
	@cd $(TOOLS_DIR) && go vet ./...
	@cd $(GATEWAY_DIR) && go vet ./...
	@cd $(AUTH_DIR) && go vet ./...
	@cd $(BILLING_DIR) && go vet ./...
	@cd $(CORE_DIR) && go vet ./...
	@cd $(LITE_DIR) && go vet ./...
	@echo "  Vet complete"

routemanifest-check:
	@echo "Running route manifest check..."
	@cd $(TOOLS_DIR) && go run ./routemanifest -root ../ -check
	@echo "  Route manifest clean"

forbiddenheader-check:
	@echo "Running forbidden-header read check..."
	@cd $(TOOLS_DIR) && go run ./forbiddenheaderlint -root ../ -check
	@echo "  Forbidden-header reads clean"

depguard-check:
	@echo "Running depguard import-fence check..."
	@cd $(TOOLS_DIR) && go run ./depguard -root ../ -check
	@echo "  Depguard clean"

# The billing route/funnel classification gates. These live as Go tests rather
# than as tools/ lints because they need the registry's own types, but a test is
# only a gate if something blocking runs it — and `make test` is not in any
# required CI job (the one job that runs unit tests, tokamak-sonarqube.yml, sets
# continue-on-error: true, and the blocking backend job runs `make lint`). So
# they are attached HERE, to the target CI actually enforces.
#
# Keep this list to the conformance suites. It is not a substitute for
# `make test`; it is the subset whose redness must block a merge, because what
# they catch is a new billable route that nobody classified — a request that is
# served and paid for and then cannot be attributed to a charge.
billingclass-check:
	@echo "Running billing route/funnel classification conformance..."
	@cd $(CORE_DIR) && go test -count=1 \
		./internal/domain/billingroute/... \
		./internal/domain/usagetracking/...
	@echo "  Billing classification conformance clean"

split-shell-lints:
	@bash scripts/ci/verify-grandfather-shrink.sh
	@bash scripts/ci/verify-no-db-from-gateway.sh
	@bash scripts/ci/verify-no-rbac-snapshot-load-in-core.sh
	@bash scripts/ci/verify-no-keycloak-import-in-core.sh
	@bash scripts/ci/verify-frozen-api-handlers.sh

# ============================================================================
# TESTS
# ============================================================================

.PHONY: test test-e2e-auth test-e2e-delegation test-e2e-boundary test-e2e-usage test-e2e-billing test-e2e-byok test-e2e-all

test:
	@$(MAKE) -C $(GO_SERVICES_DIR) test

# ── Microservice boundary suites ───────────────────────────────────────────
# Each suite hits the gateway by default (TEST_GATEWAY_URL) and uses the
# shared testclient package. Suites skip gracefully when the env knobs
# they need (TEST_ACCESS_TOKEN, etc.) are unset, so they're safe to run in
# lightweight environments.
test-e2e-auth:
	@cd tests && go test -count=1 -v ./e2e/auth/... -timeout 3m

test-e2e-delegation:
	@cd tests && go test -count=1 -v ./e2e/delegation/... -timeout 3m

# Usage/analytics pipeline e2e: needs TEST_API_KEY and a stack whose
# provider serves TEST_USAGE_MODEL (see tests/e2e/usage/usage_test.go).
test-e2e-usage:
	@cd tests && go test -count=1 -v ./e2e/usage/... -timeout 5m

# Platform -> Organization boundary: the wall, the impersonate-owner door, and
# org ownership. The denial cases need a SECOND identity and skip loudly
# without it — set E2E_PLATFORM_ONLY_TOKEN (a platform admin who is a member of
# no organization) to exercise them, plus E2E_OWNED_ORG_ID / E2E_ORPHAN_ORG_ID
# for the door round-trip and the orphaned-org refusal.
test-e2e-boundary:
	@cd tests && go test -count=1 -v ./e2e/boundary/... -timeout 3m

# The customer-facing money path: gateway -> delegation JWT -> billing ->
# fakestripe -> signed webhook -> inbox drain -> ledger. Needs a stack brought
# up with compose.billing-dev.yml (make -C ../infra/docker/tokamak
# up-billing-dev) and a session: TEST_ACCESS_TOKEN, or TEST_PREVIEW_LOGIN=1
# against a preview-auth stack. Skips loudly when the deposit surface is not
# mounted (plain stack, no Stripe key) or fakestripe is unreachable.
#
# The enforced-wallet case (402 -> top-up -> 200) additionally needs the ops
# token (to move the wallet to ENFORCED) and a priced model routed to the
# usagestub container (`make -C ../infra/docker/tokamak billing-dev-seed-provider`).
# The token defaults to the first entry of TOKAMAK_BILLING_OPS_TOKENS in .env,
# then to the compose dev default; it skips loudly when neither is present.
#
# THREE PHASES, and each split is a precondition rather than tidiness.
#
# Phase 1 runs the funded paths against the stack's DEFAULT provider (Stripe).
# Phase 1b is the AIRWALLEX half of the provider matrix (multi-provider plan §9
# row 5): a purchase cannot name its provider (MP-5), so the billing service is
# recreated with TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=airwallex, the
# Airwallex suite runs, and the default is put back. The Stripe rows phase 1
# left behind stay routed to Stripe throughout (MP-4).
# Phase 2 is the enforced-wallet case, which is about what an EMPTY wallet does
# — it asserts the 402 a customer with no credit gets. Every purchase the
# earlier phases make leaves credit behind, so it resets the billing schema and
# re-provisions first; without that it skipped forever on a funded wallet, which
# is the shape in which it silently stopped testing anything.
#
# Set BILLING_E2E_NO_RESET=1 to run phase 1 only (no docker access needed).
test-e2e-billing:
	@ops=$${TEST_BILLING_OPS_TOKEN:-$$(grep -E '^TOKAMAK_BILLING_OPS_TOKENS=.' .env 2>/dev/null | tail -n1 | cut -d= -f2- | cut -d, -f1)}; \
	if [ -z "$$ops" ]; then 	  echo "TEST_BILLING_OPS_TOKEN is empty: run \`make setup\` so .env carries TOKAMAK_BILLING_OPS_TOKENS (the enforced-wallet case needs the ops activation verb), or set it yourself" >&2; 	  exit 1; 	fi; \
	matrix=$$(mktemp -t billing-e2e-matrix.XXXXXX); \
	echo "== phase 1: the funded paths (purchases, cards, auto top-up)"; \
	(cd tests && TEST_PREVIEW_LOGIN=$${TEST_PREVIEW_LOGIN:-1} TEST_BILLING_OPS_TOKEN="$$ops" \
	  TEST_BILLING_URL=$${TEST_BILLING_URL:-http://localhost:8093} \
	  TEST_FAKEAIRWALLEX_URL=$${TEST_FAKEAIRWALLEX_URL:-http://localhost:12112} \
	  TEST_MATRIX_STATE_FILE="$$matrix" \
	  TEST_BILLING_PAID_MODEL=$${TEST_BILLING_PAID_MODEL:-openai/usagestub-mini} \
	  go test -count=1 -v ./e2e/billing/... -skip 'Enforced|Airwallex' -timeout 8m) || exit 1; \
	if [ "$${BILLING_E2E_NO_RESET:-}" = "1" ]; then \
	  echo "== phases 1b and 2 skipped (BILLING_E2E_NO_RESET=1)"; exit 0; \
	fi; \
	echo ""; echo "== phase 1b: the Airwallex half of the provider matrix (default provider switched to airwallex)"; \
	$(MAKE) --no-print-directory -C ../infra/docker/tokamak billing-dev-default PROVIDER=airwallex >/dev/null && \
	(cd tests && TEST_PREVIEW_LOGIN=$${TEST_PREVIEW_LOGIN:-1} TEST_BILLING_OPS_TOKEN="$$ops" \
	  TEST_BILLING_URL=$${TEST_BILLING_URL:-http://localhost:8093} \
	  TEST_FAKEAIRWALLEX_URL=$${TEST_FAKEAIRWALLEX_URL:-http://localhost:12112} \
	  TEST_MATRIX_STATE_FILE="$$matrix" \
	  go test -count=1 -v ./e2e/billing/... -run 'Airwallex' -timeout 8m); awx=$$?; rm -f "$$matrix"; \
	$(MAKE) --no-print-directory -C ../infra/docker/tokamak billing-dev-default PROVIDER=stripe >/dev/null; restore=$$?; \
	[ "$$awx" = "0" ] || exit $$awx; \
	[ "$$restore" = "0" ] || { echo "billing could not be put back on the stripe default (exit $$restore)" >&2; exit $$restore; }; \
	echo ""; echo "== phase 2: the empty wallet (402 -> top-up -> 200), on a fresh schema"; \
	$(MAKE) --no-print-directory -C ../infra/docker/tokamak billing-dev-reset >/dev/null && \
	$(MAKE) --no-print-directory -C ../infra/docker/tokamak billing-dev-provision >/dev/null && \
	(cd tests && TEST_PREVIEW_LOGIN=$${TEST_PREVIEW_LOGIN:-1} TEST_BILLING_OPS_TOKEN="$$ops" \
	  TEST_BILLING_URL=$${TEST_BILLING_URL:-http://localhost:8093} \
	  TEST_BILLING_PAID_MODEL=$${TEST_BILLING_PAID_MODEL:-openai/usagestub-mini} \
	  go test -count=1 -v ./e2e/billing/... -run 'Enforced' -timeout 8m)

# test-e2e-all is the umbrella target over the service-boundary suites.
# test-e2e-billing is deliberately not in it: it needs the billing dev override.
# Bring your own key: add a key → serve → internal price → auto-disable →
# fallback → org_only 503, against a stack brought up with
# compose.byok-dev.yml (make -C ../infra/docker/tokamak up-byok-dev). Set
# FALLBACK_PROVIDER to a platform provider pointed at byokstub to run the
# fallback legs; see tests/e2e/byok/README.md.
test-e2e-byok:
	@tests/e2e/byok/walk.sh

test-e2e-all: test-e2e-auth test-e2e-delegation test-e2e-boundary test-e2e-usage


# ============================================================================
# golangci-lint, race detector and the one-command check
# ============================================================================
# `make verify` runs what CI runs, offline: the repository guards (`lint`), the
# pinned golangci-lint v2 set on NEW code, and the unit tests. A missing tool or
# failure is a failure, never a skip. Conventions: docs/coding-standards.md.
#
# golangci-lint is gated on new and changed code (--new-from-rev) so the
# existing backlog does not block unrelated work while it is burned down:
#   make golangci                         # new code vs LINT_BASE
#   make golangci LINT_BASE=origin/main   # new code vs a branch
#   make golangci-all                     # the whole backlog, report only
GOLANGCI_VERSION ?= v2.15.0
GOLANGCI         := GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
GO_MODULES       := contract gateway auth billing core lite tools
# Default base: the merge-base with origin/main when that branch already has the
# services (so a PR is judged on its own diff); otherwise HEAD, i.e. only
# uncommitted changes.
LINT_BASE        ?= $(shell if git cat-file -e origin/main:tokamak-services/Makefile 2>/dev/null; then git merge-base HEAD origin/main; else echo HEAD; fi)

.PHONY: golangci golangci-all race verify
golangci:
	@echo "golangci-lint $(GOLANGCI_VERSION) on code changed since $(LINT_BASE)..."
	@for m in $(GO_MODULES); do \
		echo "  $$m"; \
		(cd $(GO_SERVICES_DIR)/$$m && $(GOLANGCI) run --config $(CURDIR)/.golangci.yml --new-from-rev=$(LINT_BASE) ./...) || exit 1; \
	done

golangci-all:
	@for m in $(GO_MODULES); do \
		echo "== $$m"; \
		(cd $(GO_SERVICES_DIR)/$$m && $(GOLANGCI) run --config $(CURDIR)/.golangci.yml --max-issues-per-linter 0 --max-same-issues 0 ./... || true); \
	done

race: ## go test -race on every module (the unit tier)
	@for m in $(GO_MODULES); do \
		echo "  go test -race $$m"; \
		(cd $(GO_SERVICES_DIR)/$$m && go test -race -short -count=1 ./...) || exit 1; \
	done

verify: lint golangci race ## Everything CI checks, offline
	@echo "verify: ok"


# ============================================================================
# Help
# ============================================================================
.PHONY: help
help: ## List the targets in this Makefile
	@sed -n '/^#/p;/^[^#]/q' $(firstword $(MAKEFILE_LIST)) | sed 's/^# \{0,1\}//'
	@echo "Targets:"
	@grep -hE '^[a-zA-Z0-9][a-zA-Z0-9_.-]*:' $(firstword $(MAKEFILE_LIST)) | grep -v -E '^[A-Za-z_]+ ?[:+?]?=' | cut -d: -f1 | sort -u | column -c 100 | sed 's/^/  /'
