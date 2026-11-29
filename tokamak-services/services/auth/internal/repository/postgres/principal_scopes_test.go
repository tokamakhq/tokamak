package postgres

import (
	"errors"
	"testing"

	"tokamak/auth/internal/domain/rbac"
)

// TestListPrincipalScopes pins the bulk row-filtering read: explicit team
// grants surface as scope ids, org-admin standing surfaces separately for
// the caller's fallback expansion, platform admins are flagged, and the
// rbac_version tracks grant churn so version-keyed caches invalidate.
func TestListPrincipalScopes(t *testing.T) {
	store := openTestStore(t)
	c := ctx()

	member := mustUser(t, store, "scopes-member", "scopes-member@example.com")
	orgAdmin := mustUser(t, store, "scopes-orgadmin", "scopes-orgadmin@example.com")
	platform := mustUser(t, store, "scopes-platform", "scopes-platform@example.com")

	// member: manager of teams 10 and 11, plain member of team 12.
	for _, teamID := range []int64{10, 11} {
		if err := store.SyncTeamOwner(c, teamID, orgAdmin.ID, 0); err != nil {
			t.Fatalf("seed team %d owner: %v", teamID, err)
		}
		if err := store.SyncTeamMember(c, teamID, member.ID, 0, "member"); err != nil {
			t.Fatalf("add member to team %d: %v", teamID, err)
		}
	}
	if err := store.SyncTeamOwner(c, 12, orgAdmin.ID, 0); err != nil {
		t.Fatalf("seed team 12 owner: %v", err)
	}
	if err := store.SyncTeamMember(c, 12, member.ID, 0, "member"); err != nil {
		t.Fatalf("add member to team 12: %v", err)
	}

	// orgAdmin: org.admin of org 5 (via membership sync role 'admin').
	if err := store.SyncOrganizationMirror(c, OrgMirror{ID: 5, PublicID: "org_scopes5", Slug: "s5", Name: "Org Five"}); err != nil {
		t.Fatalf("sync org: %v", err)
	}
	if err := store.SyncMembershipMirror(c, 5, orgAdmin.ID, "admin"); err != nil {
		t.Fatalf("org admin membership: %v", err)
	}

	// platform: seeded platform owner.
	if _, err := store.EnsurePlatformOwnerByEmail(c, platform.Email); err != nil {
		t.Fatalf("platform seed: %v", err)
	}

	// team.view: managers and members both hold it -> all three teams.
	//
	// team.view is held by every team role. (DB-backed tests only run when
	// TOKAMAK_AUTH_TEST_DB_DSN is set.)
	scopes, err := store.ListPrincipalScopes(c, member.ID, "team", "team.view")
	if err != nil {
		t.Fatalf("list scopes: %v", err)
	}
	if len(scopes.ScopeIDs) != 3 || scopes.ScopeIDs[0] != 10 || scopes.ScopeIDs[1] != 11 || scopes.ScopeIDs[2] != 12 {
		t.Fatalf("team.view scope ids = %v, want [10 11 12]", scopes.ScopeIDs)
	}
	// team.members.remove: the member role does NOT grant it -> none.
	scopes, err = store.ListPrincipalScopes(c, member.ID, "team", "team.members.remove")
	if err != nil {
		t.Fatalf("list scopes (members.remove): %v", err)
	}
	if len(scopes.ScopeIDs) != 0 {
		t.Fatalf("members.remove scope ids = %v, want none for the member role", scopes.ScopeIDs)
	}
	if scopes.PlatformAdmin || len(scopes.AdminOrgIDs) != 0 {
		t.Fatalf("member must have no admin standing; got %+v", scopes)
	}

	// orgAdmin: owner of teams 10-12 + org.admin of org 5.
	scopes, err = store.ListPrincipalScopes(c, orgAdmin.ID, "team", "team.view")
	if err != nil {
		t.Fatalf("list scopes (orgAdmin): %v", err)
	}
	if len(scopes.ScopeIDs) != 3 {
		t.Fatalf("orgAdmin team scopes = %v, want the three owned teams", scopes.ScopeIDs)
	}
	if len(scopes.AdminOrgIDs) != 1 || scopes.AdminOrgIDs[0] != 5 {
		t.Fatalf("orgAdmin admin_org_ids = %v, want [5]", scopes.AdminOrgIDs)
	}

	// platform admin flag.
	scopes, err = store.ListPrincipalScopes(c, platform.ID, "team", "team.board.read")
	if err != nil {
		t.Fatalf("list scopes (platform): %v", err)
	}
	if !scopes.PlatformAdmin {
		t.Fatalf("platform owner must report platform_admin=true")
	}
	if scopes.RBACVersion <= 0 {
		t.Fatalf("rbac_version = %d, want > 0", scopes.RBACVersion)
	}

	// rbac_version moves when grants change (cache invalidation contract).
	before := scopes.RBACVersion
	if err := store.SyncTeamMember(c, 13, member.ID, 0, "member"); err != nil {
		t.Fatalf("grant team 13: %v", err)
	}
	scopes, err = store.ListPrincipalScopes(c, member.ID, "team", "team.board.write")
	if err != nil {
		t.Fatalf("list scopes after grant: %v", err)
	}
	if scopes.RBACVersion <= before {
		t.Fatalf("rbac_version did not advance after a grant: %d -> %d", before, scopes.RBACVersion)
	}

	// platform scope kind is rejected (use IsPlatformAdmin for that).
	if _, err := store.ListPrincipalScopes(c, member.ID, "platform", "admin.users.manage"); !errors.Is(err, rbac.ErrInvalidScopeKind) {
		t.Fatalf("platform kind err = %v, want ErrInvalidScopeKind", err)
	}
}
