package server

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/insightsaccess"
	"tokamak/gateway/internal/delegation"
)

func mcpTestGateway(testContext *testing.T, authURL, coreURL string) (*gin.Engine, *delegation.JWKS) {
	testContext.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		testContext.Fatal(err)
	}
	minter, err := delegation.NewMinter("mcp-test", privateKey)
	if err != nil {
		testContext.Fatal(err)
	}
	keys := delegation.NewJWKS(map[string]ed25519.PublicKey{"mcp-test": publicKey})
	router, err := NewRouter(Config{HTTPPort: 8080, MetricsPort: 9092, AuthURL: authURL, CoreURL: coreURL, MCPPublicURL: "https://api.example.test"}, minter, keys)
	if err != nil {
		testContext.Fatal(err)
	}
	return router, keys
}

func TestMCPTokenProxyReplacesSpoofedClientAddresses(t *testing.T) {
	// Use auth's production Gin defaults: it trusts the private gateway hop.
	authRouter := gin.New()
	authRouter.POST("/auth/mcp/token", func(c *gin.Context) {
		c.String(http.StatusOK, c.ClientIP())
	})
	auth := httptest.NewServer(authRouter)
	defer auth.Close()
	for _, trusted := range [][]string{nil, {"10.0.0.0/8"}} {
		t.Run(strings.Join(trusted, ","), func(t *testing.T) {
			proxy, err := serviceProxy(Config{}, auth.URL, "auth")
			if err != nil {
				t.Fatal(err)
			}
			router := gin.New()
			router.Use(resolveClientIP(mustResolver(newClientIPResolver(trusted, "test"))))
			router.POST("/auth/mcp/token", proxy)
			for _, spoof := range []string{"192.0.2.10", "192.0.2.11"} {
				request := httptest.NewRequest(http.MethodPost, "/auth/mcp/token", nil)
				ctx, cancel := context.WithCancel(request.Context())
				t.Cleanup(cancel)
				request = request.WithContext(ctx)
				request.RemoteAddr = "10.0.0.1:1234"
				request.Header.Set("X-Forwarded-For", spoof+", 203.0.113.7")
				request.Header.Set("X-Real-IP", spoof)
				request.Header.Set("Forwarded", "for="+spoof)
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				want := "10.0.0.1"
				if len(trusted) > 0 {
					want = "203.0.113.7"
				}
				if recorder.Code != http.StatusOK || recorder.Body.String() != want {
					t.Fatalf("auth client address = %q (status %d), want %q", recorder.Body.String(), recorder.Code, want)
				}
			}
		})
	}
}

