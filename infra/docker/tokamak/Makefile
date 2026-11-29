# Tokamak Docker / Compose Makefile.
#
# Owns the docker-compose lifecycle for the tokamak stack: image builds, up
# /down/restart/logs per profile, reload variants, dev-full overlay, health
# checks, and the compose-based database operations.
#
# Invoke from anywhere via `make -C infra/docker/tokamak <target>` or from
# the repo root via the namespaced `tokamak-*` targets in the root Makefile.
#
# Common targets:
#   make start             - First run: setup, build, infra, migrate, seed, then every service
#   make onboard / doctor  - Provider, pricing, key and smoke test / diagnose (scripts/onboard)
#   make build-all         - Build all images (full + web profiles)
#   make up-full           - Start services (uses COMPOSE_PROFILES from .env)
#   make reload            - Rebuild and recreate all containers
#   make reload-{api,web}
#   make up-{infra,api,web}
#   make down / down-clean - Stop containers (optionally remove volumes)
#   make health-check
#   make dev-full          - Start full stack with host.docker.internal support
#   make db-{reset,migrate,console,backup,restore,dump}
#
# The docs site is built from tokamak-docs (see apps-docs.yml / apps-docs.Dockerfile).

# ============================================================================
# VARIABLES
# ============================================================================

COMPOSE_PROJECT_NAME ?= tokamak
COMPOSE_ENV_FILE     ?= ../../../tokamak-services/.env
export COMPOSE_PROJECT_NAME

COMPOSE          = docker compose --env-file $(COMPOSE_ENV_FILE) -p $(COMPOSE_PROJECT_NAME) -f compose.yml
COMPOSE_DEV_FULL = docker compose --env-file $(COMPOSE_ENV_FILE) -p $(COMPOSE_PROJECT_NAME) -f compose.yml -f compose.dev-full.yml
COMPOSE_PREVIEW  = docker compose --env-file $(COMPOSE_ENV_FILE) -p $(COMPOSE_PROJECT_NAME) -f compose.yml -f compose.preview.yml
# The billing dev override: preview auth + fakestripe + a test-band billing +
# core at AUTHORITY. See compose.billing-dev.yml for what each change is for.
#
# TOKAMAK_COMPOSE_EXTRA_FILES appends more -f files to it; empty by default.
# CI sets it to `-f compose.ci-images.yml` so the billing e2e's mid-suite
# recreates (billing-dev-default, billing-dev-reset) keep running the images the
# build jobs built instead of building billing from source a second time.
TOKAMAK_COMPOSE_EXTRA_FILES ?=
COMPOSE_BILLING_DEV = $(COMPOSE_PREVIEW) -f compose.billing-dev.yml $(TOKAMAK_COMPOSE_EXTRA_FILES)
COMPOSE_BYOK_DEV   = $(COMPOSE_PREVIEW) -f compose.byok-dev.yml
TOKAMAK_API_SERVICES = tokamak-gateway tokamak-core tokamak-auth tokamak-billing

# BuildKit is required for additional_contexts in compose builds.
DOCKER_BUILDKIT          ?= 1
COMPOSE_DOCKER_CLI_BUILD ?= 1
export DOCKER_BUILDKIT COMPOSE_DOCKER_CLI_BUILD

# ============================================================================
# FIRST RUN — start, onboard, doctor (docs/onboarding.md)
# ============================================================================
#
# `start` is the whole bring-up in one target: setup, port/.env preflight, image
# build, infra + migrations + dev seed (up-dev), then every service in the
# profiles. COMPOSE_PROFILES defaults to api,web,admin,demo (the demo upstream is
# a small stub, see demo-upstream.yml); export it to choose your own.
# `onboard` and `doctor` run scripts/onboard/onboard.py against this project.

START_PROFILES = $${COMPOSE_PROFILES:-api,web,admin,demo}
ONBOARD = python3 ../../../scripts/onboard/onboard.py --env-file "$(abspath $(COMPOSE_ENV_FILE))" --project "$(COMPOSE_PROJECT_NAME)"

