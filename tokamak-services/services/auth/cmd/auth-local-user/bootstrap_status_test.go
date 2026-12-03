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

func TestFormatBootstrapStatus(t *testing.T) {
	for _, tc := range []struct{ state, email, want string }{
		{"none", "", "none"},
		{"complete", "ann@example.com", "complete"},
		{"pending", "ann@example.com", "pending ann@example.com"},
	} {
		got, err := formatBootstrapStatus(tc.state, tc.email)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.state, got, err, tc.want)
		}
	}
	if _, err := formatBootstrapStatus("weird", ""); err == nil {
		t.Fatal("an unknown state is an error, never a guess")
	}
}

// bootstrap-status end to end against a real database: none, then pending,
// then complete, each as exactly one line, with no email or password given.
func TestBootstrapStatusCommand(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_test_" + hex.EncodeToString(raw)
	t.Setenv("TOKAMAK_AUTH_DB_DSN", dsn)
	t.Setenv("TOKAMAK_AUTH_DB_SCHEMA", schema)
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "a long enough bootstrap password")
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
	runCLI("migrate")
	if got := runCLI("bootstrap-status"); got != "none\n" {
		t.Fatalf("fresh install: %q", got)
	}
	if _, err := db.Exec(fmt.Sprintf(`INSERT INTO %q.local_bootstrap (id, email, user_id, credential_fingerprint, state) VALUES (1, 'ann@example.com', 1, 'x', 'pending')`, schema)); err != nil {
		t.Fatal(err)
	}
	if got := runCLI("bootstrap-status"); got != "pending ann@example.com\n" {
		t.Fatalf("pending: %q", got)
	}
	if _, err := db.Exec(fmt.Sprintf(`DELETE FROM %q.local_bootstrap`, schema)); err != nil {
		t.Fatal(err)
	}
	runCLI("bootstrap-admin", "--email", "Owner@Example.com")
	if got := runCLI("bootstrap-status"); got != "complete\n" {
		t.Fatalf("after bootstrap-admin: %q", got)
	}
}
