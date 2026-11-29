package servicetoken

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestIssueInputValidate(t *testing.T) {
	t.Run("trims and defaults TTL", func(t *testing.T) {
		in := IssueInput{ServiceName: " rcs ", Audience: " tokamak-core "}
		if err := in.Validate(); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if in.ServiceName != "rcs" || in.Audience != "tokamak-core" {
			t.Fatalf("trim failed: %+v", in)
		}
		if in.TTL != DefaultTTL {
			t.Fatalf("default ttl: got %v want %v", in.TTL, DefaultTTL)
		}
	})

	t.Run("rejects empty service", func(t *testing.T) {
		in := IssueInput{Audience: "x"}
		if err := in.Validate(); !errors.Is(err, ErrInvalidServiceName) {
			t.Fatalf("got %v, want ErrInvalidServiceName", err)
		}
	})

	t.Run("rejects empty audience", func(t *testing.T) {
		in := IssueInput{ServiceName: "x"}
		if err := in.Validate(); !errors.Is(err, ErrInvalidAudience) {
			t.Fatalf("got %v, want ErrInvalidAudience", err)
		}
	})

	t.Run("caps TTL at MaxTTL", func(t *testing.T) {
		in := IssueInput{ServiceName: "x", Audience: "y", TTL: MaxTTL * 2}
		if err := in.Validate(); !errors.Is(err, ErrInvalidTTL) {
			t.Fatalf("got %v, want ErrInvalidTTL", err)
		}
	})

	t.Run("drops empty scopes", func(t *testing.T) {
		in := IssueInput{ServiceName: "x", Audience: "y", Scopes: []string{"  ", "read", " write"}}
		if err := in.Validate(); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(in.Scopes) != 2 || in.Scopes[0] != "read" || in.Scopes[1] != "write" {
			t.Fatalf("scopes: %#v", in.Scopes)
		}
	})
}

func TestGenerateSecret(t *testing.T) {
	tok, hash, err := GenerateSecret()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.HasPrefix(tok, Prefix+"_") {
		t.Fatalf("expected %s_ prefix, got %q", Prefix, tok)
	}
	if hash == "" {
		t.Fatal("hash must be returned")
	}
	if HashToken(tok) != hash {
		t.Fatalf("rehashing must reproduce stored digest")
	}
	if len(tok) < len(Prefix)+8 {
		t.Fatalf("token unexpectedly short: %q", tok)
	}
}

func TestStatus(t *testing.T) {
	now := time.Now()
	rev := now.Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		token Token
		want  string
	}{
		{"active", Token{ExpiresAt: now.Add(time.Hour)}, "active"},
		{"expired", Token{ExpiresAt: now.Add(-time.Hour)}, "expired"},
		{"revoked", Token{ExpiresAt: now.Add(time.Hour), RevokedAt: &rev}, "revoked"},
	} {
		if got := Status(tc.token, now); got != tc.want {
			t.Fatalf("%s: status = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSuffixOf(t *testing.T) {
	if got := SuffixOf(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
	if got := SuffixOf("ab"); got != "ab" {
		t.Fatalf("short: %q", got)
	}
	if got := SuffixOf("abcdefghi"); got != "defghi" {
		t.Fatalf("suffix: %q", got)
	}
}
