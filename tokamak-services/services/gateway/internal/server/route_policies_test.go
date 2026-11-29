package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

func TestMatchRoutePolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      string
		path        string
		wantService contract.Service
		wantPerm    string
		wantPublic  bool
		wantPurpose bool
	}{
		{"swagger is public", http.MethodGet, "/swagger/index.html", contract.ServiceCore, "", true, false},
		{"swagger api is public", http.MethodGet, "/api/swagger/", contract.ServiceCore, "", true, false},
		{"self identity is auth-only", http.MethodGet, "/v1/me/identity", contract.ServiceAuth, "", false, false},
		{"list organizations is auth-only", http.MethodGet, "/v1/me/organizations", contract.ServiceAuth, "", false, false},
		{"set active organization is auth-only", http.MethodPut, "/v1/me/active-organization", contract.ServiceAuth, "", false, false},
		{"core internal is purpose-based", http.MethodPost, "/v1/internal/principals/api-key", contract.ServiceCore, "", false, true},
		{"rbac admin requires org admin", http.MethodPost, "/v1/admin/rbac/assignments", contract.ServiceCore, "org.admin", false, false},
		// Providers/provider-models/model-catalogs are
		// platform-wide, admin-only surfaces (the schema's per-org
		// scoping never shipped).
		{"admin models is platform-scoped", http.MethodGet, "/v1/admin/models", contract.ServiceCore, "admin.models.manage", false, false},
		{"admin providers is platform-scoped", http.MethodPost, "/v1/admin/providers", contract.ServiceCore, "admin.models.manage", false, false},
		// Usage-limit delegation rides the dedicated org.usage_limits.manage
		// permission; the longer prefix must win over /v1/admin/active-org.
		{"active-org usage-limits policies", http.MethodPost, "/v1/admin/active-org/usage-limits/policies", contract.ServiceCore, "org.usage_limits.manage", false, false},
		{"active-org usage-limits effective", http.MethodGet, "/v1/admin/active-org/usage-limits/effective", contract.ServiceCore, "org.usage_limits.manage", false, false},
		{"active-org usage analytics", http.MethodGet, "/v1/admin/active-org/usage/trends/daily", contract.ServiceCore, "org.usage_limits.manage", false, false},
		// The A10 analytics family mounts under the same prefix and must resolve
		// to the same org-scoped permission by specificity, not authorship order
		// (entries are sorted on init). No separate gateway entry needed.
		{"active-org usage analytics summary", http.MethodGet, "/v1/admin/active-org/usage/analytics/summary", contract.ServiceCore, "org.usage_limits.manage", false, false},
		{"active-org usage analytics requests", http.MethodGet, "/v1/admin/active-org/usage/analytics/requests", contract.ServiceCore, "org.usage_limits.manage", false, false},
		// Team usage routes are still AUTH-ONLY at the gateway — core's
		// RequireTeamPermission(team.usage_limits.manage) / roster check enforces —
		// but they are no longer UNMATCHED. The /v1/usage row (plan §3 C2) covers
		// the whole prefix with no permission and a STATIC org scope, and the
		// difference between "no entry" and "an entry with no permission" is the
		// point of adding it: an unmatched route keeps the REQUEST-DERIVED scope,
		// which is read from the query string and body.
		{"team usage limits is auth-only at gateway", http.MethodGet, "/v1/usage/teams/7/limits/policies", contract.ServiceCore, "", false, false},
		{"caller usage is auth-only at gateway", http.MethodGet, "/v1/usage/me", contract.ServiceCore, "", false, false},
		{"the current-limit read is auth-only at gateway", http.MethodGet, "/v1/usage/limits/current", contract.ServiceCore, "", false, false},
		// Organization Admin member/settings management is org-scoped on org.admin.
		{"active-org members is org-scoped", http.MethodGet, "/v1/admin/active-org/members", contract.ServiceCore, "org.members.view", false, false},
		{"active-org member upsert is org-scoped", http.MethodPut, "/v1/admin/active-org/members/42", contract.ServiceCore, "org.admin", false, false},
		{"active-org settings is org-scoped", http.MethodPut, "/v1/admin/active-org/settings", contract.ServiceCore, "org.admin", false, false},
		{"active-org domain verification is org-scoped", http.MethodPost, "/v1/admin/active-org/domains/odom_0123456789abcdef/verify", contract.ServiceCore, "org.admin", false, false},
		// Platform settings carry the typed admin.settings.manage permission
		// (its enforcement site). The exact row covers the collection, the
		// slash-terminated prefix covers children, and an unrelated sibling
		// like /v1/admin/configuration must fall through to the /v1/admin
		// workspace catch-all rather than be captured by a raw prefix.
		{"platform settings list", http.MethodGet, "/v1/admin/config", contract.ServiceCore, "admin.settings.manage", false, false},
		{"platform settings write", http.MethodPatch, "/v1/admin/config/MODEL_SYNC_ENABLED", contract.ServiceCore, "admin.settings.manage", false, false},
		{"platform settings reset", http.MethodDelete, "/v1/admin/config/MODEL_SYNC_ENABLED/override", contract.ServiceCore, "admin.settings.manage", false, false},
		{"non-config admin sibling falls through", http.MethodGet, "/v1/admin/configuration", contract.ServiceCore, "admin.workspace.manage", false, false},
		// The singleton /organization/* (platform People page) and plural
		// /organizations stay platform-scoped — the new /active-org prefix must
		// not capture them.
		{"singleton organization members stays platform", http.MethodGet, "/v1/admin/organization/members", contract.ServiceCore, "admin.workspace.manage", false, false},
		{"admin users stays platform-scoped", http.MethodPost, "/v1/admin/users/123", contract.ServiceCore, "admin.users.manage", false, false},
		{"admin organizations is platform-scoped", http.MethodGet, "/v1/admin/organizations", contract.ServiceCore, "admin.workspace.manage", false, false},
		{"admin organizations add-admin is platform-scoped", http.MethodPost, "/v1/admin/organizations/9/admins", contract.ServiceCore, "admin.workspace.manage", false, false},
		{"admin fallback", http.MethodGet, "/v1/admin/random-route", contract.ServiceCore, "admin.workspace.manage", false, false},
		{"unknown path returns no policy", http.MethodGet, "/totally/unknown", "", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, ok := matchRoutePolicy(tc.method, tc.path)
			if !ok && tc.wantService != "" {
				t.Fatalf("no match for %s %s", tc.method, tc.path)
			}
			if ok && tc.wantService == "" {
				t.Fatalf("unexpected match for %s %s -> %+v", tc.method, tc.path, policy)
			}
			if !ok {
				return
			}
			if policy.Service != tc.wantService {
				t.Fatalf("service = %q want %q", policy.Service, tc.wantService)
			}
			if policy.Permission != tc.wantPerm {
				t.Fatalf("permission = %q want %q", policy.Permission, tc.wantPerm)
			}
			if policy.Public != tc.wantPublic {
				t.Fatalf("public = %v want %v", policy.Public, tc.wantPublic)
			}
			if policy.PurposeBased != tc.wantPurpose {
				t.Fatalf("purpose-based = %v want %v", policy.PurposeBased, tc.wantPurpose)
			}
		})
	}
}