.PHONY: start onboard doctor

start: ## One command bring-up: setup, preflight, build, migrate, seed, start everything
	@$(MAKE) --no-print-directory -C ../../../tokamak-services setup ENV_FILE=$(abspath $(COMPOSE_ENV_FILE))
	@$(ONBOARD) --doctor --only env,ports || { echo "  Fix the above, then run: make tokamak-start"; exit 1; }
	@echo ""
	@echo "Building images (the first build takes about 10 minutes; later runs reuse the cache)..."
	COMPOSE_PROFILES=$(START_PROFILES) $(COMPOSE) build
	@$(MAKE) --no-print-directory up-dev
	@echo ""
	@echo "Starting every service ($(START_PROFILES))..."
	COMPOSE_PROFILES=$(START_PROFILES) $(COMPOSE) up -d --wait --wait-timeout 300 --remove-orphans
	@echo ""
	@$(ONBOARD) --doctor --only containers,gateway || { echo "  Some services are not healthy: make tokamak-doctor"; exit 1; }
	@echo ""
	@echo "Stack ready. Next: make tokamak-onboard   (interactive; or ARGS=\"--preset demo --yes\")"

onboard: ## Register a provider, price its models, mint an API key and prove one metered request
	@$(ONBOARD) $(ARGS)

doctor: ## Diagnose the stack: containers, .env, ports, login, status, catalog, key (non-zero on failure)
	@$(ONBOARD) --doctor $(ARGS)

# ============================================================================
# BUILD
# ============================================================================

.PHONY: dev-service-token up-dev wait-migrations

.PHONY: build-all build-web build-api

build-all:
	@echo "Building all Docker images..."
	$(COMPOSE) --profile full --profile web build
	@echo "  All images built"

build-web:
	@echo "Building Web Docker image..."
	$(COMPOSE) --profile web build web
	@echo "  Web image built"

build-api:
	@echo "Building API Docker images (gateway + core + auth)..."
	$(COMPOSE) --profile api build $(TOKAMAK_API_SERVICES)
	@echo "  API images built"

# ============================================================================
# LIFECYCLE — INFRASTRUCTURE
# ============================================================================

.PHONY: up-infra down-infra restart-infra logs-infra up-monitoring logs-monitoring

up-infra:
	@echo "Starting infrastructure services..."
	$(COMPOSE) --profile infra up -d
	@echo "  Infra services started"
	@echo "    PostgreSQL: localhost:5432"

down-infra:
	$(COMPOSE) --profile infra down

restart-infra:
	$(COMPOSE) --profile infra restart

logs-infra:
	$(COMPOSE) --profile infra logs -f

up-monitoring:
	@echo "Starting observability stack..."
	$(COMPOSE) --profile monitoring up -d
	@echo "  Grafana:    http://localhost:3002"
	@echo "  Prometheus: http://localhost:9090"
	@echo "  Pyroscope:  http://localhost:4040"
	@echo "  Jaeger:     http://localhost:16686"

logs-monitoring:
	$(COMPOSE) --profile monitoring logs -f prometheus pyroscope grafana jaeger otel-collector

# ============================================================================
# LIFECYCLE — TOKAMAK API
# ============================================================================

.PHONY: up-api down-api logs-api

up-api:
	@echo "Starting Tokamak API (gateway + core + auth)..."
	$(COMPOSE) --profile api up -d
	@echo "  Gateway: http://localhost:8080"
	@echo "  Core:    tokamak-core:8090"
	@echo "  Auth:    tokamak-auth:8092"

down-api:
	$(COMPOSE) --profile api down

logs-api:
	$(COMPOSE) --profile api logs -f $(TOKAMAK_API_SERVICES)

# ============================================================================
# LIFECYCLE — WEB
# ============================================================================

.PHONY: up-web down-web restart-web logs-web

up-web:
	@echo "Starting Web app (infra + web)..."
	$(COMPOSE) --profile infra --profile web up -d
	@echo "  Web: http://localhost:3001"
	@echo "  API: http://localhost:8080"

