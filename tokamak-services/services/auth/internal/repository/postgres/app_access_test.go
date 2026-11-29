package postgres

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/appaccess"
	"tokamak/auth/internal/domain/mcpgrant"
)

func eventKinds(events []appaccess.Event) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

func readAll(t *testing.T, store *Store, orgID int64, after appaccess.Cursor) ([]appaccess.Event, appaccess.Cursor) {
	t.Helper()
	events, next, err := store.ListEvents(ctx(), orgID, "org", after, 500)
	if err != nil {
		t.Fatalf("list events: %v", err)
	}
	return events, next
}

func verifiedHuman(t *testing.T, store *Store, subject, email string) int64 {
	t.Helper()
	u := mustUser(t, store, subject, email)
	if _, err := store.db.ExecContext(ctx(), `UPDATE users SET email_verified = true, principal_kind = 'human' WHERE id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}
	return u.ID
}

// TestIdentityEventsFeed pins the change feed: every membership, role,
// account and application change is written by trigger in the change's own
// transaction, scoped to each organization it concerns, in commit-safe order.
func TestIdentityEventsFeed(t *testing.T) {
	store := openTestStore(t)
	a := seedOrg(t, store, "feed-a", false)
	b := seedOrg(t, store, "feed-b", false)
	u := verifiedHuman(t, store, "feed-u", "feed-u@example.com")
	seedMembership(t, store, a, u, "active")
	seedMembership(t, store, b, u, "active")
	if err := store.SetApplicationEnabled(ctx(), a, "example-app", true, u); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx(), `UPDATE memberships SET role_name = 'member' WHERE organization_id = $1 AND user_id = $2`, a, u); err != nil {
		t.Fatal(err)
	}
	var roleID int64
	if err := store.db.QueryRowContext(ctx(), `SELECT id FROM rbac_role_definitions WHERE scope_kind = 'org' ORDER BY id LIMIT 1`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	assignment := newRBACPublicID("rba")
	if _, err := store.db.ExecContext(ctx(), `INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
 VALUES ($1, 'user', $2, $3, 'org', $4, $4)`, assignment, strconv.FormatInt(u, 10), roleID, a); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx(), `DELETE FROM rbac_assignments WHERE public_id = $1`, assignment); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetUserDisabled(ctx(), u, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetUserDisabled(ctx(), u, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx(), `DELETE FROM memberships WHERE organization_id = $1 AND user_id = $2`, a, u); err != nil {
		t.Fatal(err)
	}

	events, end := readAll(t, store, a, appaccess.Cursor{})
	want := []string{"membership.added", "application.enabled", "membership.role_changed", "role.granted", "role.revoked", "user.suspended", "user.restored", "membership.removed"}
	if got := eventKinds(events); !slices.Equal(got, want) {
		t.Fatalf("org a events = %v, want %v", got, want)
	}
	var publicID string
	_ = store.db.QueryRowContext(ctx(), `SELECT public_id FROM users WHERE id = $1`, u).Scan(&publicID)
	if events[0].UserID != publicID || events[2].Data["role"] != "member" || events[2].Data["previous_role"] != "admin" {
		t.Fatalf("event payloads: %+v", events[:3])
	}
	// Org b sees only what concerns it: the person joined, was suspended and
	// restored. Nothing from org a leaks.
	if got := eventKinds(func() []appaccess.Event { e, _ := readAll(t, store, b, appaccess.Cursor{}); return e }()); !slices.Equal(got, []string{"membership.added", "user.suspended", "user.restored"}) {
		t.Fatalf("org b events = %v", got)
	}
	// Paging resumes exactly after the cursor.
	first, _, _ := store.ListEvents(ctx(), a, "org", appaccess.Cursor{}, 3)
	rest, _ := readAll(t, store, a, mustCursor(t, first[2].Cursor))
	if got := eventKinds(append(first, rest...)); !slices.Equal(got, want) {
		t.Fatalf("paged = %v", got)
	}
	if more, _ := readAll(t, store, a, end); len(more) != 0 {
		t.Fatalf("events after the end: %v", eventKinds(more))
	}

	// A change whose transaction is still open holds back every later
	// change, so a cursor can never pass it.
	slow, err := store.db.BeginTx(ctx(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Rollback() }()
	if _, err := slow.ExecContext(ctx(), `INSERT INTO memberships (organization_id, user_id, role_name, status) VALUES ($1, $2, 'member', 'active')`, a, u); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx(), `UPDATE organizations SET archived_at = now() WHERE id = $1`, a); err != nil {
		t.Fatal(err)
	}
	if held, _ := readAll(t, store, a, end); len(held) != 0 {
		t.Fatalf("served past an open transaction: %v", eventKinds(held))
	}
	if err := slow.Commit(); err != nil {
		t.Fatal(err)
	}
	after, _ := readAll(t, store, a, end)
	if got := eventKinds(after); !slices.Equal(got, []string{"membership.added", "organization.archived"}) {
		t.Fatalf("after commit = %v, want the slow change first", got)
	}

	// Pruning raises the floor: a cursor below it must start again.
	if _, err := store.db.ExecContext(ctx(), `UPDATE identity_events SET created_at = now() - interval '40 days' WHERE organization_id = $1 AND id <= $2`, a, events[3].ID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.PruneEvents(ctx(), time.Now().Add(-30*24*time.Hour)); err != nil || n != 4 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if _, _, err := store.ListEvents(ctx(), a, "org", appaccess.Cursor{}, 10); !errors.Is(err, appaccess.ErrCursorExpired) {
		t.Fatalf("cursor below the floor: %v", err)
	}
	if _, _, err := store.ListEvents(ctx(), a, "org", end, 10); err != nil {
		t.Fatalf("cursor above the floor: %v", err)
	}
	position, err := store.FeedPosition(ctx())
	if err != nil || position.TxID == 0 {
		t.Fatalf("feed position: %+v %v", position, err)
	}
}

func mustCursor(t *testing.T, raw string) appaccess.Cursor {
	t.Helper()
	c, err := appaccess.ParseCursor(raw)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestApplicationAccessLifecycle covers enablement, directory tokens,
// delegations and eligibility facts, and that disabling an application
// revokes what was issued under it.
func TestApplicationAccessLifecycle(t *testing.T) {
	store := openTestStore(t)
	on := seedOrg(t, store, "apps-on", false)
	off := seedOrg(t, store, "apps-off", false)
	archived := seedOrg(t, store, "apps-archived", false)
	alice := verifiedHuman(t, store, "apps-alice", "alice@apps.example")
	bob := verifiedHuman(t, store, "apps-bob", "bob@apps.example")
	seedMembership(t, store, on, alice, "active")
	seedMembership(t, store, off, alice, "active")
	seedMembership(t, store, archived, alice, "active")
	now := time.Now().UTC()

	if err := store.SetApplicationEnabled(ctx(), on, "example-app", true, alice); err != nil {
		t.Fatal(err)
	}
	if err := store.SetApplicationEnabled(ctx(), archived, "example-app", true, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx(), `UPDATE organizations SET archived_at = now() WHERE id = $1`, archived); err != nil {
		t.Fatal(err)
	}
	if err := store.SetApplicationEnabled(ctx(), archived, "example-app", false, alice); !errors.Is(err, appaccess.ErrForbidden) {
		t.Fatalf("changing an archived organization: %v", err)
	}

	facts, err := store.EligibilityFacts(ctx(), alice, "example-app", "")
	if err != nil || len(facts) != 3 {
		t.Fatalf("facts: %+v %v", facts, err)
	}
	byOrg := map[int64]appaccess.OrganizationFacts{}
	for _, f := range facts {
		byOrg[f.OrganizationID] = f
	}
	if !byOrg[on].ApplicationOn || byOrg[off].ApplicationOn || !byOrg[archived].Archived || byOrg[on].MembershipID == 0 {
		t.Fatalf("facts by org: %+v", byOrg)
	}
	if only, _ := store.EligibilityFacts(ctx(), bob, "example-app", "org_apps-on"); len(only) != 0 {
		t.Fatalf("a non-member got facts: %+v", only)
	}

	// Directory tokens: only while enabled, capped, resolvable while live.
	newToken := func(org int64, hash string) (appaccess.DirectoryToken, error) {
		return store.CreateDirectoryToken(ctx(), appaccess.DirectoryToken{ID: uuid.NewString(), OrganizationID: org, ApplicationID: "example-app",
			Name: "sync", TokenHash: hash, CreatedBy: alice, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
	}
	if _, err := newToken(off, "h-off"); !errors.Is(err, appaccess.ErrNotEnabled) {
		t.Fatalf("token for a disabled application: %v", err)
	}
	for i := 0; i < appaccess.MaxActiveDirectoryTokens; i++ {
		if _, err := newToken(on, "h-"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := newToken(on, "h-over"); !errors.Is(err, appaccess.ErrTokenLimit) {
		t.Fatalf("over the cap: %v", err)
	}
	if token, org, err := store.ResolveDirectoryToken(ctx(), "h-0", now); err != nil || token.OrganizationID != on || org != "org_apps-on" {
		t.Fatalf("resolve: %+v %q %v", token, org, err)
	}
	tokens, _ := store.ListDirectoryTokens(ctx(), on)
	if err := store.RevokeDirectoryToken(ctx(), on, tokens[len(tokens)-1].ID, alice); err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeDirectoryToken(ctx(), off, tokens[0].ID, alice); !errors.Is(err, appaccess.ErrNotFound) {
		t.Fatalf("revoke through another organization: %v", err)
	}

	// Delegations: members only, application enabled, one live each.
	delegate := func(org, user int64) (appaccess.Delegation, error) {
		return store.CreateDelegation(ctx(), appaccess.Delegation{ID: uuid.NewString(), OrganizationID: org, UserID: user, ApplicationID: "example-app",
			Scopes: []string{"tokamak.usage.read"}, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)})
	}
	if _, err := delegate(on, bob); !errors.Is(err, appaccess.ErrNotMember) {
		t.Fatalf("non-member delegation: %v", err)
	}
	if _, err := delegate(off, alice); !errors.Is(err, appaccess.ErrNotEnabled) {
		t.Fatalf("delegation to a disabled application: %v", err)
	}
	first, err := delegate(on, alice)
	if err != nil {
		t.Fatal(err)
	}
	second, err := delegate(on, alice)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := store.ListDelegations(ctx(), alice)
	if len(listed) != 2 || listed[0].ID != second.ID || listed[0].Status != "active" || listed[1].Status != "revoked" {
		t.Fatalf("a new delegation replaces the live one: %+v (first %s)", listed, first.ID)
	}
	var alicePublic string
	_ = store.db.QueryRowContext(ctx(), `SELECT public_id FROM users WHERE id = $1`, alice).Scan(&alicePublic)
	member, err := store.ResolveDelegatedMember(ctx(), on, "example-app", alicePublic, now)
	if err != nil || member.UserID != alice || member.DelegationID != second.ID || !slices.Equal(member.Scopes, []string{"tokamak.usage.read"}) {
		t.Fatalf("delegated member: %+v %v", member, err)
	}
	if _, err := store.ResolveDelegatedMember(ctx(), on, "reports", alicePublic, now); !errors.Is(err, mcpgrant.ErrDelegation) {
		t.Fatalf("another application: %v", err)
	}

	// Disabling the application revokes its tokens and delegations at once.
	if err := store.SetApplicationEnabled(ctx(), on, "example-app", false, alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ResolveDirectoryToken(ctx(), "h-0", now); !errors.Is(err, appaccess.ErrForbidden) {
		t.Fatalf("token after disable: %v", err)
	}
	if _, err := store.ResolveDelegatedMember(ctx(), on, "example-app", alicePublic, now); !errors.Is(err, mcpgrant.ErrDelegation) {
		t.Fatalf("delegation after disable: %v", err)
	}
	events, _ := readAll(t, store, on, appaccess.Cursor{})
	kinds := eventKinds(events)
	for _, k := range []string{"application.disabled", "credential.revoked", "delegation.revoked", "delegation.granted", "credential.issued"} {
		if !slices.Contains(kinds, k) {
			t.Fatalf("missing %s in %v", k, kinds)
		}
	}
	// Re-enabling does not resurrect what was revoked.
	if err := store.SetApplicationEnabled(ctx(), on, "example-app", true, alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ResolveDirectoryToken(ctx(), "h-0", now); !errors.Is(err, appaccess.ErrForbidden) {
		t.Fatalf("token resurrected: %v", err)
	}

	// The member snapshot: humans with an active membership, by id.
	page, err := store.ListMembers(ctx(), on, 0, 10)
	if err != nil || len(page) != 1 || page[0].UserID != alicePublic || page[0].AccountState != "active" || page[0].Email != "alice@apps.example" {
		t.Fatalf("members: %+v %v", page, err)
	}
	if _, err := store.SetUserDisabled(ctx(), alice, true); err != nil {
		t.Fatal(err)
	}
	if page, _ := store.ListMembers(ctx(), on, 0, 10); page[0].AccountState != "suspended" {
		t.Fatalf("suspended member: %+v", page)
	}
}
