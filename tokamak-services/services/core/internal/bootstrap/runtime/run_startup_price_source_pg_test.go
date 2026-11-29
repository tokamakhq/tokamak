package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/infra/database"
)

// runStartupChild marks the child process TestRunRefusesAnInvalidPriceSourceBeforeOpeningTheDatabasePostgres
// starts: it runs Run itself, which ends the process.
const runStartupChild = "TOKAMAK_TEST_RUN_STARTUP_CHILD"

// TestRunRefusesAnInvalidPriceSourceBeforeOpeningTheDatabasePostgres is
// It exercises Run's own startup path, not the
// helper. A child process (this test binary again) calls Run with
// PRICE_SOURCE=offerings, CATALOG_SYNC_MODE=legacy and AUTO_MIGRATE on a
// fresh schema. Run must refuse the configuration at its data initializer
// step, before the initializer is built: the process exits with the
// "create data initializer" error naming CATALOG_SYNC_MODE=inbox, and the
// schema does not exist. Were Run to build the initializer first, the
// constructor would open the database and migrate the schema, and the
// refusal would come later, from Install ("install data").
func TestRunRefusesAnInvalidPriceSourceBeforeOpeningTheDatabasePostgres(t *testing.T) {
	if os.Getenv(runStartupChild) == "1" {
		Run(ModeCore)
		t.Fatal("Run returned; it should have exited on the refused configuration")
		return
	}
	base := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if base == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	probe, err := database.Connect(database.Config{DatabaseURL: base, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, err := probe.DB(); err == nil {
			_ = raw.Close()
		}
	})
	schema := "run_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() { probe.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)) })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunRefusesAnInvalidPriceSourceBeforeOpeningTheDatabasePostgres$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		runStartupChild+"=1",
		"TOKAMAK_RUN_MODE=",
		"DB_POSTGRESQL_WRITE_DSN="+base,
		"TOKAMAK_CORE_DB_SCHEMA="+schema,
		"AUTO_MIGRATE=true",
		"PRICE_SOURCE=offerings",
		"CATALOG_SYNC_MODE=legacy",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "Run did not exit in time:\n%s", out)
	require.Error(t, err, "Run must exit non-zero:\n%s", out)
	require.Contains(t, string(out), "create data initializer", "refused at Run's initializer step:\n%s", out)
	require.Contains(t, string(out), "CATALOG_SYNC_MODE=inbox", "%s", out)
	var n int
	require.NoError(t, probe.Raw(`SELECT count(*) FROM information_schema.schemata WHERE schema_name = ?`, schema).Scan(&n).Error)
	require.Zero(t, n, "the database was not migrated: no schema was created")
}
