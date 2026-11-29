package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"tokamak/auth/internal/domain/apikey"
)

// Per-organization member disable / removal. These need a real
// Postgres (TOKAMAK_AUTH_TEST_DB_DSN): what is under test is the SQL — the
// conditional key writes, the status predicate and the RBAC filter.

type disableFixture struct {
	store      *Store
	orgID      int64 // the shared organization that disables the member
	personalID int64 // the member's own organization
	teamID     int64
	member     int64
	owner      int64
	keyOrg     string // live key bound to orgID
	keyEarly   string // key bound to orgID the member disabled earlier
	keyOrgID   string
	keyEarlyID string
	keyOwn     string // key bound to personalID
}

func boolPtr(v bool) *bool { return &v }

func keyID(t *testing.T, store *Store, raw string) string {
	t.Helper()
	var id string
	if err := store.db.QueryRowContext(ctx(), `SELECT id::text FROM api_keys WHERE hash = $1`, hashAPIKey(raw)).Scan(&id); err != nil {
		t.Fatalf("key id: %v", err)
	}
	return id
}

func keyState(t *testing.T, store *Store, id string) (disabled bool, reason string) {
	t.Helper()
	var r sql.NullString
	if err := store.db.QueryRowContext(ctx(),
		`SELECT disabled_at IS NOT NULL, disabled_reason FROM api_keys WHERE id::text = $1`, id).Scan(&disabled, &r); err != nil {
		t.Fatalf("key state: %v", err)
	}
	return disabled, r.String
}

func keyWorks(t *testing.T, store *Store, raw string) bool {
	t.Helper()
	_, ok, err := store.ValidateAPIKey(ctx(), raw)
	if err != nil && !errors.Is(err, ErrIdentityNotFound) {
		t.Fatalf("validate key: %v", err)
	}
	return ok
}

func newDisableFixture(t *testing.T) disableFixture {
	t.Helper()
	store := openTestStore(t)
	f := disableFixture{store: store, orgID: 9301, personalID: 9302, teamID: 77}
	for _, o := range []OrgMirror{
		{ID: f.orgID, PublicID: "org_0000000000009301", Slug: "acme-9301", Name: "Acme"},
		{ID: f.personalID, PublicID: "org_0000000000009302", Slug: "own-9302", Name: "Own", IsPersonal: true},
	} {
		if err := store.SyncOrganizationMirror(ctx(), o); err != nil {
			t.Fatalf("sync org: %v", err)
		}
	}
	f.owner = mustUser(t, store, "acme-owner", "owner@example.com").ID
	f.member = mustUser(t, store, "acme-member", "member@example.com").ID
	for _, m := range []struct {
		org, user int64
		role      string
	}{{f.orgID, f.owner, "owner"}, {f.orgID, f.member, "admin"}, {f.personalID, f.member, "owner"}} {
		if err := store.SyncMembershipMirror(ctx(), m.org, m.user, m.role); err != nil {
			t.Fatalf("membership: %v", err)
		}
	}
	if err := store.SyncTeamOwner(ctx(), f.teamID, f.owner, f.orgID); err != nil {
		t.Fatalf("team owner: %v", err)
	}
	if err := store.SyncTeamMember(ctx(), f.teamID, f.member, f.orgID, "admin"); err != nil {
		t.Fatalf("team member: %v", err)
	}
	f.keyOrg, f.keyEarly, f.keyOwn = "raw-acme-live", "raw-acme-early", "raw-own"
	seedOrgKey(t, store, f.member, f.orgID, f.keyOrg)
	seedOrgKey(t, store, f.member, f.orgID, f.keyEarly)
	seedOrgKey(t, store, f.member, f.personalID, f.keyOwn)
	f.keyOrgID, f.keyEarlyID = keyID(t, store, f.keyOrg), keyID(t, store, f.keyEarly)
	// The member switched one org key off themselves before any of this.
	if _, ok, err := store.SetAPIKeyDisabled(ctx(), f.keyEarlyID, true); err != nil || !ok {
		t.Fatalf("owner disable: ok=%v err=%v", ok, err)
	}
	if err := store.SetActiveOrganization(ctx(), f.member, f.orgID); err != nil {
		t.Fatalf("set active org: %v", err)
	}
	return f
}

func hasPermissionAt(t *testing.T, store *Store, userID int64, scope, permission string) bool {
	t.Helper()
	snap, _, err := store.PermissionSnapshot(ctx(), strconv.FormatInt(userID, 10))
	if err != nil {
		t.Fatalf("permission snapshot: %v", err)
	}
	return snap.Permissions[scope][permission]
}

