package apikey

import (
	"errors"
	"testing"
	"time"
)

func TestNormalizeKind(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    Kind
		wantErr error
	}{
		// Omitted class defaults to inference — the class every key minted
		// before the schema carries. A blank must NEVER become
		// management, or an accidental omission would mint a control-plane
		// key.
		{"", KindInference, nil},
		{"  ", KindInference, nil},
		{"inference", KindInference, nil},
		{"Inference", KindInference, nil},
		{" MANAGEMENT ", KindManagement, nil},
		{"management", KindManagement, nil},
		{"admin", "", ErrInvalidKind},
		{"inference2", "", ErrInvalidKind},
	} {
		got, err := NormalizeKind(tc.in)
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("NormalizeKind(%q) err = %v, want %v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("NormalizeKind(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStatusReportsDisabledAndPrefersTerminalStates(t *testing.T) {
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	past := now.Add(-time.Minute)

	for _, tc := range []struct {
		name string
		key  Key
		want string
	}{
		{"live key", Key{ExpiresAt: future}, StatusActive},
		{"disabled key", Key{ExpiresAt: future, DisabledAt: &ts}, StatusDisabled},
		{"revoked key", Key{ExpiresAt: future, RevokedAt: &ts}, StatusRevoked},
		{"expired key", Key{ExpiresAt: past}, StatusExpired},
		// Terminal states win: an operator must see the state they cannot
		// undo, not the reversible one.
		{"disabled then revoked", Key{ExpiresAt: future, DisabledAt: &ts, RevokedAt: &ts}, StatusRevoked},
		{"disabled and expired", Key{ExpiresAt: past, DisabledAt: &ts}, StatusExpired},
	} {
		if got := Status(tc.key, now); got != tc.want {
			t.Fatalf("%s: Status = %q, want %q", tc.name, got, tc.want)
		}
		wantUsable := tc.want == StatusActive
		if got := Usable(tc.key, now); got != wantUsable {
			t.Fatalf("%s: Usable = %v, want %v", tc.name, got, wantUsable)
		}
	}
}
