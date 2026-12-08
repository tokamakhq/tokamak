package database

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"tokamak/auth/migrations"
)

const (
	baselineUp   = "000001_baseline.up.sql"
	baselineDown = "000001_baseline.down.sql"
	// localCredentialsUp/Down is the first forward migration (Tokamak Lite's
	// local password directory). It adds three tables: local_credentials,
	// local_bootstrap and local_install.
	localCredentialsUp   = "000002_local_credentials.up.sql"
	localCredentialsDown = "000002_local_credentials.down.sql"
	baselineTables       = 39
	googleLinksUp        = "000003_google_signin_links.up.sql"
	googleLinksDown      = "000003_google_signin_links.down.sql"
	allMigrationTables   = baselineTables + 4
)

// openMigrationTestDB provisions a throwaway schema, runs the real auth
// migrations into it, and returns the handle plus the schema name and its
// quoted form. Skipped when TOKAMAK_AUTH_TEST_DB_DSN is unset, so
// `go test ./...` needs no infrastructure.
func openMigrationTestDB(t *testing.T) (*sql.DB, string, string) {
	t.Helper()
	db, schema, quoted := openEmptySchema(t)
	if err := RunMigrations(context.Background(), Config{DSN: os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN"), Schema: schema}); err != nil {
		t.Fatalf("run auth migrations into %s: %v", schema, err)
	}
	return db, schema, quoted
}

// openEmptySchema returns a handle and the name of a schema that does not
// exist yet; it is dropped at the end of the test.
func openEmptySchema(t *testing.T) (*sql.DB, string, string) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed migration test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate schema suffix: %v", err)
	}
	schema := "auth_mig_" + hex.EncodeToString(raw)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)); err != nil {
			t.Logf("cleanup: drop schema %s: %v", schema, err)
		}
		_ = db.Close()
	})
	return db, schema, `"` + schema + `"`
}

// applyMigrationFile runs one migration file with {{SCHEMA}} substituted the
// way the runner does, inside the caller's single statement batch.
func applyMigrationFile(t *testing.T, db *sql.DB, quotedSchema, name string) error {
	t.Helper()
	body, err := migrations.FS.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	_, err = db.ExecContext(context.Background(), strings.ReplaceAll(string(body), "{{SCHEMA}}", quotedSchema))
	return err
}

func TestAuthMigrationsUseOrganizationID(t *testing.T) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		body, err := migrations.FS.ReadFile(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), "tenant_id") {
			t.Fatalf("%s must use organization_id, not tenant_id", entry.Name())
		}
	}
}

// TestBaselineIsTheOnlyMigration pins the squash: the runner picks up exactly
// one up migration. A later migration must be numbered 000002 or higher.
func TestBaselineIsTheOnlyMigration(t *testing.T) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	got := migrationNames(entries)
	if len(got) == 0 || got[0] != baselineUp {
		t.Fatalf("first auth migration = %v, want %s", got, baselineUp)
	}
	if _, err := migrations.FS.ReadFile(baselineDown); err != nil {
		t.Fatalf("baseline has no down file: %v", err)
	}
}

func TestNormalizeIdentifier(t *testing.T) {
	got, err := normalizeIdentifier("", "tokamak_auth")
	if err != nil {
		t.Fatal(err)
	}
	if got != "tokamak_auth" {
		t.Fatalf("fallback schema = %q", got)
	}
	if _, err := normalizeIdentifier("bad-name", "tokamak_auth"); err == nil {
		t.Fatal("expected invalid identifier error")
	}
}