down-web:
	$(COMPOSE) --profile web down

restart-web:
	$(COMPOSE) --profile web restart

logs-web:
	$(COMPOSE) --profile web logs -f web

# ============================================================================
# LIFECYCLE — FULL STACK
# ============================================================================

.PHONY: up-full down-full restart-full reload reload-api reload-web \
        stop down down-clean logs

dev-service-token: ## Seed the local dev service token (needs api-db up) so provider bootstrap can store keys
	@bash ../../../tokamak-services/scripts/seed-dev-service-token.sh

wait-migrations: ## Block until core's AUTO_MIGRATE has created the schema the seed writes into
	@bash ../../../tokamak-services/scripts/wait-for-migrations.sh

# Ordering matters here. seed-dev-service-token.sh INSERTs into
# tokamak_auth.organizations, which does not exist until a service has run its
# migrations — so seeding before anything boots fails on a genuinely fresh
# database with:
#
#   ERROR:  relation "tokamak_auth.organizations" does not exist
#
# That table lives in the tokamak_auth schema, which is owned by tokamak-auth
# and created by its own boot migrations (always on, not gated by
# AUTO_MIGRATE). tokamak-core owns a different schema (llm_api) and only reads
# tokamak_auth, and its compose depends_on is api-db alone — so starting core
# by itself would never produce the table and the wait below would just time
# out. Start auth too.
#
# Hence: infra -> auth+core (migrate) -> wait -> seed -> recreate auth+core so
# they pick up the seeded organization and service token. The rest of a profile
# (gateway, billing, web) comes from up-full / up-api afterwards.
up-dev: ## Fresh-DB-safe bring-up: infra -> migrate -> seed -> restart auth + core
	@echo "Starting infrastructure (api-db, redis)..."
	$(COMPOSE) up -d --wait api-db redis
	@echo ""
	@echo "Starting tokamak-auth + tokamak-core so their boot migrations create the schemas..."
	$(COMPOSE) --profile api up -d tokamak-auth tokamak-core
	@$(MAKE) --no-print-directory wait-migrations
	@echo ""
	@echo "Seeding the dev service token (core's provider bootstrap needs provider:write)..."
	@$(MAKE) --no-print-directory dev-service-token
	@echo ""
	@echo "Recreating auth + core so they pick up the seeded org and token..."
	$(COMPOSE) --profile api up -d --force-recreate tokamak-auth tokamak-core
	@echo ""
	@$(COMPOSE) ps --status running --format "table {{.Name}}\t{{.State}}\t{{.Ports}}"

# ── Billing dev stack ───────────────────────────────────────────────────────
# Bring your own key on one machine with no provider account: byokstub fakes
# Anthropic and OpenAI, and core sends organization keys to it. Requires the
# provider-key encryption key in .env (`make -C ../../../tokamak-services setup`).
# The org still needs the `byok` feature switched on in the platform console.
.PHONY: up-byok-dev byok-dev-revoke byok-dev-reset

up-byok-dev:
	@echo "Building the API tier + byokstub..."
	$(COMPOSE_BYOK_DEV) --profile api build $(TOKAMAK_API_SERVICES) byokstub
	$(COMPOSE_BYOK_DEV) --profile infra --profile api up -d --wait --remove-orphans
	@echo ""
	@echo "  gateway   http://localhost:$${GATEWAY_HTTP_PORT:-8080}"
	@echo "  byokstub  http://localhost:$${BYOKSTUB_PORT:-9877}   keys sk-ant-test-good… / sk-proj-test-good…"
	@echo "Revoke a key mid-run to watch auto-disable and fallback: make byok-dev-revoke KEY=sk-ant-test-good-1"

byok-dev-revoke:
	@test -n "$(KEY)" || (echo "usage: make byok-dev-revoke KEY=<key>"; exit 1)
	curl -fsS -X POST http://localhost:$${BYOKSTUB_PORT:-9877}/_stub/revoke -d '{"key":"$(KEY)"}'

