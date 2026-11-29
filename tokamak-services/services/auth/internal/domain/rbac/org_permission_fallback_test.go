package rbac

import (
	"testing"

	"tokamak/contract"
)

// TestOrgFallbackHonoursTheRequestedPermission pins the behaviour change this
// PR exists for, so a revert cannot ship green.
//
// Org-scoped admin routes are ScopeStatic, so the gateway strips Scope.ID to 0.
// ScopeKey then yields "org:" while the snapshot is keyed "org:<id>", so the
// direct Can() in Allows always misses and every request falls through to
// scopedAdminFallback — which used to ignore the requested permission and
// hard-code org.admin. That made the dedicated org.usage_limits.manage policy
// on /v1/admin/active-org/usage decorative, and any delegated org role
// impossible to express.
func TestOrgFallbackHonoursTheRequestedPermission(t *testing.T) {
	// A principal holding EXACTLY the requested permission at org 1 — no
	// org.admin anywhere.
	snap := Snapshot{Permissions: map[string]map[string]bool{
		"org:1": {"org.usage_limits.manage": true},
	}}

	req := func(orgID int64) contract.AuthorizationCheckRequest {
		return contract.AuthorizationCheckRequest{
			// ScopeStatic: kind pinned, id stripped — exactly what the gateway sends.
			Scope:          contract.ScopeRef{Kind: contract.ScopeOrg},
			OrganizationID: orgID,
			Permission:     "org.usage_limits.manage",
			Path:           "/v1/admin/active-org/usage",
		}
	}

	if allowed, _ := Allows(snap, req(1), []string{"org.usage_limits.manage"}); !allowed {
		t.Error("holding the requested permission at the target org must pass")
	}

	// The wall: the same permission at a DIFFERENT org must not.
	if allowed, _ := Allows(snap, req(2), []string{"org.usage_limits.manage"}); allowed {
		t.Error("the permission is bound to org 1; org 2 must be refused")
	}

	// And it must not have become a blanket grant: a permission the principal
	// does not hold is still refused at its own org.
	if allowed, _ := Allows(snap, contract.AuthorizationCheckRequest{
		Scope:          contract.ScopeRef{Kind: contract.ScopeOrg},
		OrganizationID: 1,
		Permission:     "org.admin",
	}, []string{"org.admin"}); allowed {
		t.Error("org.admin is not held and must still be refused")
	}
}
