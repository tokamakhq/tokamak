package server

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/gateway/internal/delegation"
)

type allowAllRevocation struct{}

func (allowAllRevocation) IsRevoked(string) (bool, error) { return false, nil }

func TestGatewayAuthenticatesPMRouteAndMintsDelegation(t *testing.T) {
	authorizeHit := false
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			if r.Header.Get("Authorization") != "Bearer user-token" {
				t.Fatalf("identity auth header = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7,"rbac_version":1042}`))
		case "/api/auth/authorize":
			authorizeHit = true
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"permission denied"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer auth.Close()

	var delegated string
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		delegated = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()

	router, jwks := testGatewayRouter(t, auth.URL, core.URL)
	gateway := httptest.NewServer(router)
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodGet, gateway.URL+"/api/core/widgets/teams/62?organization_id=7", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer user-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if delegated == "" {
		t.Fatal("core did not receive delegated token")
	}
	claims, err := pkgdelegation.Verify(delegated, pkgdelegation.VerifyOptions{
		AcceptedAudience: contract.AudienceCore,
		AllowedPurposes:  []string{contract.PurposeCoreAccess},
		PublicKeys:       jwks,
		Revocation:       allowAllRevocation{},
	})
	if err != nil {
		t.Fatalf("verify delegated token: %v", err)
	}
	if authorizeHit {
		t.Fatal("these routes should not call Auth authorize before Core membership checks")
	}
	if got := claims.TokamakDelegationPermissions; len(got) != 1 || got[0] != permissionAuthenticated {
		t.Fatalf("permissions = %#v, want [%s]", got, permissionAuthenticated)
	}
	if claims.TokamakScopeKind != string(contract.ScopeTeam) || claims.TokamakScopeID != 62 {
		t.Fatalf("scope = %s:%d, want team:62", claims.TokamakScopeKind, claims.TokamakScopeID)
	}
	if claims.PrincipalOrganizationID() != 7 || claims.TokamakScopeOrganizationID != 7 || claims.TokamakScopeParentTeamID != 62 {
		t.Fatalf("organization claims principal=%d scope_org=%d parent_team=%d, want 7/7/62",
			claims.PrincipalOrganizationID(), claims.TokamakScopeOrganizationID, claims.TokamakScopeParentTeamID)
	}
}

func TestGatewayStopsWhenAuthDeniesPermission(t *testing.T) {
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			_, _ = w.Write([]byte(`{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7}`))
		case "/api/auth/authorize":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"permission denied"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer auth.Close()

	coreHit := false
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()

	router, _ := testGatewayRouter(t, auth.URL, core.URL)
	gateway := httptest.NewServer(router)
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/admin/users", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer user-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if coreHit {
		t.Fatal("core should not be reached after auth denial")
	}
}

func TestGatewayTreatsUnpolicedCollectionAsAuthOnly(t *testing.T) {
	authorizeHit := false
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			_, _ = w.Write([]byte(`{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7,"rbac_version":1042}`))
		case "/api/auth/authorize":
			authorizeHit = true
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"permission denied"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer auth.Close()

	coreHit := false
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()

	router, _ := testGatewayRouter(t, auth.URL, core.URL)
	gateway := httptest.NewServer(router)
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodGet, gateway.URL+"/v1/widgets", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer user-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if authorizeHit {
		t.Fatal("collection read should not call auth authorize")
	}
	if !coreHit {
		t.Fatal("core should be reached for collection read")
	}
}

func TestGatewayForwardsUnpolicedCreateWithoutPrecheckingScope(t *testing.T) {
	authHit := false
	authorizeHit := false
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHit = true
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/auth/identity" {
			_, _ = w.Write([]byte(`{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7}`))
			return
		}
		if r.URL.Path == "/api/auth/authorize" {
			authorizeHit = true
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"permission denied"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer auth.Close()

	coreHit := false
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coreHit = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()

	router, _ := testGatewayRouter(t, auth.URL, core.URL)
	gateway := httptest.NewServer(router)
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodPost, gateway.URL+"/api/core/widgets", strings.NewReader(`{"name":"missing team"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer user-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if !authHit {
		t.Fatal("identity validation should still run before scope enforcement")
	}
	if authorizeHit {
		t.Fatal("team create should not call auth authorize before Core team admin checks")
	}
	if !coreHit {
		t.Fatal("core should be reached for team create")
	}
}

func TestGatewayForwardsUnpolicedScopedRouteAuthOnly(t *testing.T) {
	authorizeHit := false
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			_, _ = w.Write([]byte(`{"id":"23","email":"user@corp.test","auth_method":"jwt","organization_id":7,"rbac_version":1042}`))
		case "/api/auth/authorize":
			authorizeHit = true
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"allowed":false,"reason":"permission denied"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer auth.Close()

	var forwardedPath string
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardedPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer core.Close()

	router, _ := testGatewayRouter(t, auth.URL, core.URL)
	gateway := httptest.NewServer(router)
	defer gateway.Close()

	req, err := http.NewRequest(http.MethodGet, gateway.URL+"/v1/widgets/teams/62?organization_id=7", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer user-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if authorizeHit {
		t.Fatal("the scoped route should not call auth authorize before Core membership checks")
	}
	if forwardedPath != "/v1/widgets/teams/62" {
		t.Fatalf("forwarded path = %q, want /v1/widgets/teams/62", forwardedPath)
	}
}

func testGatewayRouter(t *testing.T, authURL, coreURL string) (*gin.Engine, *delegation.JWKS) {
	t.Helper()
	return testGatewayRouterWith(t, authURL, coreURL, "")
}

func testGatewayRouterWithADS(t *testing.T, authURL, coreURL, adsURL string) (*gin.Engine, *delegation.JWKS) {
	t.Helper()
	_ = adsURL // retained for call-site compatibility; no separate service is started.
	return testGatewayRouterWith(t, authURL, coreURL, "")
}

// testGatewayRouterWithBilling builds a router whose /v1/billing/* mount
// points at billingURL. Passing "" leaves the billing surface unmounted,
// which is the production default until TOKAMAK_BILLING_URL is set.
func testGatewayRouterWithBilling(t *testing.T, authURL, coreURL, billingURL string) (*gin.Engine, *delegation.JWKS) {
	t.Helper()
	return testGatewayRouterWith(t, authURL, coreURL, billingURL)
}

func testGatewayRouterWith(t *testing.T, authURL, coreURL, billingURL string) (*gin.Engine, *delegation.JWKS) {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	minter, err := delegation.NewMinter("test-kid", privateKey)
	if err != nil {
		t.Fatal(err)
	}
	jwks := delegation.NewJWKS(map[string]ed25519.PublicKey{"test-kid": publicKey})
	router, err := NewRouter(Config{
		HTTPPort:    8080,
		MetricsPort: 9092,
		CoreURL:     coreURL,
		AuthURL:     authURL,
		BillingURL:  billingURL,
	}, minter, jwks)
	if err != nil {
		t.Fatal(err)
	}
	return router, jwks
}
