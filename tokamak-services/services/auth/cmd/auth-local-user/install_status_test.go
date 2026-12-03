package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
)

// install-status end to end: no schema, migrated but empty, one user, and a
// bootstrap record alone. It runs without TOKAMAK_AUTH_ENCRYPTION_SECRET and
// never creates the schema itself.
func TestInstallStatusCommand(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_install_" + hex.EncodeToString(raw)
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
	runCLI := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := run(args, strings.NewReader(""), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	schemaExists := func() bool {
		var ok bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if got := runCLI("install-status"); got != "fresh\n" {
		t.Fatalf("no schema: %q", got)
	}
	if schemaExists() {
		t.Fatal("install-status must not create the schema")
	}
	if _, err := db.Exec(fmt.Sprintf(`CREATE SCHEMA %q`, schema)); err != nil {
		t.Fatal(err)
	}
	if got := runCLI("install-status"); got != "fresh\n" {
		t.Fatalf("empty schema without tables: %q", got)
	}
	runCLI("migrate")
	if got := runCLI("install-status"); got != "fresh\n" {
		t.Fatalf("migrated, no users: %q", got)
	}
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO %q.users (issuer, subject, email) VALUES ('test', 'u-1', 'u1@example.test')`, schema)); err != nil {
		t.Fatal(err)
	}
	if got := runCLI("install-status"); got != "initialized\n" {
		t.Fatalf("one user: %q", got)
	}
	if _, err := db.Exec(fmt.Sprintf(`DELETE FROM %q.users`, schema)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO %q.local_bootstrap (id, email, user_id, credential_fingerprint, state, completed_at) VALUES (1, 'a@example.test', 1, 'x', 'complete', now())`, schema)); err != nil {
		t.Fatal(err)
	}
	if got := runCLI("install-status"); got != "initialized\n" {
		t.Fatalf("a bootstrap record alone: %q", got)
	}
}

// claim-keyring binds the database to one keyring fingerprint, once, with
// only the DSN and schema: refused before migrate, "claimed" for the first
// and the same fingerprint, "mismatch" for another, never overwritten; and
// the claim alone makes install-status report "initialized".
func TestClaimKeyringCommand(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_claim_" + hex.EncodeToString(raw)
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
	runCLI := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(args, strings.NewReader(""), &out)
		return out.String(), err
	}

	if _, err := runCLI("claim-keyring", "--fingerprint", "kr-1"); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("before migrate the claim is refused: %v", err)
	}
	if _, err := runCLI("check-keyring", "--fingerprint", "kr-1"); err == nil || !strings.Contains(err.Error(), "migrate") {
		t.Fatalf("before migrate the check fails: %v", err)
	}
	if _, err := runCLI("migrate"); err != nil {
		t.Fatal(err)
	}
	// check-keyring only reads: "none" any number of times, and the
	// installation stays unclaimed and fresh.
	for i := 0; i < 2; i++ {
		if got, err := runCLI("check-keyring", "--fingerprint", "kr-1"); err != nil || got != "none\n" {
			t.Fatalf("unclaimed: %q %v", got, err)
		}
	}
	var rows int
	if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM %q.local_install`, schema)).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("check-keyring must not write: %d %v", rows, err)
	}
	if got, _ := runCLI("install-status"); got != "fresh\n" {
		t.Fatalf("migrated, unclaimed: %q", got)
	}
	if _, err := runCLI("claim-keyring"); err == nil {
		t.Fatal("--fingerprint is required")
	}
	for i, tc := range []struct{ fp, want string }{
		{"kr-1", "claimed\n"},
		{"kr-1", "claimed\n"},
		{"kr-2", "mismatch\n"},
		{"kr-1", "claimed\n"},
	} {
		got, err := runCLI("claim-keyring", "--fingerprint", tc.fp)
		if err != nil || got != tc.want {
			t.Fatalf("claim %d (%s): %q %v, want %q", i, tc.fp, got, err, tc.want)
		}
	}
	var held string
	if err := db.QueryRow(fmt.Sprintf(`SELECT keyring_fingerprint FROM %q.local_install WHERE id = 1`, schema)).Scan(&held); err != nil || held != "kr-1" {
		t.Fatalf("the first claim is never overwritten: %q %v", held, err)
	}
	if got, _ := runCLI("install-status"); got != "initialized\n" {
		t.Fatalf("a claimed installation is initialized: %q", got)
	}
	for fp, want := range map[string]string{"kr-1": "match\n", "kr-2": "mismatch\n"} {
		if got, err := runCLI("check-keyring", "--fingerprint", fp); err != nil || got != want {
			t.Fatalf("check %s: %q %v, want %q", fp, got, err, want)
		}
	}
	if _, err := runCLI("check-keyring"); err == nil {
		t.Fatal("--fingerprint is required")
	}
}
