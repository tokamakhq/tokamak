package rbac

import (
	"testing"

	"tokamak/contract"
)

// TestOrgStandingInheritsTeamPermissions pins the gated inheritance rule from
// docs/plans/tenancy-and-access-control.md §3.1.
//
// Before this, scopedAdminFallback's team branch returned org.admin for ANY
// requested team permission, so an org admin implicitly held every team
// permission that exists — including ones reserved for the team's Owner. The
// rule is narrower:
//
//	org Owner/Admin   => Team Admin in every team of that org
//	org Billing Admin => the team's usage, read-only
//	org Member        => nothing; membership must be explicit
func TestOrgStandingInheritsTeamPermissions(t *testing.T) {
	const orgID = int64(7)

	snapshotWith := func(perms ...string) Snapshot {
		bucket := map[string]bool{}
		for _, p := range perms {
			bucket[p] = true
		}
		return Snapshot{Permissions: map[string]map[string]bool{"org:7": bucket}}
	}

	teamReq := func(permission string) contract.AuthorizationCheckRequest {
		return contract.AuthorizationCheckRequest{
			Scope:          contract.ScopeRef{Kind: contract.ScopeTeam, ID: 42},
			OrganizationID: orgID,
			Permission:     permission,
		}
	}

	orgAdmin := snapshotWith("org.admin")
	billing := snapshotWith("org.billing.view", "org.billing.manage", "org.usage_limits.manage")
	orgMember := snapshotWith("org.members.view")

	t.Run("org admin gets the Team Admin set", func(t *testing.T) {
		for _, permission := range []string{"team.admin", "team.view", "team.members.view", "team.usage.view"} {
			allowed, _ := Allows(orgAdmin, teamReq(permission), []string{permission})
			if !allowed {
				t.Errorf("org admin should inherit %s", permission)
			}
		}
	})

	t.Run("org admin does not inherit ownership transfer", func(t *testing.T) {
		// Ownership moves through transfer, which core and auth perform
		// together. An org admin inheriting it could desynchronise
		// teams.owner_id from the RBAC owner assignment.
		allowed, _ := Allows(orgAdmin, teamReq("team.transfer_ownership"), []string{"team.transfer_ownership"})
		if allowed {
			t.Error("org admin must NOT inherit team.transfer_ownership")
		}
	})

	t.Run("billing admin gets team usage only", func(t *testing.T) {
		allowed, _ := Allows(billing, teamReq("team.usage.view"), []string{"team.usage.view"})
		if !allowed {
			t.Error("org billing admin should inherit team.usage.view")
		}
		for _, permission := range []string{"team.admin", "team.members.view", "team.transfer_ownership"} {
			allowed, _ := Allows(billing, teamReq(permission), []string{permission})
			if allowed {
				t.Errorf("org billing admin must NOT inherit %s", permission)
			}
		}
	})

	t.Run("org member inherits nothing", func(t *testing.T) {
		for _, permission := range []string{"team.admin", "team.view", "team.usage.view"} {
			allowed, _ := Allows(orgMember, teamReq(permission), []string{permission})
			if allowed {
				t.Errorf("org member must NOT inherit %s; team membership is explicit", permission)
			}
		}
	})

	t.Run("no active org means no inheritance", func(t *testing.T) {
		req := teamReq("team.admin")
		req.OrganizationID = 0
		allowed, _ := Allows(orgAdmin, req, []string{"team.admin"})
		if allowed {
			t.Error("without a bound organization there is nothing to inherit from")
		}
	})

	t.Run("platform standing grants nothing at team scope", func(t *testing.T) {
		// The Platform -> Organization wall: a team lives inside an org, so
		// platform standing does not reach it either.
		platform := Snapshot{Permissions: map[string]map[string]bool{
			"platform:": {"admin.workspace.manage": true, "admin.users.manage": true},
		}}
		for _, permission := range []string{"team.admin", "team.view", "team.usage.view"} {
			allowed, _ := Allows(platform, teamReq(permission), []string{permission})
			if allowed {
				t.Errorf("platform standing must NOT reach %s", permission)
			}
		}
	})
}
