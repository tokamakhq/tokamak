package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

// TestCaptureSelfRoutesArePinnedAndManagementOnly — a member's own captured
// data (/v1/me/captures/*) needs no permission, because the subject is the
// caller, but the organization must be the caller's own (STATIC: a query or
// body organization_id never chooses it) and the key class management: an
// inference key never reads captured prompts. The organization-wide capture
// routes stay org.admin.
func TestCaptureSelfRoutesArePinnedAndManagementOnly(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/me/captures/summary"},
		{http.MethodGet, "/v1/me/captures/exports"},
		{http.MethodPost, "/v1/me/captures/exports"},
		{http.MethodGet, "/v1/me/captures/exports/preview"},
		{http.MethodGet, "/v1/me/captures/exports/cex_0123456789abcdef"},
		{http.MethodGet, "/v1/me/captures/exports/cex_0123456789abcdef/files/data/part-00000.jsonl.gz"},
	} {
		policy, ok := matchRoutePolicy(tc.method, tc.path)
		if !ok {
			t.Fatalf("%s %s: no policy matched", tc.method, tc.path)
		}
		if policy.Public || policy.Permission != "" || policy.ScopeKind != contract.ScopeOrg ||
			policy.ScopeSource != contract.ScopeStatic || policy.KeyClass != contract.KeyClassManagement {
			t.Errorf("%s %s: public=%v permission=%q scope=%s/%s key class=%q, want authenticated org/static management",
				tc.method, tc.path, policy.Public, policy.Permission, policy.ScopeKind, policy.ScopeSource, policy.KeyClass)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/admin/active-org/captures/exports"},
		{http.MethodPost, "/v1/admin/active-org/captures/exports"},
		{http.MethodGet, "/v1/admin/active-org/captures"},
		{http.MethodGet, "/v1/admin/active-org/captures/exports/cex_0123456789abcdef/files/manifest.json"},
		{http.MethodGet, "/v1/admin/active-org/captures/records/exec_1/raw"},
		{http.MethodPut, "/v1/admin/active-org/capture-settings"},
	} {
		policy, ok := matchRoutePolicy(tc.method, tc.path)
		if !ok || policy.Permission != "org.admin" || policy.KeyClass != contract.KeyClassManagement {
			t.Errorf("%s %s: permission=%q key class=%q, want org.admin management", tc.method, tc.path, policy.Permission, policy.KeyClass)
		}
	}
}
