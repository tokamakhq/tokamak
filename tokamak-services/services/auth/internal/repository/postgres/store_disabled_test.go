package postgres

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/auth/internal/domain/identity"
)

// seedUser provisions a live user and returns its numeric id.
func seedUser(t *testing.T, store *Store, subject, email string) int64 {
	t.Helper()
	u, err := store.UpsertUser(context.Background(), identity.ExternalIdentity{
		Provider: "keycloak", Issuer: "tokamak-auth", Subject: subject,
		Email: email, EmailVerified: true, Name: subject, Username: subject,
	})
	if err != nil {
		t.Fatalf("seed user %q: %v", subject, err)
	}
	return u.ID
}

// seedAPIKey inserts a live (non-revoked, unexpired) API key for a user and
// returns the raw secret that ValidateAPIKey expects.
// seedAPIKey inserts an unbound key. The user-suspension gates under test are
// orthogonal to the org binding, so these fixtures stay pre-migration rows
// rather than acquiring an organization they do not need — which also keeps
// this suite exercising the grandfathered population's credential path.
func seedAPIKey(t *testing.T, store *Store, userID int64, raw string) {
	t.Helper()
	insertBypassingBindingGuard(t, store, func() error {
		_, err := store.db.ExecContext(context.Background(), `
INSERT INTO api_keys (user_id, name, prefix, suffix, hash, source, expires_at)
VALUES ($1, 'integration', 'sk_test', 'tail', $2, 'manual', now() + interval '1 hour')`,
			userID, hashAPIKey(raw))
		return err
	})
}

// hmacBearer mints an HS256 token whose numeric subject drives the
// findUserForToken lookup (the delegation/HMAC identity path).
func hmacBearer(t *testing.T, userID int64) string {
	t.Helper()
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub":  strconv.FormatInt(userID, 10),
		"type": "access",
		"iss":  "tokamak-auth",
		"exp":  time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte("test-signing-secret"))
	if err != nil {
		t.Fatalf("sign hmac bearer: %v", err)
	}
	return raw
}

// TestUserDisabledGatesAllCredentialPaths is the core of the deactivation
// feature: suspending a user in tokamak_auth must reject BOTH their API keys
// and their live bearer sessions, and re-activating must restore both. It
// drives the real SQL gates (ValidateAPIKey, findUserForToken via
// IdentityFromBearer) against a real Postgres, then confirms the lifecycle is
// reversible and side-effect-free for other users.
func TestUserDisabledGatesAllCredentialPaths(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	uid := seedUser(t, store, "uuid-suspend-1", "suspend@example.com")
	const rawKey = "sk_test_disabled_gate_secret"
	seedAPIKey(t, store, uid, rawKey)
	bearer := hmacBearer(t, uid)

	// A second, always-active user proves the gate is per-user, not global.
	otherID := seedUser(t, store, "uuid-active-1", "active@example.com")
	const otherRawKey = "sk_test_other_active_secret"
	seedAPIKey(t, store, otherID, otherRawKey)

	// --- while active: every path resolves ---
	if id, ok, err := store.ValidateAPIKey(ctx, rawKey); !ok || err != nil || id.ID != strconv.FormatInt(uid, 10) {
		t.Fatalf("active: ValidateAPIKey = (%+v, %v, %v), want ok id=%d", id, ok, err, uid)
	}
	if id, ok, err := store.IdentityFromBearer(ctx, bearer); !ok || err != nil || id.ID != strconv.FormatInt(uid, 10) {
		t.Fatalf("active: IdentityFromBearer = (%+v, %v, %v), want ok id=%d", id, ok, err, uid)
	}
	if disabled, err := store.userDisabledByID(ctx, uid); err != nil || disabled {
		t.Fatalf("active: userDisabledByID = (%v, %v), want (false, nil)", disabled, err)
	}

	// --- suspend ---
	found, err := store.SetUserDisabled(ctx, uid, true)
	if err != nil || !found {
		t.Fatalf("SetUserDisabled(true) = (%v, %v), want (true, nil)", found, err)
	}

	// API key is now rejected (mirrors deleted_at: no row -> ErrIdentityNotFound).
	if id, ok, err := store.ValidateAPIKey(ctx, rawKey); ok || !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("suspended: ValidateAPIKey = (%+v, ok=%v, err=%v), want ok=false err=ErrIdentityNotFound", id, ok, err)
	}
	// Live bearer session is rejected on the next request (findUserForToken
	// filters disabled_at -> HMAC path maps the empty row to ErrInvalidCredential).
	if id, ok, err := store.IdentityFromBearer(ctx, bearer); ok || !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("suspended: IdentityFromBearer = (%+v, ok=%v, err=%v), want ok=false err=ErrInvalidCredential", id, ok, err)
	}
	// The predicate the OIDC bearer path consults.
	if disabled, err := store.userDisabledByID(ctx, uid); err != nil || !disabled {
		t.Fatalf("suspended: userDisabledByID = (%v, %v), want (true, nil)", disabled, err)
	}
	// The People-list badge source reports exactly the suspended id.
	got, err := store.DisabledUserIDs(ctx, []int64{uid, otherID})
	if err != nil {
		t.Fatalf("DisabledUserIDs: %v", err)
	}
	if !got[uid] || got[otherID] {
		t.Fatalf("DisabledUserIDs = %v, want only %d disabled", got, uid)
	}

	// The other user is untouched by the suspension.
	if _, ok, err := store.ValidateAPIKey(ctx, otherRawKey); !ok || err != nil {
		t.Fatalf("other user's key must still validate while a different user is suspended: ok=%v err=%v", ok, err)
	}

	// --- re-activate: everything works again (reversible) ---
	found, err = store.SetUserDisabled(ctx, uid, false)
	if err != nil || !found {
		t.Fatalf("SetUserDisabled(false) = (%v, %v), want (true, nil)", found, err)
	}
	if _, ok, err := store.ValidateAPIKey(ctx, rawKey); !ok || err != nil {
		t.Fatalf("re-activated: ValidateAPIKey ok=%v err=%v, want ok", ok, err)
	}
	if _, ok, err := store.IdentityFromBearer(ctx, bearer); !ok || err != nil {
		t.Fatalf("re-activated: IdentityFromBearer ok=%v err=%v, want ok", ok, err)
	}
	if got, err := store.DisabledUserIDs(ctx, []int64{uid, otherID}); err != nil || len(got) != 0 {
		t.Fatalf("re-activated: DisabledUserIDs = (%v, %v), want empty", got, err)
	}
}

