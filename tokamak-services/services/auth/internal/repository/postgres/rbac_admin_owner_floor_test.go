package postgres

import (
	"errors"
	"fmt"
	"strconv"
	"testing"

	"tokamak/auth/internal/domain/rbac"
)

// ownerAssignmentPublicID returns the public id of the user's org-scope
// assignment, which SyncMembershipMirror creates as a side effect.
func ownerAssignmentPublicID(t *testing.T, store *Store, userID, orgID int64) string {
	t.Helper()
	assignments, err := store.ListAssignments(ctx(), rbac.PrincipalKindUser,
		strconv.FormatInt(userID, 10), "org", orgID)
	if err != nil {
		t.Fatalf("list assignments: %v", err)
	}
	if len(assignments) != 1 {
		t.Fatalf("assignments at org %d = %d, want 1", orgID, len(assignments))
	}
	return assignments[0].PublicID
}

// TestRevokeOrgOwnerFloor pins the scoped owner floor (R8) on the RBAC-admin
// revoke path.
//
// Before this test's fix, Store.Revoke checked a floor only when
// scope_kind == "platform" and deleted org- and team-scope assignments
// unconditionally. Because core authorizes an org-scope revoke for anyone
// holding org.admin at that org (handlers/rbac/authority.go), an org admin
// could strip their own organization's last owner through the very API R8
// tells callers to use, leaving the org with no owner and no transfer path.
// membership_sync's removePrincipalAtScope guarded only the *membership
// removal* route; this covers the RBAC-admin route with the same semantics.
func TestRevokeOrgOwnerFloor(t *testing.T) {
	store := openTestStore(t)
	const orgID = 21

	if err := store.SyncOrganizationMirror(ctx(), OrgMirror{ID: orgID, PublicID: "org_test21", Slug: "t21", Name: "Org TwentyOne"}); err != nil {
		t.Fatalf("sync org: %v", err)
	}
	ownerU := mustUser(t, store, "floor-owner", "floor-owner@example.com")
	secondU := mustUser(t, store, "floor-second", "floor-second@example.com")

	if err := store.SyncMembershipMirror(ctx(), orgID, ownerU.ID, "owner"); err != nil {
		t.Fatalf("owner membership: %v", err)
	}

	ownerAssignment := ownerAssignmentPublicID(t, store, ownerU.ID, orgID)

	// The org's only owner cannot be revoked through the admin path.
	if err := store.Revoke(ctx(), ownerAssignment); !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("revoke last org owner err = %v, want ErrScopeOwnerFloor", err)
	}

	// Still there — the refusal must not have deleted anything.
	if got := roleAtScope(t, store, ownerU.ID, "org", orgID); got != "owner" {
		t.Fatalf("owner role after refused revoke = %q, want owner", got)
	}

	// With a second owner present the floor is satisfied and the revoke lands.
	if err := store.SyncMembershipMirror(ctx(), orgID, secondU.ID, "owner"); err != nil {
		t.Fatalf("second owner membership: %v", err)
	}
	if err := store.Revoke(ctx(), ownerAssignment); err != nil {
		t.Fatalf("revoke owner with a second owner present: %v", err)
	}
	if got := roleAtScope(t, store, ownerU.ID, "org", orgID); got != "" {
		t.Fatalf("role after successful revoke = %q, want none", got)
	}
}

