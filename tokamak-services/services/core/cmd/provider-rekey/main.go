// Command provider-rekey is an operator-only offline job, never a startup hook.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"tokamak/core/internal/infra/providerrekey"
)

func main() {
	apply := flag.Bool("apply", false, "commit verified changes; default is read-only")
	rollback := flag.Bool("rollback", false, "re-encrypt with the previous key")
	allowLegacy := flag.Bool("allow-legacy-rollback-key", false, "explicitly allow a historical short rollback target; requires --rollback")
	schema := flag.String("schema", "llm_api", "core database schema")
	flag.Parse()
	dsn := os.Getenv("TOKAMAK_CORE_DB_DSN")
	current, previous := os.Getenv("TOKAMAK_CORE_MODEL_PROVIDER_SECRET"), os.Getenv("TOKAMAK_CORE_MODEL_PROVIDER_SECRET_PREVIOUS")
	current, previous, keyErr := selectKeys(current, previous, *rollback, *allowLegacy)
	if dsn == "" || keyErr != nil {
		fmt.Fprintln(os.Stderr, "explicit database and valid current/previous keys are required")
		if keyErr != nil {
			fmt.Fprintln(os.Stderr, keyErr)
		}
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "could not connect to rekey database (details suppressed)")
		os.Exit(1)
	}
	defer conn.Close(context.Background())
	count, err := providerrekey.Run(ctx, conn, *schema, current, previous, *apply)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("verified_records=%d applied=%t\n", count, *apply)
}

func selectKeys(current, previous string, rollback, allowLegacy bool) (string, string, error) {
	if current == "" || previous == "" {
		return "", "", errors.New("both encryption keys must be non-empty")
	}
	if allowLegacy && !rollback {
		return "", "", errors.New("legacy target exception requires rollback mode")
	}
	if rollback {
		current, previous = previous, current
	}
	// Validate the effective write key after selecting the operation direction.
	if len(current) < 32 && (!rollback || !allowLegacy) {
		return "", "", errors.New("effective write key must be 32+ bytes; historical short rollback needs --allow-legacy-rollback-key")
	}
	return current, previous, nil
}
