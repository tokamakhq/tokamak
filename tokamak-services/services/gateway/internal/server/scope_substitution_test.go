package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// The gateway resolves "which scope is this request acting on" and hands the
// answer to Auth, which decides whether the caller may act there. Core then
// resolves the target independently (from the URL path, or from the caller's
// active org via orgscope). If the two can disagree, the permission check
// happens at a scope the caller controls while the write lands somewhere else.
//
// These tests pin the two rules that keep them in agreement:
//  1. The URL path outranks the body, which outranks the query string.
//  2. ScopeStatic routes carry NO request-derived scope at all, so Auth binds
//     to the caller's active organization.

func TestResolveRequestScopePathBeatsQuery(t *testing.T) {
	// `?organization_id=42` used to tie with the path on rank and win by
	// arriving first, so Auth authorized org 42 while Core acted on org 3.
	req := httptest.NewRequest(http.MethodGet, "/v1/admin/organizations/3/features?organization_id=42", http.NoBody)

	scope := resolveRequestScope(req)

	if scope.OrganizationID != 3 {
		t.Fatalf("expected the path org (3) to win, got %d", scope.OrganizationID)
	}
}

func TestResolveRequestScopeBodyBeatsQuery(t *testing.T) {
	// Body-carried scope must not be re-pointed by a query param: equal rank
	// previously left the query value in place.
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/rbac/assignments?organization_id=999",
		strings.NewReader(`{"organization_id":7}`))
	req.Header.Set("Content-Type", "application/json")

	scope := resolveRequestScope(req)

	if scope.OrganizationID != 7 {
		t.Fatalf("expected the body org (7) to win over the query (999), got %d", scope.OrganizationID)
	}
}

// Path beats BODY, not just query — pinned directly rather than left to fall
// out of mergeAuthoritative's fill-only-if-zero ordering.
func TestResolveRequestScopePathBeatsBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/organizations/3/features",
		strings.NewReader(`{"organization_id":42}`))
	req.Header.Set("Content-Type", "application/json")

	scope := resolveRequestScope(req)

	if scope.OrganizationID != 3 {
		t.Fatalf("expected the path org (3) to outrank the body org (42), got %d", scope.OrganizationID)
	}
}

func TestResolveRequestScopeStillReadsQueryWhenPathAndBodyAreSilent(t *testing.T) {
	// Routes that legitimately carry the scope in the query keep working.
	req := httptest.NewRequest(http.MethodGet, "/v1/usage?organization_id=12", http.NoBody)

	scope := resolveRequestScope(req)

	if scope.Kind != contract.ScopeOrg || scope.ID != 12 {
		t.Fatalf("expected org 12 from the query string, got %q/%d", scope.Kind, scope.ID)
	}
}

func TestResolveRequestScopePathSettlesOnMostSpecific(t *testing.T) {
	// Within a single source the highest-ranked kind still wins, and the org
	// stays available as context. (Pure path-parsing mechanism: no such route
	// is registered today, but scopeFromPath is route-agnostic.)
	req := httptest.NewRequest(http.MethodGet, "/v1/organization/3/teams/7", http.NoBody)

	scope := resolveRequestScope(req)

	if scope.Kind != contract.ScopeTeam || scope.ID != 7 {
		t.Fatalf("expected team 7, got %q/%d", scope.Kind, scope.ID)
	}
	if scope.OrganizationID != 3 {
		t.Fatalf("expected org 3 context, got %d", scope.OrganizationID)
	}
}

