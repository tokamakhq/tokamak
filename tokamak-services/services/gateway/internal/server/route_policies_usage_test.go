package server

import (
	"net/http"
	"testing"

	"tokamak/contract"
)

// The caller-facing usage rows (plan §3 C2, AGENTS.md R11).
//
// # What was wrong
//
// The caller-facing usage surface had NO entry in gatewayRoutePolicies. An
// unmatched route leaves `policy.ScopeKind` empty, and
// gatewayAuthorizationRequest then keeps the scope exactly as
// resolveRequestScope guessed it — from the query string and the body. So
// `?organization_id=<victim>` decided the scope the authorization check was made
// against and, for a caller whose identity resolved no organization of its own,
// became the OrganizationID minted into the delegation token, which is what
// core's orgscope filters trust unconditionally.
//
// The missing entry is what left a query parameter as the only gate on
// `GET /v1/usage/limits/current`.
//
// # What the rows must and must not say
//
// They must pin the scope STATIC, because that is the mechanism that strips the
// nomination. They must NOT carry a permission: these are a caller's own
// figures, an inference API key's delegation carries no usage permission, and
// the org-admin and platform levels live behind their own gates on
// /v1/admin/active-org/usage* and /v1/admin/analytics. And they must not outrank
// those longer, permissioned prefixes.

// callerUsagePaths is one path per route usage/route.go registers.
//
// It is enumerated rather than sampled deliberately: the rows are per-subtree
// prefixes, not one blanket `/v1/usage`, because a PLATFORM surface
// (admin_route.go, AuthzInternalEmail + ScopePlatform) is interleaved at the
// same paths and the two cannot share a policy. That design has one cost — a
// NEW caller subtree needs its own row — and this list is where the cost gets
// paid: add the route here and the missing row fails loudly instead of
// silently falling back to a caller-nominated scope.
var callerUsagePaths = []string{
	"/v1/usage/me",
	"/v1/usage/me/daily",
	"/v1/usage/me/activity",
	"/v1/usage/me/requests",
	"/v1/usage/me/keys",
	"/v1/usage/me/keys/9f0c",
	"/v1/usage/me/teams",
	"/v1/usage/me/analytics/summary",
	"/v1/usage/me/analytics/series",
	"/v1/usage/me/analytics/breakdown",
	"/v1/usage/me/analytics/reliability",
	"/v1/usage/me/analytics/reliability/series",
	"/v1/usage/me/analytics/value",
	"/v1/usage/me/analytics/tools",
	"/v1/usage/me/analytics/export/focus",
	"/v1/usage/me/analytics/requests",
	"/v1/usage/limits/current",
	"/v1/usage/teams/7/analytics/summary",
	"/v1/usage/teams/7/analytics/value",
	"/v1/usage/teams/7/analytics/tools",
	"/v1/usage/teams/7/analytics/export/focus",
	"/v1/usage/teams/7/limits/policies",
	"/v1/usage/active-org",
	"/v1/usage/active-org/trends/daily",
	"/v1/usage/active-org/members",
	"/v1/usage/active-org/analytics/summary",
	"/v1/usage/active-org/analytics/value",
	"/v1/usage/active-org/analytics/tools",
	"/v1/usage/active-org/analytics/export/focus",
}

// TestCallerUsageRoutesAreOrgScopedAndUnpermissioned pins the rows' shape over
// every caller-facing route.
func TestCallerUsageRoutesAreOrgScopedAndUnpermissioned(t *testing.T) {
	for _, path := range callerUsagePaths {
		policy, ok := matchRoutePolicy(http.MethodGet, path)
		if !ok {
			t.Errorf("GET %s: no gateway policy matched, so the scope stays request-derived "+
				"and a caller can nominate the organization it is checked against", path)
			continue
		}
		if policy.Service != contract.ServiceCore {
			t.Errorf("GET %s: routed to %q, want core", path, policy.Service)
		}
		if policy.Public || policy.PurposeBased {
			t.Errorf("GET %s: public=%v purpose=%v; it publishes a customer's own spend",
				path, policy.Public, policy.PurposeBased)
		}
		if policy.Permission != "" {
			t.Errorf("GET %s: gated on %q. These are the caller's own figures and an "+
				"inference key's delegation carries no usage permission; the org-admin "+
				"level is /v1/admin/active-org/usage*", path, policy.Permission)
		}
		if policy.ScopeKind != contract.ScopeOrg {
			t.Errorf("GET %s: scope kind %q, want %q", path, policy.ScopeKind, contract.ScopeOrg)
		}
		if policy.ScopeSource != contract.ScopeStatic {
			t.Errorf("GET %s: scope source %q, want %q — a non-static source leaves the "+
				"caller's own organization_id parameter in the authorization scope",
				path, policy.ScopeSource, contract.ScopeStatic)
		}
	}
}