func TestMembershipDisableIsNoMembershipAndEnableRestoresOnlyItsKeys(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	orgScope, teamScope := scopeKey("org", f.orgID), scopeKey("team", f.teamID)
	if !hasPermissionAt(t, s, f.member, orgScope, "org.admin") || !hasPermissionAt(t, s, f.member, teamScope, "team.view") {
		t.Fatal("fixture: member should hold org.admin and team.view before the disable")
	}
	if !keyWorks(t, s, f.keyOrg) || !keyWorks(t, s, f.keyOwn) || keyWorks(t, s, f.keyEarly) {
		t.Fatal("fixture: org key and own key live, early key off")
	}

	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "admin", boolPtr(true)); err != nil {
		t.Fatalf("disable: %v", err)
	}

	// Keys: the org-bound key is refused at once, the personal-org key works,
	// the key the member disabled earlier keeps its own (NULL) reason.
	if keyWorks(t, s, f.keyOrg) {
		t.Fatal("org-bound key still admitted after the membership was disabled")
	}
	if !keyWorks(t, s, f.keyOwn) {
		t.Fatal("personal-org key refused: only keys bound to the disabling org may stop")
	}
	if d, r := keyState(t, s, f.keyOrgID); !d || r != apikey.DisabledReasonOrgMembershipDisabled {
		t.Fatalf("org key state = (%v, %q)", d, r)
	}
	if d, r := keyState(t, s, f.keyEarlyID); !d || r != "" {
		t.Fatalf("earlier-disabled key state = (%v, %q), want (true, \"\")", d, r)
	}

	// Scope: no org or team authority there, no switch, no active org.
	if hasPermissionAt(t, s, f.member, orgScope, "org.admin") {
		t.Fatal("disabled membership still resolves org.admin")
	}
	if hasPermissionAt(t, s, f.member, teamScope, "team.view") {
		t.Fatal("disabled membership still resolves team grants under the org")
	}
	if !hasPermissionAt(t, s, f.member, scopeKey("org", f.personalID), "org.admin") {
		t.Fatal("grants in the member's other org must be untouched")
	}
	scopes, err := s.ListPrincipalScopes(ctx(), f.member, "team", "team.view")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range append(scopes.ScopeIDs, scopes.AdminOrgIDs...) {
		if id == f.teamID || id == f.orgID {
			t.Fatalf("principal scopes still list %d: %+v", id, scopes)
		}
	}
	if member, err := s.IsOrgMember(ctx(), f.member, f.orgID); err != nil || member {
		t.Fatalf("IsOrgMember = %v, %v; want false", member, err)
	}
	if err := s.SetActiveOrganization(ctx(), f.member, f.orgID); !errors.Is(err, ErrNotOrgMember) {
		t.Fatalf("switch into the disabling org: err = %v, want ErrNotOrgMember", err)
	}
	orgs, err := s.ListUserOrganizations(ctx(), f.member)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orgs {
		if o.ID == f.orgID {
			t.Fatal("org switcher still lists the disabling org")
		}
	}
	u, _, _ := s.FindUserByID(ctx(), f.member)
	if u.ActiveOrganizationID == f.orgID {
		t.Fatal("active organization still points at the disabling org")
	}
	// The RBAC rows are kept for re-enable.
	if got := roleAtScope(t, s, f.member, "org", f.orgID); got != "admin" {
		t.Fatalf("org role row = %q, want admin kept", got)
	}

	// The member cannot re-arm the org key themselves.
	// (The store refuses with ErrDisabledByOrganization while the
	// membership is disabled, the same 409 the service answered before.)
	if _, ok, err := s.SetAPIKeyDisabled(ctx(), f.keyOrgID, false); !errors.Is(err, apikey.ErrDisabledByOrganization) || ok {
		t.Fatalf("owner re-enable of an org-disabled key: ok=%v err=%v, want refused", ok, err)
	}
	// A routine role write while disabled keeps the membership disabled.
	if err := s.SyncMembershipMirror(ctx(), f.orgID, f.member, "member"); err != nil {
		t.Fatalf("role write while disabled: %v", err)
	}
	if keyWorks(t, s, f.keyOrg) || hasPermissionAt(t, s, f.member, orgScope, "org.members.view") {
		t.Fatal("a role write re-enabled a disabled membership")
	}
	if member, err := s.IsOrgMember(ctx(), f.member, f.orgID); err != nil || member {
		t.Fatalf("after a role write while disabled IsOrgMember = %v, %v; want false (status must stay disabled)", member, err)
	}

	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "member", boolPtr(false)); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if !keyWorks(t, s, f.keyOrg) {
		t.Fatal("re-enable did not restore the key the disable turned off")
	}
	if keyWorks(t, s, f.keyEarly) {
		t.Fatal("re-enable turned on a key the member had disabled before")
	}
	if !hasPermissionAt(t, s, f.member, orgScope, "org.members.view") || !hasPermissionAt(t, s, f.member, teamScope, "team.view") {
		t.Fatal("re-enable did not restore the org and team grants")
	}
	if err := s.SetActiveOrganization(ctx(), f.member, f.orgID); err != nil {
		t.Fatalf("switch after re-enable: %v", err)
	}
}