func TestStaticScopePolicyStripsRequestSuppliedOrganization(t *testing.T) {
	// /v1/admin/active-org/* is ScopeStatic at org scope: the target is the
	// caller's active org, which only Auth's identity lookup knows. A
	// request-supplied organization_id must not reach the check — with it, an
	// admin of org B passed the gate for org A's member management.
	scope := resolveRequestScope(httptest.NewRequest(http.MethodPut,
		"/v1/admin/active-org/members/1001?organization_id=42", http.NoBody))
	if scope.OrganizationID != 42 {
		t.Fatalf("precondition: expected the query org to be resolved, got %d", scope.OrganizationID)
	}

	authzReq, err := gatewayAuthorizationRequest(contract.ServiceCore,
		http.MethodPut, "/v1/admin/active-org/members/1001", scope)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if authzReq.Permission != "org.admin" {
		t.Fatalf("expected the org.admin gate, got %q", authzReq.Permission)
	}
	if authzReq.Scope.Kind != contract.ScopeOrg {
		t.Fatalf("expected org scope kind, got %q", authzReq.Scope.Kind)
	}
	if authzReq.Scope.ID != 0 {
		t.Fatalf("expected no scope id on a static-scope route, got %d", authzReq.Scope.ID)
	}
	if authzReq.OrganizationID != 0 {
		t.Fatalf("expected the request-supplied organization_id to be stripped, got %d", authzReq.OrganizationID)
	}
	if authzReq.ParentTeamID != 0 {
		t.Fatalf("expected the request-supplied team id to be stripped, got %d", authzReq.ParentTeamID)
	}
}

func TestStaticScopePolicyStripsOrganizationOnRBACAdmin(t *testing.T) {
	// Same for /v1/admin/rbac — the surface that can grant arbitrary roles.
	scope := resolveRequestScope(httptest.NewRequest(http.MethodPost,
		"/v1/admin/rbac/assignments?organization_id=42", http.NoBody))

	authzReq, err := gatewayAuthorizationRequest(contract.ServiceCore,
		http.MethodPost, "/v1/admin/rbac/assignments", scope)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if authzReq.OrganizationID != 0 {
		t.Fatalf("expected organization_id to be stripped, got %d", authzReq.OrganizationID)
	}
}

func TestUnmatchedRouteKeepsResolvedScope(t *testing.T) {
	// Paths with no policy entry are forwarded authenticated-only, and the
	// resolved scope must survive for the upstream's own checks — the strip
	// applies exclusively to ScopeStatic policies.
	req := httptest.NewRequest(http.MethodGet, "/v1/conversations?organization_id=7", http.NoBody)
	scope := resolveRequestScope(req)

	authzReq, err := gatewayAuthorizationRequest(contract.ServiceCore,
		http.MethodGet, "/v1/conversations", scope)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authzReq.OrganizationID != 7 {
		t.Fatalf("expected the resolved org to survive on a policy-less route, got %d", authzReq.OrganizationID)
	}
}

// The ScopeStatic strip has to survive into the MINTED TOKEN, not just the
// authorization check. mintCoreToken used to re-resolve the raw request, which
// put the caller's chosen organization straight back — and on an auth-only
// route (no permission, so auth is never consulted) nothing else stood in the
// way of ?organization_id=<victim> reaching Core's orgscope filter.
func TestStaticScopeStripSurvivesIntoTheMintedScope(t *testing.T) {
	// GET /v1/models is org-scoped, ScopeStatic, and carries NO permission —
	// the exact shape that skips the authorize call.
	req := httptest.NewRequest(http.MethodGet, "/v1/models?organization_id=42", http.NoBody)
	scope := resolveRequestScope(req)
	if scope.OrganizationID != 42 {
		t.Fatalf("precondition: expected the query org to resolve, got %d", scope.OrganizationID)
	}

	authzReq, err := gatewayAuthorizationRequest(contract.ServiceCore,
		http.MethodGet, "/v1/models", scope)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if authzReq.OrganizationID != 0 {
		t.Fatalf("the request-supplied org must be stripped, got %d", authzReq.OrganizationID)
	}

	// The minted scope is built from authzReq, so it inherits the strip. A
	// caller with no identity org gets no org attribution at all.
	minted := requestScope{
		Kind:           authzReq.Scope.Kind,
		ID:             authzReq.Scope.ID,
		OrganizationID: authzReq.OrganizationID,
		ParentTeamID:   authzReq.ParentTeamID,
	}
	if minted.OrganizationID != 0 {
		t.Fatalf("the minted scope must not carry the caller's chosen org, got %d", minted.OrganizationID)
	}
}