// A person's OAuth grant: the email header is optional (a standard MCP client
// sends none) but one that is sent must name the grant's account. The fake
// auth below never checks the email, so the gateway's own check is what
// refuses the spoof.
func TestMCPGatewayPinsGrantAndChecksEmailWhenSent(testContext *testing.T) {
	identityHits, coreHits := 0, 0
	var forwardedEmail string
	var forwardedPresent bool
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		identityHits++
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path != "/api/auth/mcp/identity" || request.Header.Get("Authorization") != "Bearer mcp-test-access" {
			writer.WriteHeader(401)
			_, _ = io.WriteString(writer, `{"error":"invalid_token"}`)
			return
		}
		forwardedEmail = request.Header.Get(insightsaccess.EmailHeader)
		_, forwardedPresent = request.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)]
		_ = json.NewEncoder(writer).Encode(identityResponse{ID: "7", Email: "owner@example.test", AuthMethod: "mcp", OrganizationID: 42, ActiveOrganizationID: 999, RBACVersion: 8, MCPGrant: &insightsaccess.Grant{ID: "grant-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead, insightsaccess.InsightsRead}, Permissions: []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}}})
	}))
	defer auth.Close()
	var token string
	var leakedCredential bool
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		leakedCredential = request.Header.Get("Authorization") == "Bearer mcp-test-access" || request.Header.Get("X-API-Key") != ""
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	for _, method := range []string{"initialize", "tools/list", "tools/call", "notifications/initialized", "ping"} {
		// "" sends no header at all; "   " sends a present blank one, an
		// assertion that cannot match.
		for _, email := range []string{"", "   ", "spoofed@example.test", "owner@example.test"} {
			testContext.Run(method+"/"+email, func(testContext *testing.T) {
				before := coreHits
				request := httptest.NewRequest(http.MethodPost, "/v1/mcp?organization_id=999", strings.NewReader(`{"jsonrpc":"2.0","method":"`+method+`"}`))
				request.Header.Set("Authorization", "Bearer mcp-test-access")
				if email != "" {
					request.Header[http.CanonicalHeaderKey(insightsaccess.EmailHeader)] = []string{email}
				}
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				router.ServeHTTP(recorder, request)
				if forwardedEmail != strings.TrimSpace(email) || forwardedPresent != (email != "") {
					testContext.Fatalf("auth saw email %q (present %v), want %q", forwardedEmail, forwardedPresent, email)
				}
				if email == "spoofed@example.test" || email == "   " {
					if recorder.Code != 403 || coreHits != before || !strings.Contains(recorder.Body.String(), "email_mismatch") {
						testContext.Fatalf("spoof reached core: status=%d body=%s", recorder.Code, recorder.Body.String())
					}
					return
				}
				if recorder.Code != 202 || leakedCredential {
					testContext.Fatalf("forwarding: status=%d leaked=%v body=%s", recorder.Code, leakedCredential, recorder.Body.String())
				}
				claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
				if err != nil {
					testContext.Fatal(err)
				}
				if claims.TokamakMCPGrant == nil || claims.TokamakMCPGrant.OrganizationID != 42 || claims.PrincipalOrganizationID() != 42 || claims.TokamakMCPGrant.ID != "grant-a" || claims.TokamakScopeOrganizationID == 999 {
					testContext.Fatalf("grant binding lost: %+v", claims)
				}
			})
		}
	}
	if identityHits != 20 {
		testContext.Fatalf("live identity checks=%d", identityHits)
	}
	for _, credential := range []string{"", "inference-key", "management-key", "service-token"} {
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{}`))
		request.Header.Set(insightsaccess.EmailHeader, "owner@example.test")
		if credential != "" {
			request.Header.Set("Authorization", "Bearer "+credential)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != 401 || !strings.Contains(recorder.Header().Get("WWW-Authenticate"), "oauth-protected-resource/v1/mcp") {
			testContext.Fatalf("credential refusal status=%d headers=%v", recorder.Code, recorder.Header())
		}
	}
	before := coreHits
	request := httptest.NewRequest(http.MethodGet, "/v1/usage/me/analytics/summary", nil)
	request.Header.Set("Authorization", "Bearer mcp-test-access")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != 401 || coreHits != before {
		testContext.Fatalf("MCP token escaped resource boundary: %d", recorder.Code)
	}
}

func TestMCPGatewayFailsClosedOnOrganizationDisabledAndMalformedIdentity(testContext *testing.T) {
	for _, disabled := range []bool{false, true} {
		coreHits, authHits := 0, 0
		auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			authHits++
			if disabled {
				writer.WriteHeader(http.StatusUnauthorized)
				return
			}
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"id":"7","email":"owner@example.test","organization_id":42,"auth_method":"jwt"}`)
		}))
		core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { coreHits++; writer.WriteHeader(204) }))
		router, _ := mcpTestGateway(testContext, auth.URL, core.URL)
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", nil)
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set(insightsaccess.EmailHeader, "owner@example.test")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		want := 502
		if disabled {
			want = 401
		}
		if recorder.Code != want || coreHits != 0 || authHits != 1 {
			testContext.Fatalf("status=%d core=%d auth=%d", recorder.Code, coreHits, authHits)
		}
		auth.Close()
		core.Close()
	}
}

