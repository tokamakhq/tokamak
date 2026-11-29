.PHONY: build test test-db run migrate

build:
	@go build ./...

test:
	@go test -count=1 -short ./...

# The DB-backed suite: the migration up/down/up drill, the ADR-0003 worked
# examples, the authorization protocol against real rows, and the concurrency
# property test. Every one of them SKIPS without the DSN, so `make test` above
# needs no infrastructure — but none of them is optional before a money change
# ships, because the invariants they check are re-derived from rows and cannot be
# asserted in-process.
#
#   make test-db TOKAMAK_BILLING_TEST_DB_DSN=postgres://...
test-db:
	@test -n "$(TOKAMAK_BILLING_TEST_DB_DSN)" || { \
		echo "set TOKAMAK_BILLING_TEST_DB_DSN to a throwaway Postgres (tests create and drop their own schemas)"; \
		exit 1; }
	@TOKAMAK_BILLING_TEST_DB_DSN="$(TOKAMAK_BILLING_TEST_DB_DSN)" go test -count=1 -timeout 600s ./...

run:
	@go run ./cmd/billing

migrate:
	@go run ./cmd/billing-migrate
