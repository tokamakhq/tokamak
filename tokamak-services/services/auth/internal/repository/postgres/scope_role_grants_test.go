package postgres

import (
	"errors"
	"strconv"
	"testing"

	"tokamak/auth/internal/domain/rbac"
)

// TestScopeRoleGrantsAndSnapshot pins the entity-attached grant semantics
// ported from core: a grant binds a role to a scope and every member of the
// scope inherits it via the permission snapshot; platform grants apply to
// everyone; the snapshot also carries the new-user platform Member baseline.
func TestScopeRoleGrantsAndSnapshot(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	alice := mustUser(t, store, "srg-alice", "srg-alice@example.com")
	bob := mustUser(t, store, "srg-bob", "srg-bob@example.com")

	// New-user baseline: every principal is born a platform Member.
	snap, _, err := store.PermissionSnapshot(c, strconv.FormatInt(alice.ID, 10))
	if err != nil {
		t.Fatalf("baseline snapshot: %v", err)
	}
	if !snap.Permissions["platform:"]["platform.organization.view"] {
		t.Fatalf("new user must hold the platform Member baseline; got %+v", snap.Permissions)
	}

	// Team roster: alice on team 77 as manager; bob not on the team.
	if err := store.SyncTeamOwner(c, 77, bob.ID, 0); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if err := store.SyncTeamMember(c, 77, alice.ID, 0, "member"); err != nil {
		t.Fatalf("add alice: %v", err)
	}

	// Attach the team admin role to team 77: every member inherits it.
	adminRoleID, err := store.systemRoleID(c, "team", "admin")
	if err != nil {
		t.Fatalf("resolve team admin role: %v", err)
	}
	// Attaching a SYSTEM role to a scope is refused since Phase 2 (see
	// TestRoleModelIsFrozen). Resolving and detaching rows that predate the
	// freeze must still work until Phase 7 drops the table — which is what
	// this test covers — so the grant is seeded directly.
	scopeID := int64(77)
	grantPublicID := seedScopeRoleGrantDirect(t, store, "team", scopeID, adminRoleID)

	snap, _, err = store.PermissionSnapshot(c, strconv.FormatInt(alice.ID, 10))
	if err != nil {
		t.Fatalf("snapshot after grant: %v", err)
	}
	// team.admin, not team.members.remove: this migration deletes the latter as
	// unenforced, and openTestStore runs the real migrations — so asserting a
	// deleted string here fails for anyone with TOKAMAK_AUTH_TEST_DB_DSN set.
	if !snap.Permissions["team:77"]["team.admin"] {
		t.Fatalf("team member must inherit the entity-attached admin grant; got %+v", snap.Permissions["team:77"])
	}

	// A non-member does not inherit a scoped grant.
	outsider := mustUser(t, store, "srg-outsider", "srg-outsider@example.com")
	snap, _, err = store.PermissionSnapshot(c, strconv.FormatInt(outsider.ID, 10))
	if err != nil {
		t.Fatalf("outsider snapshot: %v", err)
	}
	if snap.Permissions["team:77"] != nil {
		t.Fatalf("outsider must not inherit scoped grants; got %+v", snap.Permissions["team:77"])
	}

	// Role/scope mismatch is rejected.
	orgRoleID, err := store.systemRoleID(c, "org", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachScopeRole(c, AttachScopeRoleInput{
		ScopeKind: "team", ScopeID: &scopeID, RoleID: orgRoleID,
	}); !errors.Is(err, rbac.ErrInvalidScopeKind) {
		t.Fatalf("mismatched role scope err = %v, want ErrInvalidScopeKind", err)
	}

	// Detach removes the inherited permissions.
	if err := store.DetachScopeRole(c, grantPublicID); err != nil {
		t.Fatalf("detach: %v", err)
	}
	snap, _, err = store.PermissionSnapshot(c, strconv.FormatInt(alice.ID, 10))
	if err != nil {
		t.Fatalf("snapshot after detach: %v", err)
	}
	if snap.Permissions["team:77"]["team.admin"] {
		t.Fatalf("detached grant must stop applying")
	}
	if err := store.DetachScopeRole(c, grantPublicID); !errors.Is(err, rbac.ErrAssignmentNotFound) {
		t.Fatalf("double detach err = %v, want ErrAssignmentNotFound", err)
	}
}

// TestSweepExpiredGrantsOwnerFloor pins the sweep's R8 guard: an expired
// assignment is hygiene-deleted unless it is the scope's last owner, in
// which case it is kept (inert) and reported so operators transfer
// ownership instead of losing the owner of record silently.
func TestSweepExpiredGrantsOwnerFloor(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	carol := mustUser(t, store, "sweep-carol", "sweep-carol@example.com")
	dave := mustUser(t, store, "sweep-dave", "sweep-dave@example.com")
	erin := mustUser(t, store, "sweep-erin", "sweep-erin@example.com")

	const teamID = int64(501)
	if err := store.SyncTeamOwner(c, teamID, carol.ID, 0); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if err := store.SyncTeamMember(c, teamID, dave.ID, 0, "member"); err != nil {
		t.Fatalf("seed member: %v", err)
	}

	// Expire both team assignments behind the store's back.
	if _, err := store.db.ExecContext(c, `
UPDATE rbac_assignments SET expires_at = now() - interval '1 hour'
WHERE principal_kind = 'user' AND principal_id IN ($1, $2)
  AND scope_kind = 'team' AND scope_id = $3`,
		strconv.FormatInt(carol.ID, 10), strconv.FormatInt(dave.ID, 10), teamID); err != nil {
		t.Fatalf("expire assignments: %v", err)
	}

	swept, skipped, err := store.SweepExpiredGrants(c)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if swept < 1 {
		t.Fatalf("sweep must remove dave's expired manager assignment; swept = %d", swept)
	}
	if skipped != 1 {
		t.Fatalf("sweep must keep carol's last-owner assignment; skipped = %d", skipped)
	}
	var carolRows int
	if err := store.db.QueryRowContext(c, `
SELECT COUNT(*) FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'team' AND scope_id = $2`,
		strconv.FormatInt(carol.ID, 10), teamID).Scan(&carolRows); err != nil {
		t.Fatalf("count carol rows: %v", err)
	}
	if carolRows != 1 {
		t.Fatalf("carol's expired owner row must survive the sweep; rows = %d", carolRows)
	}

	// A second live owner releases the floor: the expired row sweeps away.
	// Owner is no longer directly assignable, but a second live owner is the
	// state that lets the expired row sweep, so seed it directly.
	seedOwnerAssignmentDirect(t, store, erin.ID, "team", teamID)

	swept, skipped, err = store.SweepExpiredGrants(c)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if swept != 1 || skipped != 0 {
		t.Fatalf("with another live owner the expired owner row must sweep; swept = %d skipped = %d", swept, skipped)
	}
}