byok-dev-reset:
	curl -fsS -X POST http://localhost:$${BYOKSTUB_PORT:-9877}/_stub/reset

# The whole money path on one machine with no Stripe account: fakestripe,
# billing on a test-band key pointed at it, core at AUTHORITY, preview auth.
# Requires the three generated secrets in .env (`make -C ../../../tokamak-services setup`).
.PHONY: up-billing-dev down-billing-dev billing-dev-ps billing-dev-logs billing-dev-provision billing-dev-enroll billing-dev-reset billing-dev-default

up-billing-dev:
	@echo "Building the API tier + fakestripe + fakeairwallex..."
	$(COMPOSE_BILLING_DEV) --profile api build $(TOKAMAK_API_SERVICES) fakestripe fakeairwallex
	@echo "Starting infra, fakestripe, fakeairwallex, billing, core, auth, gateway..."
	$(COMPOSE_BILLING_DEV) --profile infra --profile api up -d --wait --remove-orphans
	@echo ""
	@$(COMPOSE_BILLING_DEV) ps --status running --format "table {{.Name}}\t{{.State}}\t{{.Ports}}"
	@echo ""
	@echo "  gateway     http://localhost:$${GATEWAY_HTTP_PORT:-8080}"
	@echo "  billing     http://localhost:$${BILLING_HTTP_PORT:-8093}   (published by the override only)"
	@echo "  fakestripe  http://localhost:$${FAKESTRIPE_PORT:-12111}   (/_control/state, /pay/<session>)"
	@echo "  fakeairwallex http://localhost:$${FAKEAIRWALLEX_PORT:-12112} (/_control/state, /pay/<intent>)"
	@echo ""
	@echo "Core runs at TOKAMAK_BILLING_MODE=$${TOKAMAK_BILLING_MODE_DEV:-AUTHORITY}: an org with NO wallet gets 503 on paid"
	@echo "models until its balance is read once. Run 'make billing-dev-provision' (and 'billing-dev-enroll') next."

# Reads the caller's balance once through the gateway, which provisions the
# wallet (DISABLED) for the preview identity's active org. Needed under
# AUTHORITY before that org can use a paid model.
billing-dev-provision:
	@J=$$(curl -sS -X POST http://localhost:$${GATEWAY_HTTP_PORT:-8080}/auth/preview-login -H 'Content-Type: application/json' | sed -E 's/.*"access_token":"([^"]+)".*/\1/'); \
	curl -sS -i http://localhost:$${GATEWAY_HTTP_PORT:-8080}/v1/billing/credits -H "Authorization: Bearer $$J" | grep -E '^HTTP|X-Tokamak-Organization-Id|^\{'

# Moves one wallet's activation state by hand. There is no ops verb for this
# yet (E1 adds one); the runbook's staged enrolment is SQL today too.
#   make billing-dev-enroll ORG=org_8c21bec057b64e65 STATE=ENFORCED
# STATE ∈ DISABLED | SHADOW | ENFORCED. Bumps the epoch so cached activation
# entries in core are invalidated within TOKAMAK_BILLING_ACTIVATION_LEASE_TTL.
# ORG and STATE are read as SHELL variables ($$ORG), never pasted into the
# recipe as Make text ($(ORG)). Make exports command-line variables to the
# recipe's environment, so the values arrive as data: a crafted ORG containing
# `$(...)` or backticks used to be substituted into the very echo/grep line that
# validated it and ran before the check could refuse it. They then reach psql as
# -v variables and the SQL quotes them with :'org' / :'state', so no part of
# either value is ever interpreted by a shell or by SQL.
billing-dev-enroll:
	@printf '%s' "$${ORG:-}" | grep -Eq '^org_[0-9a-f]{16}$$' || { echo "ORG must be org_<16 hex chars>"; exit 1; }
	@case "$${STATE:-}" in DISABLED|SHADOW|ENFORCED) ;; *) echo "STATE must be DISABLED, SHADOW or ENFORCED"; exit 1;; esac
	MSYS_NO_PATHCONV=1 docker exec "$${COMPOSE_PROJECT_NAME:-tokamak}-api-db-1" psql -U "$${POSTGRES_USER:-tokamak}" -d "$${POSTGRES_DB:-tokamak}" -v ON_ERROR_STOP=1 \
	  -v org="$$ORG" -v state="$$STATE" \
	  -c "UPDATE $${TOKAMAK_BILLING_DB_SCHEMA:-tokamak_billing}.wallets SET activation_state=:'state', activation_epoch=activation_epoch+1, activation_effective_at=now(), updated_at=now() WHERE org_public_id=:'org' RETURNING org_public_id, activation_state, activation_epoch;"

