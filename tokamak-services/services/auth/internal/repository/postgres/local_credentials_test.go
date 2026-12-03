package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
)

func TestLocalPasswordLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")

	if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("without --create a missing account is reported: %v", err)
	}
	user, created, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "Ann@Example.com", Name: "Ann", Hash: h1, CreateIfMissing: true})
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	if user.Issuer != localpassword.Issuer || user.AuthProvider != localpassword.Provider || !user.EmailVerified || user.Email != "ann@example.com" {
		t.Fatalf("unexpected local account: %+v", user)
	}

	cred, found, err := store.LocalCredentialByEmail(ctx, "ANN@example.com")
	if err != nil || !found || cred.UserID != user.ID || cred.Hash != h1 || cred.Disabled || cred.LockedUntil != nil {
		t.Fatalf("lookup: %+v %v %v", cred, found, err)
	}

	// Failures count up and lock at the threshold, which resets the counter.
	for i := 0; i < 2; i++ {
		if err := store.RecordLocalLoginFailure(ctx, user.ID, 3, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 2 || cred.Locked(time.Now()) {
		t.Fatalf("below the threshold: %+v", cred)
	}
	_ = store.RecordLocalLoginFailure(ctx, user.ID, 3, time.Minute)
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 0 || !cred.Locked(time.Now()) {
		t.Fatalf("at the threshold the account locks: %+v", cred)
	}
	if err := store.RecordLocalLoginSuccess(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.LockedUntil != nil {
		t.Fatal("success clears the lock")
	}

	// A password change keeps the account, clears the lock and ends sessions.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, 'h', now() + interval '1 hour')`, user.ID); err != nil {
		t.Fatal(err)
	}
	_ = store.RecordLocalLoginFailure(ctx, user.ID, 1, time.Minute)
	h2, _ := localpassword.Hash("second password value")
	again, created, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2})
	if err != nil || created || again.ID != user.ID {
		t.Fatalf("update: %+v %v %v", again, created, err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.Hash != h2 || cred.LockedUntil != nil {
		t.Fatalf("after change: %+v", cred)
	}
	var live int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, user.ID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("sessions must end on a password change: %d %v", live, err)
	}

	// A disabled account is reported as such.
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if !cred.Disabled {
		t.Fatal("disabled accounts must be visible to the verifier")
	}
}

func TestLocalPasswordAttachesToAnExistingAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	existing, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "bob@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := localpassword.Hash("a password value")
	user, created, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h, CreateIfMissing: true})
	if err != nil || created || user.ID != existing.ID {
		t.Fatalf("an existing person keeps their account: %+v %v %v", user, created, err)
	}
	if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://other.example.com", Subject: "kc-2", Email: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h}); !errors.Is(err, ErrAmbiguousLocalEmail) {
		t.Fatalf("two people with one address must not be guessed between: %v", err)
	}
}
