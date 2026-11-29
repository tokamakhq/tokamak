package passwordauth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLinkRoundTripAndPurposeSeparation(t *testing.T) {
	signer, err := NewLinkSigner("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	token, err := signer.Issue(PurposeVerifyEmail, "user-1", "Ann@Example.com", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := signer.Verify(token, PurposeVerifyEmail)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if claims.UserID != "user-1" || claims.Email != "ann@example.com" {
		t.Fatalf("unexpected claims %+v", claims)
	}
	if _, err := signer.Verify(token, PurposePasswordReset); !errors.Is(err, ErrInvalidLink) {
		t.Fatalf("a verification link must not work as a reset link, got %v", err)
	}
}

func TestLinkRejectsTamperingOtherKeysAndExpiry(t *testing.T) {
	signer, _ := NewLinkSigner("test-secret")
	other, _ := NewLinkSigner("other-secret")
	token, _ := signer.Issue(PurposePasswordReset, "user-1", "a@b.co", "fp", time.Hour)

	parts := strings.Split(token, ".")
	forged := parts[0] + "." + parts[1] + "x" + "." + parts[2]
	cases := map[string]string{
		"empty":         "",
		"garbage":       "not-a-link",
		"wrong version": "v0." + parts[1] + "." + parts[2],
		"payload edit":  forged,
		"too long":      strings.Repeat("a", maxLinkLength+1),
	}
	for name, raw := range cases {
		if _, err := signer.Verify(raw, PurposePasswordReset); !errors.Is(err, ErrInvalidLink) {
			t.Errorf("%s: want ErrInvalidLink, got %v", name, err)
		}
	}
	if _, err := other.Verify(token, PurposePasswordReset); !errors.Is(err, ErrInvalidLink) {
		t.Errorf("a link signed with another secret must be refused, got %v", err)
	}

	expired, _ := signer.Issue(PurposePasswordReset, "user-1", "a@b.co", "fp", time.Minute)
	signer.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, err := signer.Verify(expired, PurposePasswordReset); !errors.Is(err, ErrInvalidLink) {
		t.Errorf("expired link must be refused, got %v", err)
	}
}

func TestNewLinkSignerNeedsSecret(t *testing.T) {
	if _, err := NewLinkSigner("  "); err == nil {
		t.Fatal("expected an error without a secret")
	}
}

func TestNormalizeEmail(t *testing.T) {
	good := map[string]string{
		" Ann@Example.COM ":      "ann@example.com",
		"a.b+tag@sub.example.io": "a.b+tag@sub.example.io",
	}
	for in, want := range good {
		got, err := NormalizeEmail(in)
		if err != nil || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "ann", "ann@", "@example.com", "ann@localhost", "Ann <ann@example.com>", "a b@example.com", "ann@example.com\r\nBcc: x@y.z", "ann@.example.com"} {
		if _, err := NormalizeEmail(bad); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("NormalizeEmail(%q) should be refused, got %v", bad, err)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	if _, ok := IsWeakPassword(ValidatePassword("short")); !ok {
		t.Error("short password must be weak")
	}
	if _, ok := IsWeakPassword(ValidatePassword(strings.Repeat("x", MaxPasswordLength+1))); !ok {
		t.Error("over-long password must be refused")
	}
	if err := ValidatePassword("  correct horse  "); err != nil {
		t.Errorf("spaces are part of the secret and must be allowed: %v", err)
	}
}

func TestNormalizeNameAndSplit(t *testing.T) {
	if _, err := NormalizeName("Ann\nBcc: x"); !errors.Is(err, ErrInvalidName) {
		t.Errorf("control characters must be refused, got %v", err)
	}
	name, err := NormalizeName("  Ann Lee Smith ")
	if err != nil {
		t.Fatal(err)
	}
	first, last := SplitName(name)
	if first != "Ann" || last != "Lee Smith" {
		t.Errorf("SplitName = %q %q", first, last)
	}
}

func TestCredentialFingerprintChangesWithCredential(t *testing.T) {
	a := CredentialFingerprint("cred-1", 1000)
	if a == CredentialFingerprint("cred-1", 2000) || a == CredentialFingerprint("cred-2", 1000) {
		t.Error("fingerprint must change when the credential changes")
	}
	if CredentialFingerprint("", 0) != "none" {
		t.Error("an account without a password has a fixed fingerprint")
	}
}
