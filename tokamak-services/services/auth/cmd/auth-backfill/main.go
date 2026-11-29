package main

import (
	"context"
	"fmt"
	"os"
	"time"

	authdatabase "tokamak/auth/internal/infrastructure/database"
	"tokamak/contract/serviceruntime"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	cfg := authdatabase.BackfillConfig{
		DSN:          serviceruntime.Env("TOKAMAK_AUTH_DB_DSN", serviceruntime.Env("DB_POSTGRESQL_WRITE_DSN", "")),
		SourceSchema: serviceruntime.Env("TOKAMAK_AUTH_BACKFILL_SOURCE_SCHEMA", "llm_api"),
		TargetSchema: serviceruntime.Env("TOKAMAK_AUTH_DB_SCHEMA", "tokamak_auth"),
	}
	if err := authdatabase.BackfillFromCore(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tokamak-auth backfill:", err)
		os.Exit(1)
	}
}
