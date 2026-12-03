package main

import (
	"bytes"
	"strings"
	"testing"
)

// A stray positional argument fails every subcommand before the database is
// touched: the DSN points at a closed port, so reaching it would fail with a
// connection error instead of the argument error.
func TestStrayArgumentsAreRejected(t *testing.T) {
	t.Setenv("TOKAMAK_AUTH_DB_DSN", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("TOKAMAK_LOCAL_SERVICE_TOKEN", strings.Repeat("x", 40))
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "a long enough password")
	for _, args := range [][]string{
		{"set-password", "--email", "a@b.c", "stray", "--if-missing"},
		{"bootstrap-admin", "--email", "a@b.c", "stray"},
		{"seed-service-token", "--name", "tokamak-core", "stray", "--scopes", "a"},
		{"migrate", "stray"},
		{"install-status", "stray"},
		{"bootstrap-status", "stray"},
		{"check-keyring", "--fingerprint", "f", "stray"},
		{"migrate-and-claim", "--fingerprint", "f", "stray"},
		{"claim-keyring", "--fingerprint", "f", "stray"},
	} {
		var out bytes.Buffer
		err := run(args, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), "stray") || !strings.Contains(err.Error(), "unexpected") {
			t.Errorf("%v: want an unexpected-argument error naming the stray word, got %v", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v: nothing may be reported as done: %q", args, out.String())
		}
	}
}
