package rbac

import (
	"testing"

	"tokamak/contract"
)

// orgAdminSnapshot is a principal who administers exactly one organization and
// holds nothing at platform scope — the standing POST /v1/organizations hands
// to any authenticated caller that creates an org.
func orgAdminSnapshot(orgID int64) Snapshot {
	return Snapshot{
		UserID: 501,
		Permissions: map[string]map[string]bool{
			ScopeKey(contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}): {"org.admin": true},
		},
	}
}

func TestAllowsDeniesTeamScopeForForeignOrgAdmin(t *testing.T) {
	// Team 7 sits in org 42. The caller administers org 9. The team fallback
	// is live again, which makes this the case that
	// matters: it must bind to the RESOLVED org and never accept an admin of
	// some other one.
	req := contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeTeam, ID: 7},
		OrganizationID: 42,
		Permission:     "team.admin",
	}

	if allowed, _ := Allows(orgAdminSnapshot(9), req, []string{"team.admin"}); allowed {
		t.Fatal("an admin of org 9 must not satisfy a team gate in org 42")
	}
}

// The OWNING org's admin reaches its teams. A team is a sub-scope of exactly
// one organization; without this leg an org admin could create a team and then
// be unable to touch it, since team-scope assignments only reach the people IN
// the team. Bound to the resolved org, so it is the org leg of the wall rather
// than a hole in it.
func TestAllowsAllowsTeamScopeForOwningOrgAdmin(t *testing.T) {
	req := contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeTeam, ID: 7},
		OrganizationID: 42,
		Permission:     "team.admin",
	}

	if allowed, _ := Allows(orgAdminSnapshot(42), req, []string{"team.admin"}); !allowed {
		t.Fatal("the owning org's admin must satisfy a team gate in that org")
	}
}

// Platform standing buys nothing at team scope — the wall holds for the
// reintroduced kind exactly as it does for org.
func TestAllowsDeniesTeamScopeForPlatformOnlyAdmin(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.workspace.manage": true},
	}}
	req := contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeTeam, ID: 7},
		OrganizationID: 42,
		Permission:     "team.admin",
	}

	if allowed, _ := Allows(snap, req, []string{"team.admin"}); allowed {
		t.Fatal("platform standing must not satisfy a team gate")
	}
}

func TestAllowsDeniesTeamScopeWithNoOrgContext(t *testing.T) {
	// No resolved org means no org leg — the previous canAnyOrg fallback let
	// an admin of ANY org through here.
	req := contract.AuthorizationCheckRequest{
		Scope:      contract.ScopeRef{Kind: contract.ScopeTeam, ID: 7},
		Permission: "team.admin",
	}

	if allowed, _ := Allows(orgAdminSnapshot(9), req, []string{"team.admin"}); allowed {
		t.Fatal("an unresolved org must not fall back to any-org admin")
	}
}


func TestAllowsDeniesOrgScopeForForeignOrgAdmin(t *testing.T) {
	// The authorize handler binds req.OrganizationID to the caller's ACTIVE
	// org for static org-scope routes; being an admin somewhere else must not
	// help.
	req := contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg},
		OrganizationID: 42,
		Permission:     "org.admin",
	}

	if allowed, _ := Allows(orgAdminSnapshot(9), req, []string{"org.admin"}); allowed {
		t.Fatal("an admin of org 9 must not satisfy an org.admin gate bound to org 42")
	}
}

// The RBAC administration API is the single org-scoped prefix a platform admin
// may open: its targets are named per request and re-authorized per target in
// core, so reaching the surface grants nothing inside an organization. Without
// this a platform admin who administers no organization loses PLATFORM role
// management entirely.
func TestPlatformAdminReachesRBACAdminSurface(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.workspace.manage": true},
	}}
	req := contract.AuthorizationCheckRequest{
		Path:           "/v1/admin/rbac/assignments",
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg},
		OrganizationID: 42,
		Permission:     "org.admin",
	}
	if allowed, _ := Allows(snap, req, []string{"org.admin"}); !allowed {
		t.Fatal("a platform admin must still reach the RBAC administration surface")
	}
}

// ...and the exemption is that surface ONLY. Every other org-scoped route
// stays closed to platform standing.
func TestPlatformAdminStillDeniedOnOtherOrgRoutes(t *testing.T) {
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"platform:": {"admin.workspace.manage": true},
	}}
	for _, path := range []string{
		"/v1/admin/active-org/members",
		"/v1/admin/active-org/settings",
		// A path that merely mentions rbac elsewhere must not qualify.
		"/v1/admin/organizations/1/rbac",
	} {
		req := contract.AuthorizationCheckRequest{
			Path:           path,
			Scope:          contract.ScopeRef{Kind: contract.ScopeOrg},
			OrganizationID: 42,
			Permission:     "org.admin",
		}
		if allowed, _ := Allows(snap, req, []string{"org.admin"}); allowed {
			t.Fatalf("%s: platform standing must not open an org-scoped route", path)
		}
	}
}
