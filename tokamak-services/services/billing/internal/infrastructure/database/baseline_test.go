package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
)

// TestFreshInstallAppliesTheBaselineOnce pins the fresh-install contract of the
// squashed baseline: a clean schema is migrated by RunMigrations alone, the
// ledger records the baseline, the launch fee schedule is seeded, readiness
// passes, and a second run is a no-op that neither fails nor re-seeds.
func TestFreshInstallAppliesTheBaselineOnce(t *testing.T) {
	db, schema, quoted := openMigrationTestDB(t)
	dsn := os.Getenv(testDBEnv)
	ctx := context.Background()

	versions := queryStrings(t, db, fmt.Sprintf(`SELECT version FROM %s.schema_migrations ORDER BY version`, quoted))
	if len(versions) != len(migrationFiles(t, ".up.sql")) || versions[0] != "000001_baseline.up.sql" {
		t.Fatalf("recorded versions = %v, want every embedded up file starting with the baseline", versions)
	}

	if err := CheckReady(ctx, Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("a freshly migrated schema must be ready: %v", err)
	}

	// The one seed a fresh install needs: without a fee schedule no deposit can
	// be quoted.
	var n int
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT count(*) FROM %s.fee_schedules WHERE fee_schedule_id = 'launch-usd-v1' AND currency = 'USD' AND effective_to IS NULL`,
		quoted)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("launch fee schedule rows = %d, want 1", n)
	}

	// Every other table starts empty.
	for _, table := range []string{"wallets", "credit_grants", "ledger_effects", "deposits", "refund_orders", "payment_methods"} {
		if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %s.%s`, quoted, table)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("%s has %d rows on a fresh install", table, n)
		}
	}

	if err := RunMigrations(ctx, Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("second run must be a no-op: %v", err)
	}
	if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %s.fee_schedules`, quoted)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("fee_schedules rows after a second run = %d, want 1", n)
	}
}

// TestBaselineDownRemovesEveryObject runs the baseline's down file and asserts
// the schema holds nothing but the runner-owned schema_migrations ledger, then
// that the baseline applies cleanly again.
func TestBaselineDownRemovesEveryObject(t *testing.T) {
	db, schema, quoted := openMigrationTestDB(t)

	if err := applyMigrationFile(t, db, quoted, "000001_baseline.down.sql"); err != nil {
		t.Fatalf("apply baseline down: %v", err)
	}
	left := queryStrings(t, db, `
SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = $1 AND c.relname NOT IN ('schema_migrations', 'schema_migrations_pkey')
ORDER BY 1`, schema)
	if len(left) != 0 {
		t.Fatalf("baseline down left relations behind: %v", left)
	}
	if fns := schemaFunctions(t, db, schema); len(fns) != 0 {
		t.Fatalf("baseline down left functions behind: %v", fns)
	}

	if _, err := db.Exec(fmt.Sprintf(`DELETE FROM %s.schema_migrations`, quoted)); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(context.Background(), Config{DSN: os.Getenv(testDBEnv), Schema: schema}); err != nil {
		t.Fatalf("re-apply the baseline after down: %v", err)
	}
	if !relationExists(t, db, schema, "wallets") {
		t.Fatal("wallets missing after re-applying the baseline")
	}
}

// queryStrings runs a single-column text query and returns every row.
func queryStrings(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