# Registers the usagestub container as a priced provider (idempotent) so a
# paid model exists for the 402 -> top-up -> 200 e2e. Prints the model's public
# id as TEST_BILLING_PAID_MODEL=... on its last line.
billing-dev-seed-provider:
	@GW=http://localhost:$${GATEWAY_HTTP_PORT:-8080} USAGESTUB_URL=http://usagestub:9876/v1 \
	  bash ../../../tokamak-services/scripts/dev/seed-usagestub-provider.sh

# Drops the billing schema so absolute-figure walks (payment-flows.sh) start
# from zero. Billing re-migrates on boot. Touches ONLY tokamak_billing.
billing-dev-reset:
	MSYS_NO_PATHCONV=1 docker exec $(COMPOSE_PROJECT_NAME)-api-db-1 psql -U $${POSTGRES_USER:-tokamak} -d $${POSTGRES_DB:-tokamak} -v ON_ERROR_STOP=1 \
	  -c "DROP SCHEMA IF EXISTS $${TOKAMAK_BILLING_DB_SCHEMA:-tokamak_billing} CASCADE;"
	$(COMPOSE_BILLING_DEV) --profile api up -d --force-recreate --wait tokamak-billing fakestripe fakeairwallex
	@echo "  billing schema reset; fakestripe and fakeairwallex state cleared"

# Recreates billing with another DEFAULT payment provider (MP-5: the default is
# configuration, never inferred). The e2e provider matrix uses it to run the
# Airwallex half:  make billing-dev-default PROVIDER=airwallex   (then =stripe).
# Existing rows keep routing to the provider that created them (MP-4).
billing-dev-default:
	@case "$${PROVIDER:-}" in stripe|airwallex) ;; *) echo "PROVIDER must be stripe or airwallex"; exit 1;; esac
	TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER="$$PROVIDER" $(COMPOSE_BILLING_DEV) --profile api up -d --force-recreate --wait tokamak-billing
	@echo "  billing default payment provider is now $$PROVIDER"

billing-dev-ps:
	@$(COMPOSE_BILLING_DEV) ps --format "table {{.Name}}\t{{.State}}\t{{.Ports}}"

billing-dev-logs:
	$(COMPOSE_BILLING_DEV) logs -f tokamak-billing fakestripe fakeairwallex

down-billing-dev:
	$(COMPOSE_BILLING_DEV) down --remove-orphans

up-full:
	@echo "Starting services (profiles from $(COMPOSE_ENV_FILE))..."
	$(COMPOSE) up -d --remove-orphans
	@echo "  Services started"
	@echo ""
	@$(COMPOSE) ps --status running --format "table {{.Name}}\t{{.State}}\t{{.Ports}}"
	@echo ""
	@echo "Endpoints (when profile is enabled):"
	@echo "  Tokamak API: http://localhost:8080"
	@echo "  Web App:   http://localhost:3001"

reload:
	@echo "Rebuilding and restarting all services..."
	$(COMPOSE) up -d --build --remove-orphans
	@echo "  Services rebuilt and restarted"
	@$(COMPOSE) ps --status running --format "table {{.Name}}\t{{.State}}\t{{.Ports}}"

reload-api:
	@echo "Rebuilding API (gateway + core + auth)..."
	$(COMPOSE) --profile api up -d --build $(TOKAMAK_API_SERVICES)
	@echo "  API reloaded: http://localhost:8080"

