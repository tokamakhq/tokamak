# Tokamak — root convenience Makefile.
#
# Thin delegator to the per-area Makefiles. The `tokamak-*` target names are
# kept from the source monorepo so existing muscle-memory / docs keep working.
#
#   make -C tokamak-services <target>      # Go backend (build/test/swagger/setup)
#   make -C infra/docker/tokamak <target>  # Docker Compose lifecycle
#   make -C tokamak-cli <target>           # Rust CLI

TOKAMAK_SERVICE_DIR := tokamak-services
TOKAMAK_DOCKER_DIR  := infra/docker/tokamak
TOKAMAK_CLI_DIR     := tokamak-cli

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@echo "Tokamak — common targets:"
	@grep -hE '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) \
		| sort | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-24s\033[0m %s\n", $$1, $$2}'
	@echo ""
	@echo "For the full per-area target list:"
	@echo "  make -C $(TOKAMAK_SERVICE_DIR) help"
	@echo "  make -C $(TOKAMAK_DOCKER_DIR) help"
	@echo "  make -C $(TOKAMAK_CLI_DIR) help"

# ============================================================================
# Workspace (pnpm) — web + docs + @tokamak/ui
# ============================================================================
.PHONY: install web-dev web-build docs-dev docs-build

install: ## Install JS workspace deps (web, docs, @tokamak/ui) and regenerate the lockfile
	pnpm install

web-dev: ## Run the web app (Vite) in dev mode
	pnpm --filter @tokamak/web dev

web-build: ## Production build of the web app
	pnpm --filter @tokamak/web build

docs-dev: ## Run the docs site (Next.js/Fumadocs) in dev mode
	pnpm --filter @tokamak/docs dev

docs-build: ## Static export of the docs site
	BUILD_MODE=export pnpm --filter @tokamak/docs build

# ============================================================================
# TOKAMAK — setup / lifecycle (delegates to infra/docker/tokamak)
# ============================================================================
.PHONY: tokamak-start tokamak-onboard tokamak-doctor tokamak-quickstart tokamak-setup tokamak-up tokamak-up-full tokamak-down tokamak-down-clean \
        tokamak-stop tokamak-reload tokamak-reload-api tokamak-reload-web \
        tokamak-health tokamak-logs tokamak-monitoring tokamak-dev-service-token tokamak-up-dev \
        tokamak-start-preview tokamak-logs-preview tokamak-stop-preview tokamak-down-preview

tokamak-start: ## First run: setup, preflight, build, migrate, seed, start the whole stack (docs/onboarding.md)
	@$(MAKE) --no-print-directory -C $(TOKAMAK_DOCKER_DIR) start

tokamak-onboard: ## After start: provider + pricing + API key + smoke test (ARGS="--preset demo --yes")
	@$(MAKE) --no-print-directory -C $(TOKAMAK_DOCKER_DIR) onboard

tokamak-doctor: ## Diagnose the stack with the fix for each failure (non-zero exit on failure)
	@$(MAKE) --no-print-directory -C $(TOKAMAK_DOCKER_DIR) doctor

tokamak-quickstart: tokamak-setup tokamak-up ## Setup + start full stack

tokamak-setup: ## Generate tokamak-services/.env and scaffold dirs
	$(MAKE) -C $(TOKAMAK_SERVICE_DIR) setup

tokamak-up tokamak-up-full: ## Start services using COMPOSE_PROFILES from .env
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) up-full

tokamak-dev-service-token: ## Seed the local dev service token for provider bootstrap
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) dev-service-token

tokamak-up-dev: ## Fresh-DB-safe bring-up (infra -> seed dev service token -> all services)
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) up-dev

tokamak-start-preview: ## Build + start the stack in preview-login mode and verify it
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) start-preview

tokamak-logs-preview: ## Tail preview-mode API + web logs
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) logs-preview

tokamak-stop-preview: ## Stop preview-mode services, preserve containers
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) stop-preview

tokamak-down-preview: ## Stop and remove preview-mode containers
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) down-preview

tokamak-down: ## Stop and remove containers (keep volumes)
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) down

tokamak-down-clean: ## Stop, remove containers AND volumes
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) down-clean

tokamak-stop: ## Stop services, preserve containers
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) stop

tokamak-reload: ## Rebuild all images and recreate containers
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) reload

tokamak-reload-api:
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) reload-api

tokamak-reload-web:
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) reload-web

tokamak-health: ## Check service health
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) health-check

tokamak-logs: ## Tail all container logs
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) logs

tokamak-monitoring: ## Start Grafana, Prometheus, Pyroscope, Jaeger, and OTel collector
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) up-monitoring

# ============================================================================
# TOKAMAK — build
# ============================================================================
.PHONY: tokamak-build tokamak-build-all tokamak-swagger tokamak-cli-build tokamak-cli-build-all

tokamak-build: ## Build Tokamak gateway/core/auth binaries
	$(MAKE) -C $(TOKAMAK_SERVICE_DIR) build

tokamak-build-all: ## Build all Docker images (full + web profiles)
	$(MAKE) -C $(TOKAMAK_DOCKER_DIR) build-all

tokamak-swagger: ## Regenerate OpenAPI / Swagger docs
	$(MAKE) -C $(TOKAMAK_SERVICE_DIR) swagger

tokamak-cli-build: ## Build Tokamak CLI for the host platform
	$(MAKE) -C $(TOKAMAK_CLI_DIR) build

tokamak-cli-build-all: ## Build Tokamak CLI for every target the host toolchain can reach
	$(MAKE) -C $(TOKAMAK_CLI_DIR) build-all

# ============================================================================
# TOKAMAK — tests
# ============================================================================
.PHONY: tokamak-test

tokamak-test: ## Run the Go service test suites
	$(MAKE) -C $(TOKAMAK_SERVICE_DIR) test

