package postgres

import (
	"context"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
)

func TestRevokeUserSessionsEndsOnlyThatUsersRefreshTokens(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	mk := func(subject string) identity.User {
		u, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "email_code", Issuer: "https://id.example/realms/tokamak", Subject: subject, Email: subject + "@example.com", EmailVerified: true})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	ann, bob := mk("kc-ann"), mk("kc-bob")
	for _, tok := range []struct {
		user int64
		hash string
	}{{ann.ID, "ann-1"}, {ann.ID, "ann-2"}, {bob.ID, "bob-1"}} {
		if err := store.StoreRefreshToken(ctx, tok.user, tok.hash, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RevokeUserSessions(ctx, "https://id.example/realms/tokamak", "kc-ann"); err != nil {
		t.Fatal(err)
	}
	for hash, wantValid := range map[string]bool{"ann-1": false, "ann-2": false, "bob-1": true} {
		_, err := store.ValidateRefreshToken(ctx, hash)
		if (err == nil) != wantValid {
			t.Errorf("%s: valid=%v, want %v", hash, err == nil, wantValid)
		}
	}
	if err := store.RevokeUserSessions(ctx, "https://id.example/realms/tokamak", "nobody"); err != nil {
		t.Fatalf("an unknown account is a no-op: %v", err)
	}
}