reload-web:
	@echo "Rebuilding web..."
	$(COMPOSE) --profile web up -d --build web
	@echo "  Web reloaded: http://localhost:3001"

down-full:
	COMPOSE_PROFILES='*' $(COMPOSE) down

restart-full:
	$(COMPOSE) restart

stop:
	@echo "Stopping services (containers preserved)..."
	COMPOSE_PROFILES='*' $(COMPOSE) stop
	@echo "  Stopped. To restart: make up-full"

down:
	@echo "Stopping and removing containers (volumes preserved)..."
	COMPOSE_PROFILES='*' $(COMPOSE) down
	@echo "  Down. To wipe volumes too: make down-clean"

down-clean:
	@echo "Stopping and removing containers AND volumes..."
	COMPOSE_PROFILES='*' $(COMPOSE) down -v --remove-orphans
	@echo "  Full cleanup done"

logs:
	$(COMPOSE) logs -f

# ============================================================================
# INDIVIDUAL SERVICE CONTROL
# ============================================================================

.PHONY: restart-api restart-postgres

restart-api:
	@echo "Restarting API (gateway + core + auth)..."
	$(COMPOSE) restart $(TOKAMAK_API_SERVICES)
ifeq ($(OS),Windows_NT)
	@powershell -Command "Start-Sleep -Seconds 3"
else
	@sleep 3
endif
	@echo "  API restarted"

restart-postgres:
	$(COMPOSE) restart api-db

# ============================================================================
# DATABASE (via compose exec)
# ============================================================================

.PHONY: db-reset db-migrate db-console db-backup db-restore db-dump

db-reset:
	@echo "WARNING: This deletes all database data!"
	$(COMPOSE) stop api-db
	$(COMPOSE) rm -f api-db
ifeq ($(OS),Windows_NT)
	@docker volume rm $(COMPOSE_PROJECT_NAME)_api-db-data 2>nul || echo Volume removed or didn't exist
else
	@docker volume rm $(COMPOSE_PROJECT_NAME)_api-db-data 2>/dev/null || echo "Volume removed or didn't exist"
endif
	@echo "  DB reset complete. Run 'make up-api' to restart."

db-migrate:
	@echo "Running database migrations (core owns schema; AUTO_MIGRATE runs on boot)..."
	$(COMPOSE) restart tokamak-core
	@echo "  Migrations complete (core restarted; check make logs-api)"

db-console:
	@echo "Opening database console..."
	$(COMPOSE) exec api-db sh -lc 'psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'

db-backup:
	@echo "Backing up database..."
	@mkdir -p ../../../tokamak-services/backups
	@$(COMPOSE) exec -T api-db sh -lc 'pg_dump -U "$$POSTGRES_USER" "$$POSTGRES_DB"' > ../../../tokamak-services/backups/db_backup_$$(date +%Y%m%d_%H%M%S).sql
	@echo "  Backup saved to tokamak-services/backups/"

db-restore:
	@if [ -z "$(FILE)" ]; then \
		echo "FILE variable required. Usage: make db-restore FILE=path/to/backup.sql"; \
		exit 1; \
	fi
	@echo "Restoring database from $(FILE)..."
	@cat $(FILE) | $(COMPOSE) exec -T api-db sh -lc 'psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"'
	@echo "  Restored"

db-dump:
	@$(COMPOSE) exec api-db sh -lc 'pg_dump -U "$$POSTGRES_USER" -d "$$POSTGRES_DB" --schema-only'

# ============================================================================
# DEV-FULL (host.docker.internal overlay)
# ============================================================================

.PHONY: dev-full dev-full-stop dev-full-down

