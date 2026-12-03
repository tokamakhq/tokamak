package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// migrateAndClaimSchema prepares a throwaway schema name and the env the CLI
// reads (no encryption secret: these commands need only the DSN and schema).
func migrateAndClaimSchema(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_mac_" + hex.EncodeToString(raw)
	t.Setenv("TOKAMAK_AUTH_DB_DSN", dsn)
	t.Setenv("TOKAMAK_AUTH_DB_SCHEMA", schema)
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "")
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		_ = db.Close()
	})
	return db, schema
}

func runOut(args ...string) (string, error) {
	var out bytes.Buffer
	err := run(args, strings.NewReader(""), &out)
	return out.String(), err
}

func tableExists(t *testing.T, db *sql.DB, schema, table string) bool {
	t.Helper()
	var ok bool
	if err := db.QueryRow(`SELECT to_regclass($1) IS NOT NULL`, fmt.Sprintf("%q.%s", schema, table)).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// A fresh database is migrated and claimed in one command; repeating it with
// the same fingerprint is idempotent, and check-keyring then matches.
func TestMigrateAndClaimFresh(t *testing.T) {
	db, schema := migrateAndClaimSchema(t)
	if got, err := runOut("check-keyring", "--fingerprint", "kr-1"); err != nil || got != "absent\n" {
		t.Fatalf("before anything: %q %v", got, err)
	}
	for i := 0; i < 2; i++ {
		if got, err := runOut("migrate-and-claim", "--fingerprint", "kr-1"); err != nil || got != "claimed\n" {
			t.Fatalf("run %d: %q %v", i, got, err)
		}
	}
	var applied int
	if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %q.schema_migrations`, schema)).Scan(&applied); err != nil || applied != 2 {
		t.Fatalf("both migrations applied: %d %v", applied, err)
	}
	if got, _ := runOut("check-keyring", "--fingerprint", "kr-1"); got != "match\n" {
		t.Fatalf("check after claim: %q", got)
	}
	if got, _ := runOut("install-status"); got != "initialized\n" {
		t.Fatalf("install-status after claim: %q", got)
	}
}

// A database another installation claimed is left exactly as it is: no
// migration is applied, and the command reports mismatch with exit 0.
func TestMigrateAndClaimMismatchMigratesNothing(t *testing.T) {
	db, schema := migrateAndClaimSchema(t)
	// A schema holding only the claim of another installation (as a database
	// claimed by an older or foreign launcher would), with nothing migrated.
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE SCHEMA %q`, schema),
		fmt.Sprintf(`CREATE TABLE %q.local_install (id smallint PRIMARY KEY, keyring_fingerprint text NOT NULL, claimed_at timestamptz NOT NULL DEFAULT now())`, schema),
		fmt.Sprintf(`INSERT INTO %q.local_install (id, keyring_fingerprint) VALUES (1, 'kr-other')`, schema),
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := runOut("migrate-and-claim", "--fingerprint", "kr-1"); err != nil || got != "mismatch\n" {
		t.Fatalf("a foreign claim: %q %v", got, err)
	}
	if tableExists(t, db, schema, "users") || tableExists(t, db, schema, "schema_migrations") {
		t.Fatal("a mismatch must not migrate anything")
	}
	var held string
	if err := db.QueryRow(fmt.Sprintf(`SELECT keyring_fingerprint FROM %q.local_install`, schema)).Scan(&held); err != nil || held != "kr-other" {
		t.Fatalf("the foreign claim is untouched: %q %v", held, err)
	}
	if got, _ := runOut("check-keyring", "--fingerprint", "kr-1"); got != "mismatch\n" {
		t.Fatalf("check: %q", got)
	}
}

// Two installers racing on one fresh database with different keyrings:
// exactly one claims it, the other sees mismatch.
func TestMigrateAndClaimConcurrentFingerprints(t *testing.T) {
	db, schema := migrateAndClaimSchema(t)
	const n = 4
	outs := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], errs[i] = runOut("migrate-and-claim", "--fingerprint", fmt.Sprintf("kr-%d", i))
		}(i)
	}
	wg.Wait()
	claimed, winner := 0, -1
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("run %d: %v", i, errs[i])
		}
		switch outs[i] {
		case "claimed\n":
			claimed++
			winner = i
		case "mismatch\n":
		default:
			t.Fatalf("run %d: unexpected output %q", i, outs[i])
		}
	}
	if claimed != 1 {
		t.Fatalf("exactly one installer claims the database: %d (%v)", claimed, outs)
	}
	var held string
	if err := db.QueryRow(fmt.Sprintf(`SELECT keyring_fingerprint FROM %q.local_install`, schema)).Scan(&held); err != nil || held != fmt.Sprintf("kr-%d", winner) {
		t.Fatalf("the winner's claim is stored: %q %v", held, err)
	}
}

// claim-keyring takes the installation lock migrate-and-claim holds: while
// another installer holds it, a claim waits, so it can never slip in between
// that installer's claim check and its migrations.
func TestClaimKeyringWaitsForTheInstallationLock(t *testing.T) {
	db, schema := migrateAndClaimSchema(t)
	if got, err := runOut("migrate"); err != nil || got == "" {
		t.Fatalf("migrate: %q %v", got, err)
	}
	ctx := context.Background()
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_lock(`+installLockKey+`)`, schema); err != nil {
		t.Fatal(err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := runOut("claim-keyring", "--fingerprint", "kr-late")
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("claim-keyring must wait for the installation lock: %+v", r)
	case <-time.After(300 * time.Millisecond):
	}
	// The lock holder claims first, then releases.
	if _, err := holder.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %q.local_install (id, keyring_fingerprint) VALUES (1, 'kr-first')`, schema)); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_unlock(`+installLockKey+`)`, schema); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.err != nil || r.out != "mismatch\n" {
		t.Fatalf("after the lock is released the claim sees the holder's: %+v", r)
	}
}
