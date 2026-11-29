.PHONY: build test run migrate backfill

build:
	@go build ./...

test:
	@go test -count=1 -short ./...

run:
	@go run ./cmd/auth

migrate:
	@go run ./cmd/auth-migrate

backfill:
	@go run ./cmd/auth-backfill