dev-full:
	@echo "Starting dev-full stack (host.docker.internal support)..."
	$(COMPOSE_DEV_FULL) --profile full up -d
	@echo ""
	@echo "  Dev-full started"
	@echo "    PostgreSQL: localhost:5432"
	@echo "    Gateway:    http://localhost:8080"
	@echo "    Core:       tokamak-core:8090"
	@echo "    Auth:       tokamak-auth:8092"
	@echo ""
	@echo "  To run a service on host, stop its container then:"
	@echo "    cd tokamak-services/services/core && go run ./cmd/core"
	@echo "    cd tokamak-services/services/gateway && go run ./cmd/gateway"
	@echo "    cd tokamak-services/services/auth && go run ./cmd/auth"

dev-full-stop:
	$(COMPOSE_DEV_FULL) --profile full stop

dev-full-down:
	$(COMPOSE_DEV_FULL) --profile full down

# ============================================================================
# PREVIEW MODE (local sandbox login — no Keycloak/OAuth)
# ============================================================================
#
# Brings up infra + API + web with PREVIEW_AUTH_MODE=local forced on (via
# compose.preview.yml), so the web SPA auto-bootstraps a session as the
# preview user (preview@tokamak.local) with no real identity provider. Rebuilds
# images first so the latest gateway/auth fixes are present, then verifies
# the flow end-to-end.

.PHONY: start-preview verify-preview logs-preview stop-preview down-preview

start-preview:
	@echo "Starting Tokamak in PREVIEW mode (local sandbox login)..."
	$(COMPOSE_PREVIEW) --profile infra --profile api --profile web up -d --build --remove-orphans
	@echo "  Containers up; waiting for the gateway..."
	@$(MAKE) wait-api
	@$(MAKE) verify-preview
	@echo ""
	@echo "  Preview mode ready:"
	@echo "    Web:     http://localhost:3001   (auto-logs-in as preview@tokamak.local)"
	@echo "    Gateway: http://localhost:8080"
	@echo "  Tail logs: make logs-preview   Stop: make down-preview"

# Verify the preview-login flow the browser actually exercises:
#   1. core advertises auth_mode "preview_local" on /v1/auth-config
#   2. auth mints a token on POST /auth/preview-login
#   3. the gateway returns credentialed CORS headers (reflected Origin +
#      Allow-Credentials) so the browser fetch from :3001 isn't blocked
verify-preview:
ifeq ($(OS),Windows_NT)
	@powershell -NoProfile -ExecutionPolicy Bypass -File scripts/verify-preview.ps1
else
	@bash -c 'set -euo pipefail; \
		echo "Verifying preview-mode flow..."; \
		cfg=$$(curl -sf http://localhost:8080/v1/auth-config) || { echo "  FAIL /v1/auth-config unreachable"; exit 1; }; \
		echo "$$cfg" | grep -q "\"auth_mode\":\"preview_local\"" || { echo "  FAIL auth_mode is not preview_local: $$cfg"; exit 1; }; \
		echo "  OK  /v1/auth-config -> auth_mode preview_local"; \
		resp=$$(curl -sf -i -X POST -H "Origin: http://localhost:3001" http://localhost:8080/auth/preview-login) || { echo "  FAIL /auth/preview-login request failed"; exit 1; }; \
		echo "$$resp" | grep -q "access_token" || { echo "  FAIL preview-login returned no access_token: $$resp"; exit 1; }; \
		echo "  OK  /auth/preview-login -> access_token issued"; \
		echo "$$resp" | grep -qi "^Access-Control-Allow-Credentials: true" || { echo "  FAIL missing Access-Control-Allow-Credentials: true (browser would block)"; exit 1; }; \
		echo "$$resp" | grep -qi "^Access-Control-Allow-Origin: http://localhost:3001" || { echo "  FAIL Origin not reflected for credentialed CORS"; exit 1; }; \
		echo "  OK  gateway CORS reflects Origin + allows credentials"; \
		echo "  Preview-mode login verified."'
endif

logs-preview:
	$(COMPOSE_PREVIEW) logs -f $(TOKAMAK_API_SERVICES) web

stop-preview:
	$(COMPOSE_PREVIEW) --profile infra --profile api --profile web stop

down-preview:
	$(COMPOSE_PREVIEW) --profile infra --profile api --profile web down