// TestOrgRoleSyncOwnerFloor pins the floor on the third path: the roster sync
// that *replaces* an org assignment. It deletes the prior grant outright, so a
// roster demotion of the last owner (owner -> member) would orphan the org
// without ever calling the membership-removal path that R8's floor lived in.
//
// Ownership transfer is unaffected: it promotes the incoming owner first, so a
// second live owner exists by the time the outgoing one is demoted.
func TestOrgRoleSyncOwnerFloor(t *testing.T) {
	store := openTestStore(t)
	const orgID = 22

	if err := store.SyncOrganizationMirror(ctx(), OrgMirror{ID: orgID, PublicID: "org_test22", Slug: "t22", Name: "Org TwentyTwo"}); err != nil {
		t.Fatalf("sync org: %v", err)
	}
	ownerU := mustUser(t, store, "sync-owner", "sync-owner@example.com")
	otherU := mustUser(t, store, "sync-other", "sync-other@example.com")

	if err := store.SyncMembershipMirror(ctx(), orgID, ownerU.ID, "owner"); err != nil {
		t.Fatalf("owner membership: %v", err)
	}

	// Demoting the sole owner through the roster is refused.
	if err := store.SyncMembershipMirror(ctx(), orgID, ownerU.ID, "member"); !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("demote last org owner err = %v, want ErrScopeOwnerFloor", err)
	}
	if got := roleAtScope(t, store, ownerU.ID, "org", orgID); got != "owner" {
		t.Fatalf("role after refused demotion = %q, want owner", got)
	}

	// Promote-then-demote (the transfer shape) succeeds.
	if err := store.SyncMembershipMirror(ctx(), orgID, otherU.ID, "owner"); err != nil {
		t.Fatalf("promote second owner: %v", err)
	}
	if err := store.SyncMembershipMirror(ctx(), orgID, ownerU.ID, "member"); err != nil {
		t.Fatalf("demote after transfer: %v", err)
	}
	if got := roleAtScope(t, store, ownerU.ID, "org", orgID); got != "member" {
		t.Fatalf("role after transfer demotion = %q, want member", got)
	}
}