// TestCallerUsageRoutesStripANominatedOrganization is the behavioural half, and
// it is the assertion that would have caught C2 at the gateway.
//
// A scope carrying a foreign organization — which is what resolveRequestScope
// produces from `?organization_id=99` — must not survive into the authorization
// request, in ANY of its three fields. Scope.ID alone is not enough: auth's
// org-admin gate binds to req.OrganizationID whenever it is non-zero and only
// falls back to the caller's active org when it is zero.
func TestCallerUsageRoutesStripANominatedOrganization(t *testing.T) {
	nominated := requestScope{
		Kind:           contract.ScopeTeam,
		ID:             99,
		OrganizationID: 99,
		ParentTeamID:   77,
	}
	for _, path := range callerUsagePaths {
		req, err := gatewayAuthorizationRequest(contract.ServiceCore, http.MethodGet, path, nominated)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		if req.Scope.Kind != contract.ScopeOrg {
			t.Errorf("GET %s: scope kind = %q, want org — the route's own policy decides "+
				"this, never the request's shape", path, req.Scope.Kind)
		}
		if req.Scope.ID != 0 {
			t.Errorf("GET %s: scope id = %d, want 0 — the caller chose it", path, req.Scope.ID)
		}
		if req.OrganizationID != 0 {
			t.Errorf("GET %s: OrganizationID = %d, want 0. Auth binds its org gate to this "+
				"field when it is non-zero, so a caller-supplied value chooses the tenant the "+
				"permission is checked against", path, req.OrganizationID)
		}
		if req.ParentTeamID != 0 {
			t.Errorf("GET %s: ParentTeamID = %d, want 0", path, req.ParentTeamID)
		}
		if req.Permission != "" {
			t.Errorf("GET %s: permission = %q, want none", path, req.Permission)
		}
	}
}

// TestUsageRowsDoNotOutrankTheAdminUsagePrefixes — the table is sorted
// longest-prefix-first, so /v1/admin/active-org/usage and /v1/admin/analytics
// keep their permission gates. A regression here would silently downgrade an
// org-admin surface to auth-only.
// Insights reads (sessions, timelines, summaries, the digest, the heat map,
// the members table) need org.admin; every other org analytics read keeps the
// usage permission, so a billing administrator still sees spend.
func TestInsightsRoutesNeedOrgAdmin(t *testing.T) {
	for _, tc := range []struct{ method, path, wantPerm string }{
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/sessions", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/sessions/abc/timeline", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/sessions/abc/summary", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/activity/summary", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/activity/heatmap", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/activity/members", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/activity/digest", "org.admin"},
		{http.MethodPost, "/v1/admin/active-org/usage/analytics/activity/digest/regenerate", "org.admin"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/summary", "org.usage_limits.manage"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/requests", "org.usage_limits.manage"},
		{http.MethodGet, "/v1/admin/active-org/usage/analytics/tools", "org.usage_limits.manage"},
		{http.MethodGet, "/v1/admin/active-org/usage/members", "org.usage_limits.manage"},
	} {
		policy, ok := matchRoutePolicy(tc.method, tc.path)
		if !ok {
			t.Fatalf("%s %s: no policy matched", tc.method, tc.path)
		}
		if policy.Permission != tc.wantPerm || policy.ScopeKind != contract.ScopeOrg || policy.ScopeSource != contract.ScopeStatic {
			t.Errorf("%s %s: permission = %q scope = %s/%s, want %q org/static", tc.method, tc.path, policy.Permission, policy.ScopeKind, policy.ScopeSource, tc.wantPerm)
		}
	}
}