# ============================================================================
# HEALTH CHECKS
# ============================================================================

.PHONY: health-check health-api health-infra wait-api

wait-api:
ifeq ($(OS),Windows_NT)
	@powershell -Command '$$max=30; $$ok=$$false; for ($$i=1; $$i -le $$max; $$i++) { try { Invoke-WebRequest -Uri http://localhost:8080/healthz -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop | Out-Null; Write-Host "Gateway ready"; $$ok=$$true; break } catch {}; Write-Host ("Waiting... {0}/{1}" -f $$i, $$max); Start-Sleep -Seconds 2 } ; if (-not $$ok) { Write-Host "ERROR Gateway not ready"; exit 1 }'
else
	@bash -c 'set -e; max=30; for i in $$(seq 1 $$max); do if curl -sf http://localhost:$${GATEWAY_HTTP_PORT:-8080}/healthz >/dev/null; then echo "Gateway ready"; exit 0; fi; echo "Waiting... $$i/$$max"; sleep 2; done; echo "ERROR Gateway not ready"; exit 1'
endif

health-check:
ifeq ($(OS),Windows_NT)
	@echo ============================================
	@echo Checking All Services Health Status
	@echo ============================================
	@echo [Infrastructure Services]
	@powershell -Command "try { $$null = docker compose -p $(COMPOSE_PROJECT_NAME) -f compose.yml exec -T api-db pg_isready -U tokamak -d tokamak 2>&1 | Out-Null; if ($$LASTEXITCODE -eq 0) { Write-Host '  PostgreSQL: healthy' } else { Write-Host '  PostgreSQL: unhealthy' } } catch { Write-Host '  PostgreSQL: unhealthy' }"
	@echo.
	@echo [Core Services]
	@powershell -Command "try { $$null = Invoke-WebRequest -Uri http://localhost:8080/healthz -UseBasicParsing -TimeoutSec 2 -ErrorAction Stop; Write-Host '  Gateway:    healthy' } catch { Write-Host '  Gateway:    unhealthy' }"
	@echo.
	@echo ============================================
else
	@echo "Checking services (containers and gateway; make doctor for the full diagnosis)..."
	@$(ONBOARD) --doctor --only containers,gateway
endif

health-infra:
ifeq ($(OS),Windows_NT)
	@powershell -Command "try { $$null = docker compose -p $(COMPOSE_PROJECT_NAME) -f compose.yml exec -T api-db pg_isready -U tokamak -d tokamak 2>&1 | Out-Null; if ($$LASTEXITCODE -eq 0) { Write-Host '  PostgreSQL: healthy' } else { Write-Host '  PostgreSQL: unhealthy' } } catch { Write-Host '  PostgreSQL: unhealthy' }"
else
	@$(COMPOSE) exec -T api-db sh -lc 'pg_isready -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"' >/dev/null 2>&1 && echo "  PostgreSQL: healthy" || echo "  PostgreSQL: unhealthy"
endif

health-api:
ifeq ($(OS),Windows_NT)
	@powershell -Command "try { Invoke-WebRequest -Uri http://localhost:8080/healthz -UseBasicParsing | Select-Object -ExpandProperty Content | ConvertFrom-Json | ConvertTo-Json } catch { Write-Host 'ERROR Tokamak gateway not responding' }"
else
	@curl -sf http://localhost:$${GATEWAY_HTTP_PORT:-8080}/healthz | jq || echo "Tokamak gateway not responding"
endif


# ============================================================================
# Help
# ============================================================================
.PHONY: help
help: ## List the targets in this Makefile
	@sed -n '/^#/p;/^[^#]/q' $(firstword $(MAKEFILE_LIST)) | sed 's/^# \{0,1\}//'
	@echo "Targets:"
	@grep -hE '^[a-zA-Z0-9][a-zA-Z0-9_.-]*:' $(firstword $(MAKEFILE_LIST)) | grep -v -E '^[A-Za-z_]+ ?[:+?]?=' | cut -d: -f1 | sort -u | column -c 100 | sed 's/^/  /'