// Exercise extraction, auth-only admission and actual signed delegation. Merely
// testing mediaScope with an injected principal cannot catch scope laundering in
// the gateway, where orgless identities used to inherit the submitted org.
func TestMediaScopeUsesOnlyAuthenticatedOrganization(t *testing.T) {
	for _, identity := range []struct {
		name, payload string
		org           int64
	}{
		{"orgless_user", `{"id":"23","auth_method":"jwt"}`, 0},
		{"orgless_key", `{"id":"23","auth_method":"api_key","api_key_id":"test-key","key_class":"inference"}`, 0},
		{"active_user", `{"id":"23","auth_method":"jwt","active_organization_id":7}`, 7},
		{"bound_key", `{"id":"23","auth_method":"api_key","api_key_id":"test-key","key_class":"inference","organization_id":9,"active_organization_id":7}`, 9},
		{"agent_key", `{"id":"23","auth_method":"api_key","api_key_id":"test-key","key_class":"inference","organization_id":9,"active_organization_id":7,"service_account_id":"sa_00000001"}`, 9},
	} {
		t.Run(identity.name, func(t *testing.T) {
			authStub := &classedAuthStub{identity: identity.payload}
			auth := authStub.server(t)
			defer auth.Close()
			var delegated string
			core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				delegated = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer core.Close()
			router, jwks := testGatewayRouter(t, auth.URL, core.URL)
			for _, route := range []struct{ method, path string }{
				{http.MethodPost, "/media"}, {http.MethodPost, "/media/upload"},
				{http.MethodGet, "/media/owned"}, {http.MethodGet, "/media/owned/metadata"},
				{http.MethodGet, "/media/public/owned"}, {http.MethodPost, "/files"}, {http.MethodGet, "/files/owned"},
			} {
				for _, prefix := range []string{"/v1", "/api/core"} {
					for _, source := range []string{"query", "body"} {
						t.Run(route.method+prefix+route.path+"/"+source, func(t *testing.T) {
							path, body := prefix+route.path, ""
							if source == "query" {
								path += "?organization_id=42&team_id=43&project_id=44"
							} else {
								body = `{"organization_id":42,"team_id":43,"project_id":44,"source":{"type":"data_url","data_url":"data:text/plain;base64,Zml4dHVyZQ=="}}`
							}
							req := httptest.NewRequest(route.method, path, strings.NewReader(body))
							req.Header.Set("Content-Type", "application/json")
							req.Header.Set("Authorization", "Bearer test-credential")
							response := httptest.NewRecorder()
							router.ServeHTTP(response, req)
							if response.Code != http.StatusNoContent {
								t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
							}
							claims, err := pkgdelegation.Verify(delegated, pkgdelegation.VerifyOptions{
								AcceptedAudience: contract.AudienceCore,
								AllowedPurposes:  []string{contract.PurposeCoreAccess},
								PublicKeys:       jwks,
								Revocation:       allowAllRevocation{},
							})
							if err != nil {
								t.Fatal(err)
							}
							if got := claims.PrincipalOrganizationID(); got != identity.org {
								t.Errorf("principal organization=%d, want authenticated organization %d", got, identity.org)
							}
							if claims.TokamakScopeKind != string(contract.ScopeNone) || claims.TokamakScopeID != 0 || claims.TokamakScopeOrganizationID != 0 || claims.TokamakScopeParentTeamID != 0 {
								t.Errorf("caller scope reached delegation: kind=%s id=%d org=%d team=%d", claims.TokamakScopeKind, claims.TokamakScopeID, claims.TokamakScopeOrganizationID, claims.TokamakScopeParentTeamID)
							}
						})
					}
				}
			}
			if atomic.LoadInt32(&authStub.authorizeHit) != 0 {
				t.Fatal("media must remain auth-only without a new RBAC permission")
			}
		})
	}
}
