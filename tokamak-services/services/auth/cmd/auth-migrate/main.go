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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cfg := authdatabase.Config{
		DSN:    serviceruntime.Env("TOKAMAK_AUTH_DB_DSN", serviceruntime.Env("DB_POSTGRESQL_WRITE_DSN", "")),
		Schema: serviceruntime.Env("TOKAMAK_AUTH_DB_SCHEMA", "tokamak_auth"),
	}
	if err := authdatabase.RunMigrations(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "tokamak-auth migrate:", err)
		os.Exit(1)
	}
}