func TestMCPGatewayServiceTokenActsForAnAgent(testContext *testing.T) {
	serviceGrant := func() *insightsaccess.Grant {
		return &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission}, ServiceAccountID: "sa_0123456789abcdef", ServiceAccountName: "slack-jan"}
	}
	identity := identityResponse{ID: "88", Subject: "sa_0123456789abcdef", AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: serviceGrant()}
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path != "/api/auth/mcp/identity" {
			writer.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(writer).Encode(identity)
	}))
	defer auth.Close()
	coreHits := 0
	var token string
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	send := func(path, email string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		if email != "" {
			request.Header.Set(insightsaccess.EmailHeader, email)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	if recorder := send("/v1/mcp", ""); recorder.Code != 202 || coreHits != 1 {
		testContext.Fatalf("service token: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
	if err != nil {
		testContext.Fatal(err)
	}
	if grant := claims.TokamakMCPGrant; grant == nil || !grant.Service() || grant.ServiceAccountID != "sa_0123456789abcdef" || claims.TokamakPrincipalEmail != "" || claims.TokamakPrincipalServiceAccountID != "" || claims.PrincipalOrganizationID() != 42 {
		testContext.Fatalf("service grant binding: %+v", claims)
	}

	// A caller naming a member must get that member back from auth; an
	// agent identity answered for a named member fails closed.
	if recorder := send("/v1/mcp", "owner@example.test"); recorder.Code != 502 || coreHits != 1 {
		testContext.Fatalf("asserted email answered as the agent: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if recorder := send("/v1/chat/completions", ""); recorder.Code != 401 || coreHits != 1 {
		testContext.Fatalf("service token escaped the MCP resource: %d", recorder.Code)
	}

	for name, corrupt := range map[string]func(*identityResponse){
		"an email": func(response *identityResponse) { response.Email = "owner@example.test" },
		"no agent": func(response *identityResponse) { response.MCPGrant.ServiceAccountID = "" },
		"summaries": func(response *identityResponse) {
			response.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		},
		"permissions beyond scope": func(response *identityResponse) {
			response.MCPGrant.Permissions = []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}
		},
		"an api-key agent claim": func(response *identityResponse) { response.ServiceAccountID = "sa_0123456789abcdef" },
		"a human grant naming an agent": func(response *identityResponse) {
			response.AuthMethod, response.Email = "mcp", "owner@example.test"
		},
	} {
		identity = identityResponse{ID: "88", Subject: "sa_0123456789abcdef", AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: serviceGrant()}
		corrupt(&identity)
		email := ""
		if identity.AuthMethod == "mcp" {
			email = "owner@example.test"
		}
		if recorder := send("/v1/mcp", email); recorder.Code != 502 || coreHits != 1 {
			testContext.Fatalf("%s: status=%d body=%s", name, recorder.Code, recorder.Body.String())
		}
	}
}

// An organization's service token acts as the organization's
// MCP principal, or for the member its caller names; any other shape fails
// closed.
func TestMCPGatewayOrganizationTokenActsForTheOrganization(testContext *testing.T) {
	organizationGrant := func() *insightsaccess.Grant {
		return &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission}, Owner: insightsaccess.OwnerOrganization, TokenName: "example-app"}
	}
	identity := identityResponse{ID: "88", Subject: "organization:42", AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: organizationGrant()}
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path != "/api/auth/mcp/identity" {
			writer.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(writer).Encode(identity)
	}))
	defer auth.Close()
	coreHits := 0
	var token string
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	send := func(path, email string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		if email != "" {
			request.Header.Set(insightsaccess.EmailHeader, email)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	verify := func() *pkgdelegation.Claims {
		claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
		if err != nil {
			testContext.Fatal(err)
		}
		return claims
	}

	if recorder := send("/v1/mcp", ""); recorder.Code != 202 || coreHits != 1 {
		testContext.Fatalf("organization token: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	claims := verify()
	if grant := claims.TokamakMCPGrant; grant == nil || !grant.Service() || !grant.OrganizationOwned() || grant.TokenName != "example-app" || grant.ServiceAccountID != "" || claims.Subject != "88" || claims.TokamakPrincipalEmail != "" || claims.PrincipalOrganizationID() != 42 {
		testContext.Fatalf("organization grant binding: %+v", claims)
	}
	if recorder := send("/v1/chat/completions", ""); recorder.Code != 401 || coreHits != 1 {
		testContext.Fatalf("organization token escaped the MCP resource: %d", recorder.Code)
	}
	// An organization identity answered for a named member fails closed.
	if recorder := send("/v1/mcp", "ana@example.test"); recorder.Code != 502 || coreHits != 1 {
		testContext.Fatalf("asserted email answered as the organization: status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	// Acting for the member the caller names.
	identity = identityResponse{ID: "7", Subject: "user-ana", Email: "ana@example.test", EmailVerified: true, AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: organizationGrant()}
	identity.MCPGrant.OnBehalfOf, identity.MCPGrant.Permissions = "ana@example.test", []string{}
	if recorder := send("/v1/mcp", "Ana@example.test"); recorder.Code != 202 || coreHits != 2 {
		testContext.Fatalf("organization token for a member: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if claims := verify(); !claims.TokamakMCPGrant.Delegated() || !claims.TokamakMCPGrant.OrganizationOwned() || claims.TokamakPrincipalEmail != "ana@example.test" {
		testContext.Fatalf("delegated organization grant: %+v", claims)
	}

	// A malformed label is dropped, not fatal.
	identity = identityResponse{ID: "88", Subject: "organization:42", AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: organizationGrant()}
	identity.MCPGrant.TokenName = " padded "
	if recorder := send("/v1/mcp", ""); recorder.Code != 202 || coreHits != 3 || verify().TokamakMCPGrant.TokenName != "" {
		testContext.Fatalf("malformed token name: status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	for name, corrupt := range map[string]func(*identityResponse){
		"an email":                  func(response *identityResponse) { response.Email = "owner@example.test" },
		"an agent beside the owner": func(response *identityResponse) { response.MCPGrant.ServiceAccountID = "sa_0123456789abcdef" },
		"an unknown owner":          func(response *identityResponse) { response.MCPGrant.Owner = "team" },
		"summaries": func(response *identityResponse) {
			response.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		},
		"permissions beyond scope": func(response *identityResponse) {
			response.MCPGrant.Permissions = []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}
		},
		"another organization": func(response *identityResponse) { response.MCPGrant.OrganizationID = 43 },
		"a human grant naming an owner": func(response *identityResponse) {
			response.AuthMethod, response.Email = "mcp", "owner@example.test"
		},
	} {
		identity = identityResponse{ID: "88", Subject: "organization:42", AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42, MCPGrant: organizationGrant()}
		corrupt(&identity)
		email := ""
		if identity.AuthMethod == "mcp" {
			email = "owner@example.test"
		}
		if recorder := send("/v1/mcp", email); recorder.Code != 502 || coreHits != 3 {
			testContext.Fatalf("%s: status=%d body=%s", name, recorder.Code, recorder.Body.String())
		}
	}
}

func TestMCPGatewayServiceTokenActsForAMember(testContext *testing.T) {
	delegatedIdentity := func() identityResponse {
		return identityResponse{ID: "7", Subject: "user-ana", Email: "Ana@example.test", EmailVerified: true, AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42,
			MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead, insightsaccess.InsightsRead}, Permissions: []string{insightsaccess.UsagePermission}, ServiceAccountID: "sa_0123456789abcdef", ServiceAccountName: "slack-jan", OnBehalfOf: "ana@example.test"}}
	}
	identity := delegatedIdentity()
	var askedFor string
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		askedFor = request.Header.Get(insightsaccess.EmailHeader)
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(identity)
	}))
	defer auth.Close()
	coreHits := 0
	var token, coreEmail string
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		coreEmail = request.Header.Get(insightsaccess.EmailHeader)
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	send := func(email string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(insightsaccess.EmailHeader, email)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	if recorder := send("ana@example.test"); recorder.Code != 202 || coreHits != 1 {
		testContext.Fatalf("delegated: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if askedFor != "ana@example.test" || coreEmail != "ana@example.test" {
		testContext.Fatalf("member email not carried: auth=%q core=%q", askedFor, coreEmail)
	}
	claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
	if err != nil {
		testContext.Fatal(err)
	}
	if grant := claims.TokamakMCPGrant; grant == nil || !grant.Delegated() || grant.OnBehalfOf != "ana@example.test" || grant.ServiceAccountID != "sa_0123456789abcdef" ||
		claims.Subject != "7" || claims.TokamakPrincipalEmail != "Ana@example.test" || !claims.TokamakEmailVerified || claims.PrincipalOrganizationID() != 42 {
		testContext.Fatalf("delegated grant binding: %+v", claims)
	}

	for name, corrupt := range map[string]func(*identityResponse){
		"another member's email":   func(response *identityResponse) { response.Email = "member@example.test" },
		"an unverified email":      func(response *identityResponse) { response.EmailVerified = false },
		"a grant for someone else": func(response *identityResponse) { response.MCPGrant.OnBehalfOf = "member@example.test" },
		"no member on the grant":   func(response *identityResponse) { response.MCPGrant.OnBehalfOf = "" },
		"no agent":                 func(response *identityResponse) { response.MCPGrant.ServiceAccountID = "" },
		"permissions beyond scope": func(response *identityResponse) {
			response.MCPGrant.Scopes = []string{insightsaccess.UsageRead}
			response.MCPGrant.Permissions = []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}
		},
		"summaries": func(response *identityResponse) {
			response.MCPGrant.Scopes = []string{insightsaccess.InsightsRead, insightsaccess.SummariesRead}
		},
		"a human grant naming a member": func(response *identityResponse) {
			response.AuthMethod, response.MCPGrant.ServiceAccountID, response.MCPGrant.ServiceAccountName = "mcp", "", ""
		},
	} {
		identity = delegatedIdentity()
		corrupt(&identity)
		if recorder := send("ana@example.test"); recorder.Code != 502 || coreHits != 1 {
			testContext.Fatalf("%s: status=%d body=%s", name, recorder.Code, recorder.Body.String())
		}
	}
}

func TestMCPGatewayServiceTokenAliasAndMemberRefusal(testContext *testing.T) {
	aliased := func() identityResponse {
		return identityResponse{ID: "7", Subject: "user-casey", Email: "casey@example.com", EmailVerified: true, AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42,
			MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{}, ServiceAccountID: "sa_0123456789abcdef", OnBehalfOf: "casey@example.com", RequestedAs: "casey@corp.test"}}
	}
	identity, refuse := aliased(), false
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if refuse {
			writer.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(writer).Encode(map[string]string{"error": "no active member of this organization has the email in X-Tokamak-User-Email", "code": "member_not_found"})
			return
		}
		_ = json.NewEncoder(writer).Encode(identity)
	}))
	defer auth.Close()
	coreHits := 0
	var token string
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	send := func(email string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set(insightsaccess.EmailHeader, email)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	if recorder := send("casey@corp.test"); recorder.Code != 202 || coreHits != 1 {
		testContext.Fatalf("alias: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
	if err != nil {
		testContext.Fatal(err)
	}
	if grant := claims.TokamakMCPGrant; grant == nil || grant.OnBehalfOf != "casey@example.com" || grant.RequestedAs != "casey@corp.test" || claims.TokamakPrincipalEmail != "casey@example.com" {
		testContext.Fatalf("aliased grant binding: %+v", claims)
	}
	for name, corrupt := range map[string]func(*identityResponse){
		"an alias for another person":      func(response *identityResponse) { response.MCPGrant.RequestedAs = "boss@corp.test" },
		"an alias the caller did not send": func(response *identityResponse) { response.MCPGrant.RequestedAs = "casey@other.ai" },
		"the alias as the principal":       func(response *identityResponse) { response.Email = "casey@corp.test" },
	} {
		identity = aliased()
		corrupt(&identity)
		if recorder := send("casey@corp.test"); recorder.Code != 502 || coreHits != 1 {
			testContext.Fatalf("%s: status=%d body=%s", name, recorder.Code, recorder.Body.String())
		}
	}
	// A person auth does not know is a refusal about them, not the token:
	// mirrored as 403 member_not_found, never a 401 that sends an MCP client
	// back through login.
	refuse = true
	recorder := send("stranger@corp.test")
	if recorder.Code != 403 || !strings.Contains(recorder.Body.String(), "member_not_found") || coreHits != 1 {
		testContext.Fatalf("member refusal: status=%d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}

// TestMCPGatewayServiceTokenActsByDelegation: an application's token names a
// member by account id (ActForHeader); auth must answer a grant for exactly
// that account under a recorded delegation, and the header reaches core.
func TestMCPGatewayServiceTokenActsByDelegation(testContext *testing.T) {
	const account = "usr_0123456789abcdef0123456789abcdef"
	delegatedIdentity := func() identityResponse {
		return identityResponse{ID: "7", Subject: "user-ana", Email: "ana@example.test", EmailVerified: true, AuthMethod: insightsaccess.AuthMethodService, OrganizationID: 42,
			MCPGrant: &insightsaccess.Grant{ID: "token-a", OrganizationID: 42, Scopes: []string{insightsaccess.UsageRead}, Permissions: []string{insightsaccess.UsagePermission},
				Owner: insightsaccess.OwnerOrganization, TokenName: "example-app", OnBehalfOf: "ana@example.test", ActingFor: account, DelegationID: "d-1", ApplicationID: "example-app"}}
	}
	identity := delegatedIdentity()
	var askedFor, askedEmail string
	auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		askedFor, askedEmail = request.Header.Get(insightsaccess.ActForHeader), request.Header.Get(insightsaccess.EmailHeader)
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(identity)
	}))
	defer auth.Close()
	coreHits := 0
	var token, coreActFor string
	core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		coreHits++
		token = strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		coreActFor = request.Header.Get(insightsaccess.ActForHeader)
		writer.WriteHeader(http.StatusAccepted)
	}))
	defer core.Close()
	router, keys := mcpTestGateway(testContext, auth.URL, core.URL)
	send := func(headers map[string]string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			request.Header.Set(k, v)
		}
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	if recorder := send(map[string]string{insightsaccess.ActForHeader: account}); recorder.Code != 202 || coreHits != 1 {
		testContext.Fatalf("delegated: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if askedFor != account || askedEmail != "" || coreActFor != account {
		testContext.Fatalf("account not carried: auth=%q/%q core=%q", askedFor, askedEmail, coreActFor)
	}
	claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{AcceptedAudience: contract.AudienceCore, AllowedPurposes: []string{contract.PurposeCoreAccess}, PublicKeys: keys, Revocation: allowAllRevocation{}})
	if err != nil {
		testContext.Fatal(err)
	}
	if grant := claims.TokamakMCPGrant; grant == nil || !grant.ActsFor(account) || grant.DelegationID != "d-1" || claims.Subject != "7" {
		testContext.Fatalf("delegated grant binding: %+v", claims)
	}

	for name, corrupt := range map[string]func(*identityResponse){
		"another account":        func(r *identityResponse) { r.MCPGrant.ActingFor = "usr_ffffffffffffffffffffffffffffffff" },
		"no consent":             func(r *identityResponse) { r.MCPGrant.DelegationID = "" },
		"no application":         func(r *identityResponse) { r.MCPGrant.ApplicationID = "" },
		"another member's email": func(r *identityResponse) { r.Email = "member@example.test" },
		"an unverified email":    func(r *identityResponse) { r.EmailVerified = false },
		"an email alias":         func(r *identityResponse) { r.MCPGrant.RequestedAs = "ana@alias.test" },
		"permissions beyond scope": func(r *identityResponse) {
			r.MCPGrant.Permissions = []string{insightsaccess.UsagePermission, insightsaccess.InsightsPermission}
		},
		"the organization itself": func(r *identityResponse) { r.MCPGrant.OnBehalfOf, r.MCPGrant.ActingFor = "", "" },
	} {
		identity = delegatedIdentity()
		corrupt(&identity)
		if recorder := send(map[string]string{insightsaccess.ActForHeader: account}); recorder.Code != 502 || coreHits != 1 {
			testContext.Fatalf("%s: status=%d body=%s", name, recorder.Code, recorder.Body.String())
		}
	}
	// A delegated grant answering an email request, or both headers at once.
	identity = delegatedIdentity()
	if recorder := send(map[string]string{insightsaccess.EmailHeader: "ana@example.test"}); recorder.Code != 502 {
		testContext.Fatalf("delegated grant for an email request: status=%d", recorder.Code)
	}
	if recorder := send(map[string]string{insightsaccess.EmailHeader: "ana@example.test", insightsaccess.ActForHeader: account}); recorder.Code != 502 || coreHits != 1 {
		testContext.Fatalf("both headers: status=%d", recorder.Code)
	}
}