func TestOrgMemberRemovalDisablesOnlyThatOrgsKeys(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	// Disable first, so removal must override the reversible reason.
	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "admin", boolPtr(true)); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if err := s.SyncOrgMemberRemoval(ctx(), f.orgID, f.member); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if keyWorks(t, s, f.keyOrg) {
		t.Fatal("org-bound key admitted after removal")
	}
	if !keyWorks(t, s, f.keyOwn) {
		t.Fatal("personal-org key refused after removal from another org")
	}
	if d, r := keyState(t, s, f.keyOrgID); !d || r != apikey.DisabledReasonOrgMembershipRemoved {
		t.Fatalf("org key after removal = (%v, %q), want org_membership_removed", d, r)
	}
	// The key the member had switched off themselves takes the permanent
	// reason too, so they cannot switch it back on after
	// leaving; its original disabled_at is kept.
	if d, r := keyState(t, s, f.keyEarlyID); !d || r != apikey.DisabledReasonOrgMembershipRemoved {
		t.Fatalf("earlier-disabled key after removal = (%v, %q), want org_membership_removed", d, r)
	}
	if _, ok, _ := s.SetAPIKeyDisabled(ctx(), f.keyEarlyID, false); ok {
		t.Fatal("the member re-enabled their own earlier-disabled key after removal")
	}
	// A re-invite re-enables nothing: removal keys stay off.
	if err := s.SyncMembershipMirrorState(ctx(), f.orgID, f.member, "member", boolPtr(false)); err != nil {
		t.Fatalf("re-add: %v", err)
	}
	if keyWorks(t, s, f.keyOrg) {
		t.Fatal("a removed membership's key came back on re-add")
	}
	if _, ok, _ := s.SetAPIKeyDisabled(ctx(), f.keyOrgID, false); ok {
		t.Fatal("the owner re-enabled a key removal disabled")
	}
}

func TestOrgMemberRemovalEndsSessionsInThatOrg(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	var sessionID, otherSession string
	for org, dst := range map[int64]*string{f.orgID: &sessionID, f.personalID: &otherSession} {
		if err := s.db.QueryRowContext(ctx(), `
INSERT INTO sessions (user_id, organization_id, session_hash, expires_at)
VALUES ($1, $2, md5(random()::text), now() + interval '1 hour') RETURNING id::text`, f.member, org).Scan(dst); err != nil {
			t.Fatalf("seed session: %v", err)
		}
	}
	if err := s.SyncOrgMemberRemoval(ctx(), f.orgID, f.member); err != nil {
		t.Fatalf("remove: %v", err)
	}
	for id, wantRevoked := range map[string]bool{sessionID: true, otherSession: false} {
		var revoked bool
		if err := s.db.QueryRowContext(ctx(), `SELECT revoked_at IS NOT NULL FROM sessions WHERE id::text = $1`, id).Scan(&revoked); err != nil {
			t.Fatal(err)
		}
		if revoked != wantRevoked {
			t.Fatalf("session %s revoked = %v, want %v", id, revoked, wantRevoked)
		}
	}
	u, _, _ := s.FindUserByID(ctx(), f.member)
	if u.ActiveOrganizationID == f.orgID {
		t.Fatal("active organization still points at the org the member was removed from")
	}
}

// A membership sync blocked behind another transaction's lock fails with
// lock_not_available within lock_timeout instead of hanging the outbox
// dispatcher. Deterministic: the blocker holds the membership row lock before
// the sync starts; the 30 s context bound only catches a hang.
func TestMembershipSyncFailsFastWhenBlocked(t *testing.T) {
	f := newDisableFixture(t)
	s := f.store
	blocker, err := s.db.BeginTx(ctx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(ctx(),
		`SELECT 1 FROM memberships WHERE organization_id = $1 AND user_id = $2 FOR UPDATE`, f.orgID, f.member); err != nil {
		t.Fatal(err)
	}

	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name, run := range map[string]func() error{
		"disable": func() error { return s.SyncMembershipMirrorState(c, f.orgID, f.member, "admin", boolPtr(true)) },
		"remove":  func() error { return s.SyncOrgMemberRemoval(c, f.orgID, f.member) },
		// The org transfer locks the membership rows
		// under the same lock_timeout.
		"transfer": func() error { return s.TransferOwnership(c, "org", f.orgID, f.owner, f.member, f.owner) },
		// The team transfer and the key re-enable take
		// the same membership lock under the same lock_timeout.
		"team transfer": func() error {
			return s.TransferOwnershipInOrg(c, "team", f.teamID, f.orgID, f.owner, f.member, f.owner)
		},
		"key enable": func() error { _, _, err := s.SetAPIKeyDisabled(c, f.keyEarlyID, false); return err },
	} {
		start := time.Now()
		err := run()
		var pqErr *pgconn.PgError
		if !errors.As(err, &pqErr) || pqErr.Code != "55P03" {
			t.Fatalf("%s while blocked: err = %v after %s, want SQLSTATE 55P03 (lock_not_available)", name, err, time.Since(start))
		}
	}
	if !keyWorks(t, s, f.keyOrg) {
		t.Fatal("a failed (blocked) sync still disabled the key")
	}
}