func TestUsageRowsDoNotOutrankTheAdminUsagePrefixes(t *testing.T) {
	for _, tc := range []struct{ path, wantPerm string }{
		{"/v1/admin/active-org/usage-limits/policies", "org.usage_limits.manage"},
		{"/v1/admin/active-org/usage/analytics/summary", "org.usage_limits.manage"},
		{"/v1/admin/analytics/summary", "admin.workspace.manage"},
	} {
		policy, ok := matchRoutePolicy(http.MethodGet, tc.path)
		if !ok {
			t.Fatalf("GET %s: no policy matched", tc.path)
		}
		if policy.Permission != tc.wantPerm {
			t.Errorf("GET %s: permission = %q, want %q", tc.path, policy.Permission, tc.wantPerm)
		}
	}
}

// platformUsagePaths is one path per route admin_route.go's `usageGroup`
// registers — the platform aggregates that live at `/v1/usage` beside the caller
// surface, declared AuthzInternalEmail + ScopePlatform + ScopeStatic in core.
//
// Enumerated for the same reason callerUsagePaths is: a new platform aggregate
// needs its own row (or to land under an existing prefix), and this list is
// where a missing one fails loudly instead of leaving the route unmatched — an
// unmatched route keeps whatever scope resolveRequestScope guessed from the
// query string, which is the C2 hole.
var platformUsagePaths = []string{
	"/v1/usage",
	"/v1/usage/by-organization",
	"/v1/usage/organizations/9",
	"/v1/usage/organizations/9/trends/daily",
	"/v1/usage/organizations/9/members",
	"/v1/usage/stats",
	"/v1/usage/statistics",
	"/v1/usage/trends/daily",
	"/v1/usage/leaderboard",
	"/v1/usage/users",
	"/v1/usage/users/3",
	"/v1/usage/users/3/enhanced",
}

// TestPlatformUsageRowsMirrorCoresManifest.
//
// The platform aggregates (admin_route.go) live at these same `/v1/usage` paths
// under RequireInternalEmail and declare ScopePlatform. The rows for them must
// say what core says — platform scope, pinned static, and NO permission: an
// internal-email gate is not an RBAC permission, so a row carrying one would
// make the gateway refuse the callers core admits (R11 in the other direction).
// Before these rows existed the paths were UNMATCHED, and an unmatched route
// takes its authorization scope from the query string.
func TestPlatformUsageRowsMirrorCoresManifest(t *testing.T) {
	for _, path := range platformUsagePaths {
		policy, ok := matchRoutePolicy(http.MethodGet, path)
		if !ok {
			t.Errorf("GET %s: no policy matched; an unmatched platform aggregate takes its "+
				"scope from the query string", path)
			continue
		}
		if policy.ScopeKind != contract.ScopePlatform {
			t.Errorf("GET %s: scope = %q, want platform — core declares this route "+
				"ScopePlatform, and a caller row (%q) must not claim it", path, policy.ScopeKind,
				policy.PathPrefix)
		}
		if policy.ScopeSource != contract.ScopeStatic {
			t.Errorf("GET %s: scope source = %q, want static", path, policy.ScopeSource)
		}
		if policy.Permission != "" {
			t.Errorf("GET %s: permission = %q, want none — core gates this route on an "+
				"internal email, not an RBAC permission", path, policy.Permission)
		}
		if policy.Service != contract.ServiceCore {
			t.Errorf("GET %s: service = %q, want core", path, policy.Service)
		}
	}
}

// TestCallerUsageRowsDoNotReachThePlatformUsageSurface — the caller rows stay
// clear of the platform paths: every platform path resolves to a PLATFORM row,
// never to one of the org-scoped caller prefixes.
func TestCallerUsageRowsDoNotReachThePlatformUsageSurface(t *testing.T) {
	for _, path := range platformUsagePaths {
		policy, ok := matchRoutePolicy(http.MethodGet, path)
		if ok && policy.ScopeKind == contract.ScopeOrg {
			t.Errorf("GET %s matched the caller row %q; that is an internal-email-gated "+
				"PLATFORM aggregate and a caller row must not declare its scope", path,
				policy.PathPrefix)
		}
	}
}

// TestCallerUsageRowsDoNotSwallowNeighbouringPaths — the rows are prefixes so a
// sibling inherits the pin, but they must not reach past the subtrees they name.
func TestCallerUsageRowsDoNotSwallowNeighbouringPaths(t *testing.T) {
	for _, path := range []string{"/v1/usages", "/v1/usage-limits", "/v1/user"} {
		if policy, ok := matchRoutePolicy(http.MethodGet, path); ok {
			t.Errorf("GET %s matched %q; a usage row reaches past its surface",
				path, policy.PathPrefix)
		}
	}
}
