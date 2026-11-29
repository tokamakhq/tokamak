package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/clisession"
	"tokamak/auth/internal/domain/identity"
)

// TestCLILoginSessionLifecycle exercises the real SQL against a throwaway
// schema: create → find → decide → one-time claim → expiry sweep. Skipped
// unless TOKAMAK_AUTH_TEST_DB_DSN is set (see testdb_test.go).
func TestCLILoginSessionLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	user, err := store.UpsertUser(ctx, identity.ExternalIdentity{
		Provider: "keycloak",
		Issuer:   "https://auth.test/realms/tokamak",
		Subject:  "cli-login-tester",
		Email:    "cli-login@test.sh",
		Name:     "CLI Login Tester",
	})
	if err != nil {
		t.Fatalf("seed user: %v", err)
	}

	created, err := store.CreateCLILoginSession(ctx, clisession.Session{
		UserCode:      "ABCD2345",
		CodeChallenge: strings.Repeat("c", 43),
		ClientName:    "laptop (tokamak test)",
		ExpiresAt:     time.Now().UTC().Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.ID == "" || created.Status != clisession.StatusPending {
		t.Fatalf("created = %+v", created)
	}

	// Duplicate user code maps to the domain error.
	if _, err := store.CreateCLILoginSession(ctx, clisession.Session{
		UserCode:      "ABCD2345",
		CodeChallenge: strings.Repeat("c", 43),
		ExpiresAt:     time.Now().UTC().Add(time.Minute),
	}); !errors.Is(err, clisession.ErrUserCodeTaken) {
		t.Fatalf("duplicate code err = %v, want ErrUserCodeTaken", err)
	}

	byCode, ok, err := store.FindCLILoginSessionByUserCode(ctx, "ABCD2345")
	if err != nil || !ok || byCode.ID != created.ID {
		t.Fatalf("find by code = (%+v, %v, %v)", byCode, ok, err)
	}
	if byCode.ClientName != "laptop (tokamak test)" {
		t.Fatalf("client name = %q", byCode.ClientName)
	}

	now := time.Now().UTC()
	decided, err := store.DecideCLILoginSession(ctx, created.ID, true, user.ID, now)
	if err != nil || !decided {
		t.Fatalf("decide = (%v, %v)", decided, err)
	}
	// Second decision is a no-op.
	if decided, _ := store.DecideCLILoginSession(ctx, created.ID, false, user.ID, now); decided {
		t.Fatal("re-decide should report false")
	}

	claimed, ok, err := store.ClaimCLILoginSession(ctx, created.ID, now)
	if err != nil || !ok {
		t.Fatalf("claim = (%v, %v)", ok, err)
	}
	if claimed.Status != clisession.StatusClaimed || claimed.UserID != user.ID || claimed.ClaimedAt == nil {
		t.Fatalf("claimed = %+v", claimed)
	}
	// One-time: a raced second claim reports false.
	if _, ok, _ := store.ClaimCLILoginSession(ctx, created.ID, now); ok {
		t.Fatal("second claim should report false")
	}

	// Expired rows are swept.
	if _, err := store.CreateCLILoginSession(ctx, clisession.Session{
		UserCode:      "EXPD2345",
		CodeChallenge: strings.Repeat("c", 43),
		ExpiresAt:     time.Now().UTC().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("create expired: %v", err)
	}
	swept, err := store.DeleteExpiredCLILoginSessions(ctx, time.Now().UTC())
	if err != nil || swept < 1 {
		t.Fatalf("sweep = (%d, %v), want >=1", swept, err)
	}
	if _, ok, _ := store.FindCLILoginSessionByUserCode(ctx, "EXPD2345"); ok {
		t.Fatal("expired session survived the sweep")
	}
}
