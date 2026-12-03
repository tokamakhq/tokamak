package main

import (
	"io"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/passwordauth"
)

// countingReader records how many bytes were consumed from it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func TestReadPasswordIsBounded(t *testing.T) {
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "")
	max := passwordauth.MaxPasswordLength
	limit := max + 2

	// A maximal password with either line ending, or none, is read whole.
	for name, in := range map[string]string{
		"lf":       strings.Repeat("p", max) + "\n",
		"crlf":     strings.Repeat("p", max) + "\r\n",
		"no eol":   strings.Repeat("p", max),
		"two eols": "short pass\nsecond line\n",
	} {
		got, err := readPassword(strings.NewReader(in))
		want := strings.SplitN(strings.TrimRight(in, "\r\n"), "\n", 2)[0]
		want = strings.TrimRight(want, "\r")
		if err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", name, got, err, want)
		}
	}

	// A stream with no newline within the bound is refused, and no more than
	// the bound is ever consumed from it.
	huge := &countingReader{r: strings.NewReader(strings.Repeat("x", 10*1024*1024))}
	if _, err := readPassword(huge); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("an unbounded line must be refused: %v", err)
	}
	if huge.n > limit {
		t.Fatalf("read %d bytes, want at most %d", huge.n, limit)
	}
	// One character over the maximum (with its newline) is refused too.
	if _, err := readPassword(strings.NewReader(strings.Repeat("p", max+1) + "\r\n")); err == nil {
		t.Fatal("a password longer than the maximum must be refused")
	}
}

// Only the line terminator is removed: the "\n" and at most one "\r" before
// it. Other trailing carriage returns, and everything at EOF without a
// newline, are part of the secret.
func TestReadPasswordStripsOnlyTheLineTerminator(t *testing.T) {
	t.Setenv("TOKAMAK_LOCAL_USER_PASSWORD", "")
	for in, want := range map[string]string{
		"secret value\n":     "secret value",
		"secret value\r\n":   "secret value",
		"secret value\r\r\n": "secret value\r",
		"secret value\r":     "secret value\r",
		"secret value\r\r":   "secret value\r\r",
		"secret value":       "secret value",
		"secret value \n":    "secret value ",
		"\rsecret value\n":   "\rsecret value",
	} {
		got, err := readPassword(strings.NewReader(in))
		if err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"\n", "\r\n", ""} {
		if _, err := readPassword(strings.NewReader(in)); err == nil {
			t.Errorf("%q: an empty line is no password", in)
		}
	}
}