func TestGatewayAuthorizationRequest(t *testing.T) {
	t.Run("RBAC admin pins scope kind to org regardless of incoming scope", func(t *testing.T) {
		scope := requestScope{Kind: contract.ScopeTeam, ID: 99, OrganizationID: 7}
		req, err := gatewayAuthorizationRequest(contract.ServiceCore, http.MethodPost, "/v1/admin/rbac/assignments", scope)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if req.Permission != "org.admin" {
			t.Fatalf("permission = %q", req.Permission)
		}
		if req.Scope.Kind != contract.ScopeOrg {
			t.Fatalf("scope kind = %q want org", req.Scope.Kind)
		}
		if req.Scope.ID != 0 {
			t.Fatalf("static-scope policies must zero the resolved scope id; got %d", req.Scope.ID)
		}
	})

	t.Run("Core internal uses purpose-based delegation", func(t *testing.T) {
		req, err := gatewayAuthorizationRequest(contract.ServiceCore, http.MethodPost, "/v1/internal/principals/api-key", requestScope{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if req.Permission != contract.PurposeCoreAccess {
			t.Fatalf("permission = %q want %q", req.Permission, contract.PurposeCoreAccess)
		}
	})

	t.Run("unpoliced scoped read stays auth-only and preserves resolved scope", func(t *testing.T) {
		req, err := gatewayAuthorizationRequest(contract.ServiceCore, http.MethodGet, "/v1/widgets/teams/62", requestScope{Kind: contract.ScopeTeam, ID: 62})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if req.Permission != "" {
			t.Fatalf("permission = %q want auth-only", req.Permission)
		}
		if req.Scope.Kind != contract.ScopeTeam || req.Scope.ID != 62 {
			t.Fatalf("scope = %+v want team:62", req.Scope)
		}
	})

}