// TestSetUserDisabledIdempotentAndPreservesInstant: repeated deactivate is a
// no-op that keeps the original suspend timestamp (COALESCE), and re-activate
// clears it. Guards against a double-click resetting the audit trail.
func TestSetUserDisabledIdempotentAndPreservesInstant(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	uid := seedUser(t, store, "uuid-idem-1", "idem@example.com")

	if _, err := store.SetUserDisabled(ctx, uid, true); err != nil {
		t.Fatalf("first deactivate: %v", err)
	}
	var first time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT disabled_at FROM users WHERE id = $1`, uid).Scan(&first); err != nil {
		t.Fatalf("read disabled_at: %v", err)
	}

	found, err := store.SetUserDisabled(ctx, uid, true)
	if err != nil || !found {
		t.Fatalf("second deactivate = (%v, %v), want (true, nil)", found, err)
	}
	var second time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT disabled_at FROM users WHERE id = $1`, uid).Scan(&second); err != nil {
		t.Fatalf("re-read disabled_at: %v", err)
	}
	if !second.Equal(first) {
		t.Fatalf("disabled_at changed on re-deactivate: %s -> %s", first, second)
	}

	if _, err := store.SetUserDisabled(ctx, uid, false); err != nil {
		t.Fatalf("re-activate: %v", err)
	}
	var cleared *time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT disabled_at FROM users WHERE id = $1`, uid).Scan(&cleared); err != nil {
		t.Fatalf("read cleared disabled_at: %v", err)
	}
	if cleared != nil {
		t.Fatalf("disabled_at not cleared on re-activate: %v", cleared)
	}
}

// TestSetUserDisabledNotFound: a missing or soft-deleted user yields found=false
// so the HTTP layer can 404 instead of silently no-op'ing.
func TestSetUserDisabledNotFound(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()

	if found, err := store.SetUserDisabled(ctx, 9_999_999, true); err != nil || found {
		t.Fatalf("nonexistent user: (%v, %v), want (false, nil)", found, err)
	}

	uid := seedUser(t, store, "uuid-deleted-1", "deleted@example.com")
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET deleted_at = now() WHERE id = $1`, uid); err != nil {
		t.Fatalf("soft-delete user: %v", err)
	}
	if found, err := store.SetUserDisabled(ctx, uid, true); err != nil || found {
		t.Fatalf("soft-deleted user: (%v, %v), want (false, nil)", found, err)
	}
}
