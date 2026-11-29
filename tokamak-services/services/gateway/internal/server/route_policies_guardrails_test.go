package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

// TestGuardrailRoutesNeedOrgAdmin — an organization's guardrails decide what
// screens its traffic, so they take org.admin and a management-class key: an
// inference key cannot loosen the policy that applies to it. The platform side
// (counts only and the enforcement switch) stays on admin.workspace.manage.
func TestGuardrailRoutesNeedOrgAdmin(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/admin/active-org/guardrails"},
		{http.MethodPost, "/v1/admin/active-org/guardrails"},
		{http.MethodPut, "/v1/admin/active-org/guardrails/grd_0123456789abcdef0123"},
		{http.MethodPost, "/v1/admin/active-org/guardrails/test"},
		{http.MethodPut, "/v1/admin/active-org/guardrails/bindings/2b1f3c0e-6c5d-4c1e-9f7a-1d2e3f4a5b6c"},
		{http.MethodGet, "/v1/admin/active-org/guardrails/events/export"},
		{http.MethodPut, "/v1/admin/active-org/guardrail-settings"},
		{http.MethodPost, "/v1/admin/active-org/guardrail-settings/rotate-cloak-key"},
	} {
		policy, ok := matchRoutePolicy(tc.method, tc.path)
		if !ok {
			t.Fatalf("%s %s: no policy matched", tc.method, tc.path)
		}
		if policy.Permission != "org.admin" || policy.ScopeKind != contract.ScopeOrg || policy.KeyClass != contract.KeyClassManagement {
			t.Errorf("%s %s: permission=%q scope=%s key class=%q, want org.admin org management", tc.method, tc.path,
				policy.Permission, policy.ScopeKind, policy.KeyClass)
		}
	}
	for _, path := range []string{"/v1/admin/organizations/7/guardrails", "/v1/admin/guardrails/platform", "/v1/admin/guardrails/organizations"} {
		policy, ok := matchRoutePolicy(http.MethodGet, path)
		if !ok || policy.Permission != "admin.workspace.manage" || policy.ScopeKind != contract.ScopePlatform {
			t.Errorf("GET %s: permission=%q scope=%s, want admin.workspace.manage platform", path, policy.Permission, policy.ScopeKind)
		}
	}
}