// TestMCPGatewayMirrorsDelegationRefusals: auth's refusals about the actor of
// an application's token are about the request or the member's consent, not
// the token, so they reach the caller with their status and code.
func TestMCPGatewayMirrorsDelegationRefusals(testContext *testing.T) {
	for code, status := range map[string]int{"delegation_required": 403, "delegation_scope": 403, "email_actor_disabled": 403, "actor_conflict": 400} {
		auth := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(status)
			_ = json.NewEncoder(writer).Encode(map[string]string{"error": "refused", "code": code})
		}))
		core := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			testContext.Errorf("%s reached core", code)
		}))
		router, _ := mcpTestGateway(testContext, auth.URL, core.URL)
		request := httptest.NewRequest(http.MethodPost, "/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+insightsaccess.ServiceTokenPrefix+"secret")
		request.Header.Set("Content-Type", "application/json")
		// A public account identifier, deliberately low-entropy rather than a credential-shaped fixture.
		request.Header.Set(insightsaccess.ActForHeader, "usr_"+strings.Repeat("a", 32))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != status || !strings.Contains(recorder.Body.String(), code) {
			testContext.Fatalf("%s: status=%d body=%s", code, recorder.Code, recorder.Body.String())
		}
		auth.Close()
		core.Close()
	}
}
