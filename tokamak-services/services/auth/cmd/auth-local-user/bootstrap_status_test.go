package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/localpassword"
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

// failOnRead fails the test if a password is read.
type failOnRead struct{ t *testing.T }

func (f failOnRead) Read([]byte) (int, error) {
	f.t.Error("bootstrap-admin read a password it does not need")
	return 0, io.EOF
}

// bootstrap-admin decides from the state whether a password is needed: none
// needs one; pending resumes reading none; a pending record for another
// address is refused before reading.
func TestBootstrapAdminResumesWithoutAPassword(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_AUTH_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_AUTH_TEST_DB_DSN not set; skipping DB-backed CLI test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "cli_resume_" + hex.EncodeToString(raw)
	t.Setenv("TOKAMAK_AUTH_DB_DSN", dsn)
	t.Setenv("TOKAMAK_AUTH_DB_SCHEMA", schema)
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "")
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		_ = db.Close()
	})
	var out bytes.Buffer
	if err := run([]string{"migrate"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	// None: a password is required.
	if err := run([]string{"bootstrap-admin", "--email", "ann@example.com"}, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("a fresh bootstrap needs a password: %v", err)
	}

	// An interrupted bootstrap, as provisioning leaves it: a local account,
	// its credential, and the pending record bound to both.
	hash, err := localpassword.Hash("the interrupted run's password")
	if err != nil {
		t.Fatal(err)
	}
	q := func(sqlText string, args ...any) {
		t.Helper()
		if _, err := db.Exec(strings.ReplaceAll(sqlText, "{{S}}", fmt.Sprintf("%q", schema)), args...); err != nil {
			t.Fatal(err)
		}
	}
	q(`INSERT INTO {{S}}.users (id, auth_provider, issuer, subject, email, email_verified) VALUES (900, 'local', 'tokamak-local', 's-ann', 'ann@example.com', true)`)
	q(`INSERT INTO {{S}}.local_credentials (user_id, password_hash) VALUES (900, $1)`, hash)
	q(`INSERT INTO {{S}}.local_bootstrap (id, email, user_id, credential_fingerprint, state)
SELECT 1, 'ann@example.com', 900, encode(sha256(convert_to(password_hash, 'UTF8')), 'hex'), 'pending' FROM {{S}}.local_credentials WHERE user_id = 900`)

	if err := run([]string{"bootstrap-admin", "--email", "bob@example.com"}, failOnRead{t}, &out); err == nil || !strings.Contains(err.Error(), "ann@example.com") {
		t.Fatalf("another address is refused before any password is read: %v", err)
	}
	out.Reset()
	if err := run([]string{"bootstrap-admin", "--email", "ann@example.com"}, failOnRead{t}, &out); err != nil {
		t.Fatalf("resume without a password: %v", err)
	}
	if !strings.Contains(out.String(), "completed the interrupted bootstrap") {
		t.Fatalf("resume output: %q", out.String())
	}
	out.Reset()
	if err := run([]string{"bootstrap-status"}, strings.NewReader(""), &out); err != nil || out.String() != "complete\n" {
		t.Fatalf("status after resume: %q %v", out.String(), err)
	}
	var stored string
	if err := db.QueryRow(fmt.Sprintf(`SELECT password_hash FROM %q.local_credentials WHERE user_id = 900`, schema)).Scan(&stored); err != nil || stored != hash {
		t.Fatalf("the recorded password is kept: %v", err)
	}
}
