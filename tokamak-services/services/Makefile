.PHONY: workspace
# `make workspace` (re)creates services/go.work with every peer
# modules so IDEs and `go vet ./...` from this directory work. The file
# is gitignored at the repo root, so each developer regenerates it
# locally — running this target after a fresh checkout or after the
# module set changes is enough.
workspace:
	@rm -f go.work go.work.sum
	@go work init ./contract ./tools ./gateway ./auth ./billing ./core
	@echo " services/go.work generated (contract/tools/gateway/auth/billing/core)"

SWAG_VERSION ?= v1.8.12
# swag type-checks with the Go it runs on; pin it to the services' toolchain.
SWAG_GOTOOLCHAIN ?= $(shell awk '/^toolchain/ {print $$2}' core/go.mod)

.PHONY: doc
# Mirrors the root Makefile's `swagger` target — keep the --dir set and
# SWAG_VERSION in sync. `go run @<version>` pins the binary so this
# target produces byte-identical output regardless of what swag (if
# any) is on the caller's PATH. Without the explicit --dir, swag scans
# only ./ from the module root and fails ParseComment on
# responses.ErrorResponse because the relevant packages aren't loaded.
doc:
	@cd core && GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/swaggo/swag/cmd/swag@$(SWAG_VERSION) init \
		--dir ../gateway/cmd/gateway,./internal/bootstrap/httpserver,./internal/handlers,./internal/requests,./internal/responses \
		--generalInfo main.go \
		--output ./swagger \
		--parseDependency \
		--parseInternal

.PHONY: wire
# wire regenerates every wire.Build in core/internal/bootstrap/runtime/.
# CreateGatewayApp, CreateCoreApp, CreateApplication, and
# CreateDataInitializer all live there — cmd/gateway and cmd/core
# call them via the shared runtime.Run entry point.
wire:
	@cd core && GOTOOLCHAIN=$(SWAG_GOTOOLCHAIN) go run github.com/google/wire/cmd/wire@v0.7.0 ./internal/bootstrap/runtime

.PHONY: gormgen
gormgen:
	@echo "Generating GORM gen code..."
	@cd core && go run cmd/gormgen/gormgen.go

.PHONY: setup
setup:
	@$(MAKE) doc
	@$(MAKE) wire

.PHONY: build
build:
	@cd contract && go build ./...
	@cd tools && go build ./...
	@cd gateway && go build ./...
	@cd auth && go build ./...
	@cd billing && go build ./...
	@cd core && go build ./...
	@cd core && go build ./cmd/core

.PHONY: test
test:
	@cd contract && go test -count=1 -short ./...
	@cd gateway && go test -count=1 -short ./...
	@cd auth && go test -count=1 -short ./...
	@cd billing && go test -count=1 -short ./...
	@cd core && go test -count=1 -short ./...

.PHONY: migrate-auth migrate-billing backfill-auth migrate-services
migrate-auth:
	@cd auth && $(MAKE) migrate

migrate-billing:
	@cd billing && $(MAKE) migrate

backfill-auth:
	@cd auth && $(MAKE) backfill

migrate-services: migrate-auth migrate-billing
