package server

import (
	"testing"

	"tokamak/contract"
)

// Bring your own key: provider keys are third-party secrets, so every route
// that touches them needs org.providers.manage AND a management-class
// credential — an inference API key can never list, test, rotate or delete
// one. Prices use org.models.manage under the same class gate.
func TestBYOKPoliciesRequireTheTypedPermissionAndAManagementKey(t *testing.T) {
	cases := []struct {
		method, path, permission string
		management               bool
	}{
		{"GET", "/v1/admin/active-org/provider-credentials", "org.providers.manage", true},
		{"POST", "/v1/admin/active-org/provider-credentials", "org.providers.manage", true},
		{"POST", "/v1/admin/active-org/provider-credentials/discover", "org.providers.manage", true},
		{"POST", "/v1/admin/active-org/provider-credentials/opc_abc/rotate", "org.providers.manage", true},
		{"DELETE", "/v1/admin/active-org/provider-credentials/opc_abc", "org.providers.manage", true},
		{"PUT", "/v1/admin/active-org/provider-credentials/settings", "org.providers.manage", true},
		{"GET", "/v1/admin/active-org/byok-templates", "org.providers.manage", true},
		{"GET", "/v1/admin/active-org/model-prices", "org.models.manage", true},
		{"PUT", "/v1/admin/active-org/model-prices", "org.models.manage", true},
		{"GET", "/v1/admin/active-org/byok/usage", "org.billing.view", true},
		{"GET", "/v1/admin/active-org/byok/budget-usage", "org.usage_limits.manage", true},
	}
	for _, tc := range cases {
		p, ok := matchRoutePolicy(tc.method, tc.path)
		if !ok || p.Permission != tc.permission || p.ScopeKind != contract.ScopeOrg {
			t.Errorf("%s %s: got %+v", tc.method, tc.path, p)
			continue
		}
		if tc.management && p.KeyClass != contract.KeyClassManagement {
			t.Errorf("%s %s must require a management-class credential", tc.method, tc.path)
		}
	}
	// The member read needs no permission — only authentication.
	if p, ok := matchRoutePolicy("GET", "/v1/me/org-provider-models"); !ok || p.Permission != "" || p.Public {
		t.Errorf("member read: %+v", p)
	}
	// The platform console rides the platform-scoped admin rows.
	if p, _ := matchRoutePolicy("PUT", "/v1/admin/organizations/7/byok"); p.Permission != "admin.workspace.manage" || p.ScopeKind != contract.ScopePlatform {
		t.Errorf("platform byok: %+v", p)
	}
	if p, _ := matchRoutePolicy("DELETE", "/v1/admin/organizations/7/byok/credentials/opc_1"); p.Permission != "admin.workspace.manage" || p.ScopeKind != contract.ScopePlatform {
		t.Errorf("platform byok delete: %+v", p)
	}
}
