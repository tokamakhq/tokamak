package main

import (
	"bytes"
	"flag"
	"io"
	"strings"
	"testing"
)

// A value-taking flag followed by another of the command's flags is refused
// before anything runs: `--name --if-missing` must not become a name of
// "--if-missing" with the flag silently dropped.
func TestFlagValueThatIsAFlagIsRefused(t *testing.T) {
	t.Setenv("TOKAMAK_AUTH_DB_DSN", "postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	t.Setenv("TOKAMAK_AUTH_ENCRYPTION_SECRET", "0123456789abcdef0123456789abcdef")
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "a long enough password")
	for _, args := range [][]string{
		{"set-password", "--email", "a@b.c", "--name", "--if-missing"},
		{"set-password", "--email", "--create"},
		{"set-password", "--name", "-if-missing", "--email", "a@b.c"},
		{"bootstrap-admin", "--name", "--email=a@b.c"},
		{"seed-service-token", "--name", "tokamak-core", "--scopes", "--ttl", "1h"},
		{"claim-keyring", "--fingerprint", "--fingerprint"},
		{"check-keyring", "--fingerprint", "--fingerprint"},
		{"migrate-and-claim", "--fingerprint", "--fingerprint"},
	} {
		var out bytes.Buffer
		err := run(args, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), "needs a value") {
			t.Errorf("%v: want a needs-a-value error, got %v", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%v: nothing may be reported as done: %q", args, out.String())
		}
	}
}

// The explicit form keeps a literal flag-like value possible, and ordinary
// values (including ones starting with a dash that name no flag) still parse.
func TestParseFlagsAcceptsExplicitValues(t *testing.T) {
	newFS := func() (*flag.FlagSet, *string, *bool) {
		fs := flag.NewFlagSet("set-password", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		name := fs.String("name", "", "")
		ifMissing := fs.Bool("if-missing", false, "")
		fs.String("email", "", "")
		return fs, name, ifMissing
	}
	fs, name, ifMissing := newFS()
	if err := parseFlags(fs, []string{"--name=--if-missing", "--email", "a@b.c"}); err != nil || *name != "--if-missing" || *ifMissing {
		t.Fatalf("explicit literal value: %v %q %v", err, *name, *ifMissing)
	}
	fs, name, ifMissing = newFS()
	if err := parseFlags(fs, []string{"--name", "-Ann-", "--if-missing"}); err != nil || *name != "-Ann-" || !*ifMissing {
		t.Fatalf("a dash value that names no flag: %v %q %v", err, *name, *ifMissing)
	}
	fs, name, ifMissing = newFS()
	if err := parseFlags(fs, []string{"--if-missing", "--name", "Ann"}); err != nil || *name != "Ann" || !*ifMissing {
		t.Fatalf("a bool flag takes no value token: %v %q %v", err, *name, *ifMissing)
	}
}
