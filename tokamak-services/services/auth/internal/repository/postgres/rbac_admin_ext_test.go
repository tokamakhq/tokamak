package postgres

import (
	"errors"
	"strconv"
	"testing"

	"tokamak/auth/internal/domain/rbac"
)

// TestRoleInheritanceResolution pins the ported hierarchy semantics: a
// custom role holds permissions ONLY via inheritance, and the closure makes
// them resolve in the snapshot, the bulk scope reads, and role details.
func TestRoleInheritanceResolution(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	// Custom roles are frozen since Phase 2a, but inheritance resolution must
	// keep working for rows predating the freeze until the tables drop — so
	// seed the role directly.
	custom := rbac.RoleDefinition{ID: seedCustomRoleDirect(t, store, "release-captain", "team")}
	teamAdminRoleID, err := store.systemRoleID(c, "team", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRoleInheritance(c, custom.ID, teamAdminRoleID); err != nil {
		t.Fatalf("add inheritance: %v", err)
	}

	// Cycle prevention: manager inheriting back from the custom role loops.
	second := rbac.RoleDefinition{ID: seedCustomRoleDirect(t, store, "release-deputy", "team")}
	if _, err := store.AddRoleInheritance(c, second.ID, custom.ID); err != nil {
		t.Fatalf("seed second inheritance edge: %v", err)
	}
	if _, err := store.AddRoleInheritance(c, custom.ID, second.ID); !errors.Is(err, ErrRoleHierarchyCycle) {
		t.Fatalf("cycle err = %v, want ErrRoleHierarchyCycle", err)
	}
	// Cross-scope inheritance is rejected.
	orgAdminID, err := store.systemRoleID(c, "org", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRoleInheritance(c, custom.ID, orgAdminID); !errors.Is(err, rbac.ErrInvalidScopeKind) {
		t.Fatalf("cross-scope err = %v, want ErrInvalidScopeKind", err)
	}

	// Assign the custom role and verify resolution end to end.
	captain := mustUser(t, store, "captain", "captain@example.com")
	scopeID := int64(300)
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(captain.ID, 10),
		RoleID:        custom.ID, ScopeKind: "team", ScopeID: &scopeID,
	}); err != nil {
		t.Fatalf("assign custom role: %v", err)
	}

	snap, _, err := store.PermissionSnapshot(c, strconv.FormatInt(captain.ID, 10))
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	// team.usage.view is a TEAM ADMIN grant in the team vocabulary.
	// (DB-backed tests only run with TOKAMAK_AUTH_TEST_DB_DSN set.)
	if !snap.Permissions["team:300"]["team.usage.view"] {
		t.Fatalf("custom role must inherit team admin grants in the snapshot; got %+v", snap.Permissions["team:300"])
	}
	scopes, err := store.ListPrincipalScopes(c, captain.ID, "team", "team.usage.view")
	if err != nil {
		t.Fatalf("principal scopes: %v", err)
	}
	if len(scopes.ScopeIDs) != 1 || scopes.ScopeIDs[0] != 300 {
		t.Fatalf("scope ids via inherited grant = %v, want [300]", scopes.ScopeIDs)
	}

	detail, err := store.GetRoleDetail(c, custom.ID)
	if err != nil {
		t.Fatalf("role detail: %v", err)
	}
	if len(detail.InheritsFrom) != 1 || detail.InheritsFrom[0].RoleID != teamAdminRoleID {
		t.Fatalf("inherits_from = %+v, want team admin", detail.InheritsFrom)
	}
	if len(detail.DirectPermissionIDs) != 0 || len(detail.EffectivePermissionIDs) == 0 {
		t.Fatalf("custom role: direct=%d effective=%d, want 0/many",
			len(detail.DirectPermissionIDs), len(detail.EffectivePermissionIDs))
	}

	// Detach the edge: the inherited access disappears.
	if err := store.DeleteRoleInheritance(c, custom.ID, teamAdminRoleID); err != nil {
		t.Fatalf("delete inheritance: %v", err)
	}
	snap, _, err = store.PermissionSnapshot(c, strconv.FormatInt(captain.ID, 10))
	if err != nil {
		t.Fatalf("snapshot after detach: %v", err)
	}
	if snap.Permissions["team:300"]["team.board.write"] {
		t.Fatalf("inherited grant must stop applying after edge removal")
	}
}