// TestOrgRoleSyncOwnerFloorConcurrent is the regression test for the race a
// review caught on this PR.
//
// The first version of the org_sync floor check was a plain SELECT EXISTS.
// That reads like the locked version and is not equivalent: under READ
// COMMITTED, two sessions demoting the org's last two owners each run their
// check before the other commits, each sees the other as "remaining", and both
// proceed — leaving the org with no owner at all.
//
// removePrincipalAtScope documented exactly this hazard and used FOR UPDATE;
// the new copy dropped it. All three paths now share lockScopeOwners, so the
// lock cannot be omitted by one of them again.
//
// With the lock, one demotion wins and the other trips the floor.
func TestOrgRoleSyncOwnerFloorConcurrent(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	for round := 0; round < 3; round++ {
		orgID := int64(9300 + round)
		if err := store.SyncOrganizationMirror(c, OrgMirror{
			ID: orgID, PublicID: fmt.Sprintf("org_race_%d", round),
			Slug: fmt.Sprintf("race%d", round), Name: "Race Org",
		}); err != nil {
			t.Fatalf("sync org: %v", err)
		}
		a := mustUser(t, store, fmt.Sprintf("org-race-a-%d", round), fmt.Sprintf("org-race-a-%d@example.com", round))
		b := mustUser(t, store, fmt.Sprintf("org-race-b-%d", round), fmt.Sprintf("org-race-b-%d@example.com", round))
		for _, u := range []int64{a.ID, b.ID} {
			if err := store.SyncMembershipMirror(c, orgID, u, "owner"); err != nil {
				t.Fatalf("seed owner: %v", err)
			}
		}

		errs := make(chan error, 2)
		start := make(chan struct{})
		for _, uid := range []int64{a.ID, b.ID} {
			go func(userID int64) {
				<-start
				errs <- store.SyncMembershipMirror(c, orgID, userID, "member")
			}(uid)
		}
		close(start)

		var floorErrs, nilErrs int
		for i := 0; i < 2; i++ {
			switch err := <-errs; {
			case err == nil:
				nilErrs++
			case errors.Is(err, rbac.ErrScopeOwnerFloor):
				floorErrs++
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if nilErrs != 1 || floorErrs != 1 {
			t.Fatalf("round %d: demotions succeeded=%d refused=%d, want exactly 1 of each",
				round, nilErrs, floorErrs)
		}

		// The org must still have an owner.
		var owners int
		if err := store.db.QueryRowContext(c, `
SELECT count(*) FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.scope_kind = 'org' AND a.scope_id = $1 AND r.name = 'owner'`, orgID).Scan(&owners); err != nil {
			t.Fatalf("count owners: %v", err)
		}
		if owners != 1 {
			t.Fatalf("round %d: owners left = %d, want 1", round, owners)
		}
	}
}

// TestOwnerFloorIgnoresUnusableOwners pins the attack the floor was open to:
// satisfying it with a principal nobody can log in as.
//
// The floor's purpose is that SOMEBODY can still administer the scope. Counting
// assignment rows alone let that be defeated through the check rather than
// around it — leave a second "owner" whose account is suspended, revoke the
// real one, and the count reports an owner remaining while the org is in
// practice ownerless.
func TestOwnerFloorIgnoresUnusableOwners(t *testing.T) {
	store := openTestStore(t)
	const orgID = 77

	if err := store.SyncOrganizationMirror(ctx(), OrgMirror{
		ID: orgID, PublicID: "org_test77", Slug: "t77", Name: "Org SeventySeven"}); err != nil {
		t.Fatalf("sync org: %v", err)
	}
	realU := mustUser(t, store, "floor-real", "floor-real@example.com")
	deadU := mustUser(t, store, "floor-dead", "floor-dead@example.com")

	for _, u := range []int64{realU.ID, deadU.ID} {
		if err := store.SyncMembershipMirror(ctx(), orgID, u, "owner"); err != nil {
			t.Fatalf("owner membership %d: %v", u, err)
		}
	}

	// Two live owners: the floor is satisfied and a revoke would land. Suspend
	// one and it must stop counting.
	if _, err := store.db.ExecContext(ctx(),
		`UPDATE users SET disabled_at = now() WHERE id = $1`, deadU.ID); err != nil {
		t.Fatalf("disable second owner: %v", err)
	}

	realAssignment := ownerAssignmentPublicID(t, store, realU.ID, orgID)
	if err := store.Revoke(ctx(), realAssignment); !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("revoke with only a DISABLED owner remaining err = %v, want ErrScopeOwnerFloor "+
			"— a suspended account cannot administer the org, so it is not a floor", err)
	}

	// Re-enable, and the same revoke is allowed: the predicate is liveness, not
	// a blanket refusal.
	if _, err := store.db.ExecContext(ctx(),
		`UPDATE users SET disabled_at = NULL WHERE id = $1`, deadU.ID); err != nil {
		t.Fatalf("re-enable second owner: %v", err)
	}
	if err := store.Revoke(ctx(), realAssignment); err != nil {
		t.Fatalf("revoke with a live second owner present: %v", err)
	}
}

// TestDeleteRoleCannotEmptyThePlatformFloor pins the third path into the floor.
//
// Revoke checks it. DeleteRole did not, and deleting a role cascades its
// assignments — so the floor could be emptied by a sequence in which every
// individual step was allowed:
//
//  1. create a custom platform role carrying admin.workspace.manage
//  2. assign it (now two platform admins)
//  3. revoke the system Owner — permitted, the custom role holds the floor
//  4. delete the custom role — nobody can administer the deployment
func TestDeleteRoleCannotEmptyThePlatformFloor(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "floor-delete", "floor-delete@example.com")

	var roleID int64
	if err := store.db.QueryRowContext(c, `
INSERT INTO rbac_role_definitions (public_id, name, display_name, scope_kind, is_system)
VALUES ($1, 'only_admin_role', 'Only Admin Role', 'platform', false) RETURNING id`,
		newRBACPublicID("role")).Scan(&roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	if _, err := store.db.ExecContext(c, `
INSERT INTO rbac_role_grants (role_id, permission_id)
SELECT $1, id FROM rbac_permission_catalog WHERE name = 'admin.workspace.manage'`, roleID); err != nil {
		t.Fatalf("grant floor permission: %v", err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        roleID,
		ScopeKind:     "platform",
	}); err != nil {
		t.Fatalf("assign custom platform role: %v", err)
	}

	// This role is now the deployment's only platform administrator. Deleting
	// it would cascade that assignment away.
	if err := store.DeleteRole(c, roleID); !errors.Is(err, rbac.ErrLastPlatformAdminFloor) {
		t.Fatalf("delete of the only floor-holding role err = %v, want ErrLastPlatformAdminFloor", err)
	}

	// With a second, independent platform admin the delete is allowed again —
	// the check is "would this empty the floor", not "is this role special".
	second := mustUser(t, store, "floor-delete-2", "floor-delete-2@example.com")
	var otherRoleID int64
	if err := store.db.QueryRowContext(c, `
INSERT INTO rbac_role_definitions (public_id, name, display_name, scope_kind, is_system)
VALUES ($1, 'second_admin_role', 'Second Admin Role', 'platform', false) RETURNING id`,
		newRBACPublicID("role")).Scan(&otherRoleID); err != nil {
		t.Fatalf("seed second role: %v", err)
	}
	if _, err := store.db.ExecContext(c, `
INSERT INTO rbac_role_grants (role_id, permission_id)
SELECT $1, id FROM rbac_permission_catalog WHERE name = 'admin.workspace.manage'`, otherRoleID); err != nil {
		t.Fatalf("grant second floor permission: %v", err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(second.ID, 10),
		RoleID:        otherRoleID,
		ScopeKind:     "platform",
	}); err != nil {
		t.Fatalf("assign second platform role: %v", err)
	}
	if err := store.DeleteRole(c, roleID); err != nil {
		t.Fatalf("delete with another platform admin present: %v", err)
	}
}

// TestReplaceRoleGrantsCannotEmptyThePlatformFloor pins the quieter sibling of
// the DeleteRole path. Nothing is deleted: the assignments survive and simply
// stop conferring administration.
func TestReplaceRoleGrantsCannotEmptyThePlatformFloor(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	user := mustUser(t, store, "floor-strip", "floor-strip@example.com")

	var roleID int64
	if err := store.db.QueryRowContext(c, `
INSERT INTO rbac_role_definitions (public_id, name, display_name, scope_kind, is_system)
VALUES ($1, 'strippable_admin', 'Strippable Admin', 'platform', false) RETURNING id`,
		newRBACPublicID("role")).Scan(&roleID); err != nil {
		t.Fatalf("seed role: %v", err)
	}
	var floorPerm, harmlessPerm int64
	if err := store.db.QueryRowContext(c,
		`SELECT id FROM rbac_permission_catalog WHERE name = 'admin.workspace.manage'`).Scan(&floorPerm); err != nil {
		t.Fatalf("load floor permission: %v", err)
	}
	if err := store.db.QueryRowContext(c,
		`SELECT id FROM rbac_permission_catalog WHERE name = 'platform.members.view'`).Scan(&harmlessPerm); err != nil {
		t.Fatalf("load harmless permission: %v", err)
	}
	if err := store.ReplaceRoleGrants(c, roleID, []int64{floorPerm}); err != nil {
		t.Fatalf("grant floor permission: %v", err)
	}
	if _, err := store.Assign(c, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   strconv.FormatInt(user.ID, 10),
		RoleID:        roleID,
		ScopeKind:     "platform",
	}); err != nil {
		t.Fatalf("assign: %v", err)
	}

	// This role is now the only platform administrator. Stripping its floor
	// permission would leave the deployment unadministrable without deleting
	// a single row.
	if err := store.ReplaceRoleGrants(c, roleID, []int64{harmlessPerm}); !errors.Is(err, rbac.ErrLastPlatformAdminFloor) {
		t.Fatalf("stripping the last floor permission err = %v, want ErrLastPlatformAdminFloor", err)
	}

	// The refusal must have rolled back, not just reported: the role still
	// carries the floor permission.
	var stillFloor bool
	if err := store.db.QueryRowContext(c, `
SELECT EXISTS (SELECT 1 FROM rbac_role_grants WHERE role_id = $1 AND permission_id = $2)`,
		roleID, floorPerm).Scan(&stillFloor); err != nil {
		t.Fatalf("check grants: %v", err)
	}
	if !stillFloor {
		t.Error("the refused replace left the role without its floor permission — it did not roll back")
	}

	// A replace that KEEPS a floor permission is still allowed.
	if err := store.ReplaceRoleGrants(c, roleID, []int64{floorPerm, harmlessPerm}); err != nil {
		t.Fatalf("replace that keeps the floor permission: %v", err)
	}
}

