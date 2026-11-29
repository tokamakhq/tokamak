package rbac

import (
	"testing"

	"tokamak/contract"
)

func TestAllowsScopedPermission(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"team:42": {"team.view": true},
	}}
	ok, matched := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeTeam, ID: 42},
		Permission: "team.view",
	}, []string{"team.view"})
	if !ok || matched != "team.view" {
		t.Fatalf("Allows = %v, %q", ok, matched)
	}
}

// The engine models three scopes (platform, org, team). The org-admin
// fallback must not authorize at a scope kind it does not model; see
// TestHardWall_UnmodelledScopeKindsDenied for the full matrix.
func TestOrgAdminFallbackDoesNotReachUnmodelledScopes(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:7": {"org.admin": true},
	}}
	ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeKind("unmodelled"), ID: 42},
		Permission:     "team.admin",
		OrganizationID: 7,
	}, []string{"team.admin"})
	if ok {
		t.Fatal("org admin must not authorize at an unmodelled scope kind")
	}
}

// TestAllowsOrgAdminStaticScope pins the gateway ScopeStatic semantics:
// /v1/admin/rbac/* sends {Scope: {Kind:org, ID:0}, Permission:"org.admin"}.
// The authorize handler binds such org-scoped requests to the caller's ACTIVE
// org via OrganizationID, so a user who is org/admin at their active org passes
// the gate even though the gateway pins scope.ID=0.
func TestAllowsOrgAdminStaticScope(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:1": {"org.admin": true},
	}}
	ok, matched := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
		Permission:     "org.admin",
		OrganizationID: 1, // active org, injected by the authorize handler
	}, []string{"org.admin"})
	if !ok || matched != "org.admin" {
		t.Fatalf("Allows = %v, %q; expected true/org.admin", ok, matched)
	}
}

// TestDeniesCrossOrgAdminEscalation is the regression guard for the
// active-org/any-org-admin privilege escalation: a user who is org admin of
// org 1 but whose ACTIVE org is 2 (where they are only a member) must NOT pass
// an org-scoped admin route — the core repositories scope writes by the active
// org, so allowing this would let them manage org 2's resources.
func TestDeniesCrossOrgAdminEscalation(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:1": {"org.admin": true}, // admin of org 1 only
	}}
	for _, perm := range []string{"org.admin", "org.models.manage", "org.agent_pool.manage"} {
		ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
			Scope:          contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
			Permission:     perm,
			OrganizationID: 2, // active org 2 — caller is NOT admin here
		}, []string{perm})
		if ok {
			t.Fatalf("cross-org escalation allowed for %q (admin@1 acting in active org 2)", perm)
		}
	}
}

// TestHardWall_DeniesPlatformWorkspaceAdminOnOrgRoute pins the wall: the
// generic platform workspace-admin grant used to carry a platform admin
// through any org-scoped gate that had no .manage counterpart (notably
// /v1/admin/rbac -> "org.admin"). It no longer does. A platform operator who
// needs that surface inside an org impersonates the org's owner.
func TestHardWall_DeniesPlatformWorkspaceAdminOnOrgRoute(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.workspace.manage": true},
	}}
	ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
		Permission:     "org.admin",
		OrganizationID: 2,
	}, []string{"org.admin"})
	if ok {
		t.Fatal("platform workspace-admin must not satisfy an org-scoped gate")
	}
}

// TestAllowsOrgAdminStaticScopeDenied keeps the negative path honest —
// the wildcard fallback must NOT pass a user with no org-admin grant.
func TestAllowsOrgAdminStaticScopeDenied(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:1": {"org.members.view": true},
	}}
	ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
		Permission: "org.admin",
	}, []string{"org.admin"})
	if ok {
		t.Fatal("expected static-scope check to deny without org.admin grant")
	}
}

// TestHardWall_DeniesPlatformCounterpartOnOrgResource pins the other half of
// the wall: holding admin.<area>.manage at platform scope used to be accepted
// in place of org.<area>.manage at org scope, which is how a platform admin
// configured an org's models without any standing in it.
// The mapping is gone.
func TestHardWall_DeniesPlatformCounterpartOnOrgResource(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {
			"admin.models.manage":    true,
			"admin.workspace.manage": true,
		},
	}}
	for _, perm := range []string{
		"org.models.manage",
	} {
		ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
			Scope:      contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
			Permission: perm,
		}, []string{perm})
		if ok {
			t.Fatalf("platform counterpart must not satisfy the org-scoped gate %q", perm)
		}
	}
}

// TestHardWall_AllowsGenuineOrgAdmin is the wall's other side: an admin OF THE
// TARGET ORG passes, whether the org arrives as the route's resolved scope id
// or as the caller's bound active org. Without this the wall would just be an
// outage.
func TestHardWall_AllowsGenuineOrgAdmin(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:7": {"org.admin": true},
	}}
	byActiveOrg := contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
		Permission:     "org.models.manage",
		OrganizationID: 7,
	}
	if ok, _ := Allows(snap, byActiveOrg, []string{"org.models.manage"}); !ok {
		t.Fatal("the target org's own admin must pass via the bound active org")
	}
	byScopeID := contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeOrg, ID: 7},
		Permission: "org.models.manage",
	}
	if ok, _ := Allows(snap, byScopeID, []string{"org.models.manage"}); !ok {
		t.Fatal("the target org's own admin must pass via the resolved scope id")
	}
}

// TestHardWall_PlatformScopeUnaffected: the wall is about ORG-scoped checks.
// Platform operations must keep working, or platform admins lose the surfaces
// that are genuinely theirs (users, models catalog, settings).
func TestHardWall_PlatformScopeUnaffected(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.users.manage": true},
	}}
	ok, matched := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopePlatform},
		Permission: "admin.users.manage",
	}, []string{"admin.users.manage"})
	if !ok || matched != "admin.users.manage" {
		t.Fatalf("platform-scope check broke: Allows = %v, %q", ok, matched)
	}
}

// TestHardWall_UnmodelledScopeKindsDenied: a scope kind outside platform/org/
// team is not modelled. Nothing grants at it, so nothing may pass there —
// least of all through an org or platform grant. 'team' is excluded: it is a
// live scope (see the cross-org tests for its wall behaviour).
func TestHardWall_UnmodelledScopeKindsDenied(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.workspace.manage": true},
		"org:7":     {"org.admin": true},
	}}
	for _, kind := range []contract.ScopeKind{"project", "unmodelled"} {
		ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
			Scope:          contract.ScopeRef{Kind: kind, ID: 3},
			Permission:     "team.admin",
			OrganizationID: 7,
		}, []string{"team.admin"})
		if ok {
			t.Fatalf("an unmodelled scope kind (%s) must never authorize", kind)
		}
	}
}

// TestDeniesOrgScopedAdminRouteWithoutAnyGrant keeps the negative path
// honest: a caller with neither the org permission, org.admin, nor the
// platform admin.<area>.manage counterpart is denied.
func TestDeniesOrgScopedAdminRouteWithoutAnyGrant(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:1": {"org.members.view": true},
	}}
	ok, _ := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeOrg, ID: 0},
		Permission: "org.models.manage",
	}, []string{"org.models.manage"})
	if ok {
		t.Fatal("expected denial without org.models.manage, org.admin, or admin.models.manage")
	}
}