// TestTransferOwnershipAndAudit pins the atomic transfer and the audit
// trail the admin surfaces read.
func TestTransferOwnershipAndAudit(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	const teamID = 555

	founder := mustUser(t, store, "founder", "founder@example.com")
	successor := mustUser(t, store, "successor", "successor@example.com")

	if err := store.SyncTeamOwner(c, teamID, founder.ID, 0); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	if err := store.SyncTeamMember(c, teamID, successor.ID, 0, "member"); err != nil {
		t.Fatalf("add successor: %v", err)
	}

	// Only the current owner can be transferred from.
	// The team's organization comes from core (a team whose
	// organization auth cannot resolve is refused).
	const orgID = 5550
	if err := store.TransferOwnershipInOrg(c, "team", teamID, orgID, successor.ID, founder.ID, founder.ID); !errors.Is(err, rbac.ErrAssignmentNotFound) {
		t.Fatalf("transfer from non-owner err = %v, want ErrAssignmentNotFound", err)
	}
	if err := store.TransferOwnershipInOrg(c, "team", teamID, orgID, founder.ID, successor.ID, founder.ID); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if got := roleAtScope(t, store, successor.ID, "team", teamID); got != "owner" {
		t.Fatalf("successor role = %q, want owner", got)
	}
	if got := roleAtScope(t, store, founder.ID, "team", teamID); got != "admin" {
		t.Fatalf("founder role = %q, want admin (demoted)", got)
	}

	// A TEAM transfer must not touch org memberships. memberships.organization_id
	// is bound from scopeID, which is only an organization id at org scope — so
	// this block used to insert a membership for "organization 555", granting
	// the new owner OWNER of whatever unrelated org shared that number (and
	// 500ing where none existed). Nothing here should have written one.
	var strayMemberships int
	if err := store.db.QueryRowContext(c,
		`SELECT count(*) FROM memberships WHERE organization_id = $1`, teamID,
	).Scan(&strayMemberships); err != nil {
		t.Fatalf("count stray memberships: %v", err)
	}
	if strayMemberships != 0 {
		t.Fatalf("team transfer wrote %d membership row(s) for organization_id=%d; it must write none",
			strayMemberships, teamID)
	}
	// Platform transfer is refused.
	if err := store.TransferOwnership(c, "platform", 1, founder.ID, successor.ID, founder.ID); !errors.Is(err, rbac.ErrInvalidScopeKind) {
		t.Fatalf("platform transfer err = %v, want ErrInvalidScopeKind", err)
	}

	// The audit log recorded the mutations, newest first, filterable.
	page, err := store.ListAuditLog(c, AuditLogQuery{Action: "ownership.transfer"})
	if err != nil {
		t.Fatalf("audit list: %v", err)
	}
	if page.Total != 1 || len(page.Rows) != 1 {
		t.Fatalf("transfer audit rows = %d (total %d), want 1", len(page.Rows), page.Total)
	}
	if page.Rows[0].TargetKind != "team" || page.Rows[0].TargetID != teamID {
		t.Fatalf("audit target = %s/%d, want team/%d", page.Rows[0].TargetKind, page.Rows[0].TargetID, teamID)
	}
	all, err := store.ListAuditLog(c, AuditLogQuery{})
	if err != nil {
		t.Fatalf("audit list all: %v", err)
	}
	if all.Total < 3 { // assignment creates + transfer at minimum
		t.Fatalf("audit total = %d, want the membership writes recorded too", all.Total)
	}
}

// TestReassignPrincipalGrants pins the user-merge grant move: rows move to
// the surviving user, collisions are dropped not duplicated, idempotent.
func TestReassignPrincipalGrants(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	legacy := mustUser(t, store, "merge-legacy", "merge@example.com")
	survivor := mustUser(t, store, "merge-survivor", "merge2@example.com")

	if err := store.SyncTeamOwner(c, 800, legacy.ID, 0); err != nil {
		t.Fatalf("seed legacy team grant: %v", err)
	}
	// Collision: both hold manager on team 801.
	if err := store.SyncTeamOwner(c, 801, survivor.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncTeamMember(c, 801, legacy.ID, 0, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncTeamOwner(c, 802, survivor.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncTeamMember(c, 802, survivor.ID, 0, "admin"); err != nil {
		t.Fatal(err)
	}
	// survivor is owner of 802 (member sync doesn't demote) — give legacy a
	// non-colliding manager grant at 803 instead for the move count.
	if err := store.SyncTeamOwner(c, 803, legacy.ID, 0); err != nil {
		t.Fatal(err)
	}

	moved, err := store.ReassignPrincipalGrants(c, legacy.ID, survivor.ID)
	if err != nil {
		t.Fatalf("reassign: %v", err)
	}
	if moved < 2 {
		t.Fatalf("moved = %d, want at least the team 800/803 owner grants", moved)
	}
	if got := roleAtScope(t, store, survivor.ID, "team", 800); got != "owner" {
		t.Fatalf("survivor team 800 role = %q, want owner", got)
	}
	if got := roleAtScope(t, store, legacy.ID, "team", 800); got != "" {
		t.Fatalf("legacy must hold nothing after reassign, got %q", got)
	}
	// Idempotent re-run.
	moved, err = store.ReassignPrincipalGrants(c, legacy.ID, survivor.ID)
	if err != nil || moved != 0 {
		t.Fatalf("re-run moved=%d err=%v, want 0/nil", moved, err)
	}
}