// TestRevokeMachineOwnerCannotEmptyScope pins the principal-kind gap.
//
// AssignInput.Validate lets an api_key or service principal hold `owner`, and
// the floor branch used to run only for user principals — so a scope whose
// SOLE owner was a machine principal fell through to the unconditional delete
// and ended with zero owner rows. Ownership then cannot be transferred,
// because transfer promotes from an incumbent and there is none.
//
// The machine principal still does not satisfy the RECOVERY floor: it cannot
// log in. Both facts hold at once, which is why the check tests two invariants
// rather than one.
func TestRevokeMachineOwnerCannotEmptyScope(t *testing.T) {
	store := openTestStore(t)
	c := ctx()
	const orgID = 91

	if err := store.SyncOrganizationMirror(c, OrgMirror{
		ID: orgID, PublicID: "org_test91", Slug: "t91", Name: "Org NinetyOne"}); err != nil {
		t.Fatalf("sync org: %v", err)
	}
	roleID, err := store.systemRoleID(c, "org", "owner")
	if err != nil {
		t.Fatalf("resolve org owner role: %v", err)
	}

	// The scope's only owner is a service principal.
	//
	// Seeded with raw SQL on purpose. Assign now refuses `owner` at org/team
	// scope outright (ErrOwnerNotAssignable — ownership moves by transfer), so
	// this row cannot be created through the API any more. That does NOT make
	// the case hypothetical: rows like it predate the freeze, and Revoke is
	// the path that has to cope with what is already in the table. A floor
	// that only defends states the current API can still produce is not a
	// floor.
	machinePublicID := newRBACPublicID("rba")
	if _, err := store.db.ExecContext(c, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
VALUES ($1, 'service', 'billing-robot', $2, 'org', $3, $3)`,
		machinePublicID, roleID, orgID); err != nil {
		t.Fatalf("seed machine owner: %v", err)
	}

	if err := store.Revoke(c, machinePublicID); !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("revoke of the scope's only owner (a service principal) err = %v, "+
			"want ErrScopeOwnerFloor — it would leave zero owner rows and nothing to transfer from", err)
	}

	// Give the org a real human owner, and the machine grant becomes removable:
	// rows remain AND a usable human owner remains.
	human := mustUser(t, store, "floor-machine", "floor-machine@example.com")
	if err := store.SyncMembershipMirror(c, orgID, human.ID, "owner"); err != nil {
		t.Fatalf("human owner membership: %v", err)
	}
	if err := store.Revoke(c, machinePublicID); err != nil {
		t.Fatalf("revoke machine owner with a human owner present: %v", err)
	}

	// And the human owner is still protected — a machine principal must never
	// be what stands between a scope and having no usable owner.
	humanAssignment := ownerAssignmentPublicID(t, store, human.ID, orgID)
	if err := store.Revoke(c, humanAssignment); !errors.Is(err, rbac.ErrScopeOwnerFloor) {
		t.Fatalf("revoke of the last human owner err = %v, want ErrScopeOwnerFloor", err)
	}
}
