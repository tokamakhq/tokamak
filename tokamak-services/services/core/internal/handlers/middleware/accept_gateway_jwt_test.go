package middleware

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/insightsaccess"
	coreauth "tokamak/core/internal/handlers/auth"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// mintToken builds a signed delegation JWT directly (mirrors what the
// gateway minter produces) so tests don't need to spin up the minter.
type tokenSpec struct {
	mcpGrant        *insightsaccess.Grant
	kid             string
	priv            ed25519.PrivateKey
	audience        string
	purpose         string
	subject         string
	requestID       string
	permissions     []string
	scopeKind       string
	scopeID         int64
	principalType   pkgdelegation.PrincipalType
	apiKeyID        string
	credentialClass string
	billingSubject  string
	exp             time.Time
	iat             time.Time
	nbf             time.Time
}

func TestOnboardingClaimsOnlyApplyToHumanSessions(t *testing.T) {
	for _, kind := range []pkgdelegation.PrincipalType{pkgdelegation.PrincipalUser, pkgdelegation.PrincipalAPIKey, pkgdelegation.PrincipalService} {
		claims := &pkgdelegation.Claims{TokamakPrincipalType: kind, TokamakPrincipalEmail: "verified@example.invalid", TokamakEmailVerified: true, TokamakOnboardingEligible: true}
		claims.Subject = "7"
		request := buildAR(claims)
		want := kind == pkgdelegation.PrincipalUser
		if request.Principal.EmailVerified != want || request.Principal.OnboardingEligible != want {
			t.Fatalf("nonhuman authority: %+v", request.Principal)
		}
	}
}

func mintToken(t *testing.T, s tokenSpec) string {
	t.Helper()
	now := s.iat
	if now.IsZero() {
		now = time.Now()
	}
	exp := s.exp
	if exp.IsZero() {
		exp = now.Add(30 * time.Second)
	}
	nbf := s.nbf
	if nbf.IsZero() {
		nbf = now
	}
	pType := s.principalType
	if pType == "" {
		pType = pkgdelegation.PrincipalUser
	}
	claims := pkgdelegation.Claims{
		TokamakMCPGrant: s.mcpGrant,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   s.subject,
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(nbf),
			ID:        uuid.NewString(),
		},
		TokamakPrincipalType:            pType,
		TokamakPrincipalOrganizationID:  7,
		TokamakPrincipalAPIKeyID:        s.apiKeyID,
		TokamakPrincipalCredentialClass: s.credentialClass,
		TokamakBillingSubjectID:         s.billingSubject,
		TokamakDelegationPurpose:        s.purpose,
		TokamakDelegationPermissions:    s.permissions,
		TokamakScopeKind:                s.scopeKind,
		TokamakScopeID:                  s.scopeID,
		TokamakScopeOrganizationID:      7,
		TokamakRequestID:                s.requestID,
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = s.kid
	signed, err := tok.SignedString(s.priv)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

func TestMCPDelegationCannotAuthorizeOtherResources(testContext *testing.T) {
	keyID, public, private := newKeyMaterial(testContext)
	grant := &insightsaccess.Grant{ID: "grant-a", OrganizationID: 7, Scopes: []string{insightsaccess.UsageRead}}
	token := mintToken(testContext, tokenSpec{kid: keyID, priv: private, audience: contract.AudienceCore, purpose: contract.PurposeCoreAccess, subject: "7", requestID: "request-a", permissions: []string{"authenticated"}, mcpGrant: grant})
	engine := gin.New()
	engine.Use(AcceptGatewayJWT(AcceptGatewayJWTConfig{AcceptedAudience: contract.AudienceCore, PublicKeys: coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{keyID: public}), Revocation: neverRevoked{}}, nil))
	for _, path := range []string{"/v1/mcp", "/v1/chat/completions", "/v1/usage/me/analytics/summary"} {
		engine.POST(path, func(ctx *gin.Context) {
			authorized, exists := contract.AuthorizedRequestFromContext(ctx)
			if !exists || authorized.Principal.MCPGrant == nil || authorized.Principal.MCPGrant.ID != grant.ID {
				ctx.Status(500)
				return
			}
			ctx.Status(204)
		})
		request := httptest.NewRequest(http.MethodPost, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		want := 403
		if path == "/v1/mcp" {
			want = 204
		}
		if recorder.Code != want {
			testContext.Fatalf("%s: status=%d want=%d", path, recorder.Code, want)
		}
	}
}

func newKeyMaterial(t *testing.T) (string, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519: %v", err)
	}
	return "test-kid", pub, priv
}

type metricRecorder struct {
	mu   sync.Mutex
	hits map[string]int
}

func (m *metricRecorder) record(outcome string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hits == nil {
		m.hits = map[string]int{}
	}
	m.hits[outcome]++
}

func newRecorder() *metricRecorder { return &metricRecorder{} }

func buildEngine(mw gin.HandlerFunc) *gin.Engine {
	gw := gin.New()
	gw.Use(mw)
	gw.GET("/v1/x", func(c *gin.Context) {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok {
			c.Status(http.StatusTeapot)
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"sub":             ar.Principal.Subject,
			"perm":            ar.Permission,
			"organization_id": ar.Principal.OrgID,
			"scope_kind":      string(ar.Scope.Kind),
			"scope_id":        ar.Scope.ID,
		})
	})
	gw.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"ok": true}) })
	return gw
}

func TestAcceptGatewayJWT_MissingAuthorization(t *testing.T) {
	rec := newRecorder()
	kid, pub, _ := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", w.Code)
	}
	if rec.hits["missing"] != 1 {
		t.Fatalf("missing metric = %d", rec.hits["missing"])
	}
}

func TestAcceptGatewayJWT_HealthBypass(t *testing.T) {
	rec := newRecorder()
	kid, pub, _ := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d want 200 (health bypass)", w.Code)
	}
	if rec.hits["missing"] != 0 {
		t.Fatalf("health hit should not count: %v", rec.hits)
	}
}

func TestAcceptGatewayJWT_WrongAudience(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-mcp",
		purpose:     contract.PurposeMCPConnectorOutbound,
		subject:     "1",
		requestID:   "r-1",
		permissions: []string{contract.PurposeMCPConnectorOutbound},
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", w.Code)
	}
	if rec.hits["audience"] != 1 {
		t.Fatalf("audience metric = %d", rec.hits["audience"])
	}
}

func TestAcceptGatewayJWT_WrongPurpose(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		AllowedPurposes:  []string{contract.PurposeCoreAccess}, // strict allowlist
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-core",
		purpose:     contract.PurposeMCPConnectorOutbound,
		subject:     "1",
		requestID:   "r-2",
		permissions: []string{contract.PurposeMCPConnectorOutbound},
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", w.Code)
	}
	if rec.hits["purpose"] != 1 {
		t.Fatalf("purpose metric = %d", rec.hits["purpose"])
	}
}

func TestAcceptGatewayJWT_AcceptableMCPPurpose(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
		// AllowedPurposes left default — accepts core-access + MCP / tool-call.
	}, rec.record)
	gw := buildEngine(mw)

	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-core",
		purpose:     contract.PurposeMCPConnectorOutbound,
		subject:     "1",
		requestID:   "r-3",
		permissions: []string{contract.PurposeMCPConnectorOutbound},
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d want 200", w.Code)
	}
	if rec.hits["ok"] != 1 {
		t.Fatalf("ok metric = %d", rec.hits["ok"])
	}
}

func TestAcceptGatewayJWT_StashesDelegatedToken(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := gin.New()
	gw.Use(mw)

	var token string
	gw.GET("/v1/x", func(c *gin.Context) {
		ar, ok := contract.AuthorizedRequestFromContext(c)
		if !ok {
			t.Fatal("authorized request missing")
		}
		if ar.DelegatedToken != token {
			t.Fatalf("delegated token = %q, want %q", ar.DelegatedToken, token)
		}
		c.Status(http.StatusNoContent)
	})

	token = mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-core",
		purpose:     contract.PurposeResponsesToolCall,
		subject:     "1",
		requestID:   "r-tool",
		permissions: []string{contract.PurposeResponsesToolCall},
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d want 204", w.Code)
	}
}

func TestAcceptGatewayJWT_HappyPath(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-core",
		purpose:     contract.PurposeCoreAccess,
		subject:     "42",
		requestID:   "r-happy",
		permissions: []string{contract.PurposeCoreAccess},
		scopeKind:   string(contract.ScopeTeam),
		scopeID:     62,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"scope_kind":"team"`) || !strings.Contains(w.Body.String(), `"scope_id":62`) {
		t.Fatalf("body missing delegated scope: %s", w.Body.String())
	}
}

func TestAcceptGatewayJWT_Expired(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       neverRevoked{},
	}, rec.record)
	gw := buildEngine(mw)

	past := time.Now().Add(-2 * time.Minute)
	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience: "tokamak-core", purpose: contract.PurposeCoreAccess,
		subject:     "1",
		requestID:   "r-exp",
		permissions: []string{contract.PurposeCoreAccess},
		iat:         past.Add(-time.Minute),
		exp:         past,
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", w.Code)
	}
	if rec.hits["expired"] != 1 {
		t.Fatalf("expired metric = %d (hits=%v)", rec.hits["expired"], rec.hits)
	}
}

func TestAcceptGatewayJWT_Revoked(t *testing.T) {
	rec := newRecorder()
	kid, pub, priv := newKeyMaterial(t)
	revoked := alwaysRevoked{}
	mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-core",
		PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
		Revocation:       revoked,
	}, rec.record)
	gw := buildEngine(mw)

	token := mintToken(t, tokenSpec{
		kid: kid, priv: priv,
		audience:    "tokamak-core",
		purpose:     contract.PurposeCoreAccess,
		subject:     "1",
		requestID:   "r-rev",
		permissions: []string{contract.PurposeCoreAccess},
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d want 401", w.Code)
	}
	if rec.hits["revoked"] != 1 {
		t.Fatalf("revoked metric = %d", rec.hits["revoked"])
	}
}

// TestAcceptGatewayJWT_CarriesAPIKeyID pins the canonical-key-id half of the
// delegation contract: an api_key principal's key id reaches
// contract.Principal so future per-key spend limits can key on it, while a
// key id smuggled onto a non-api_key principal is dropped — attributing a
// session request to somebody's key would misdirect that accounting.
func TestAcceptGatewayJWT_CarriesAPIKeyID(t *testing.T) {
	for _, tc := range []struct {
		name          string
		principalType pkgdelegation.PrincipalType
		claimKeyID    string
		wantKeyID     string
	}{
		{"api key principal carries its key id", pkgdelegation.PrincipalAPIKey, "3f1c9b70-key", "3f1c9b70-key"},
		{"api key principal without a key id", pkgdelegation.PrincipalAPIKey, "", ""},
		{"user principal drops a stray key id", pkgdelegation.PrincipalUser, "3f1c9b70-key", ""},
		{"service principal drops a stray key id", pkgdelegation.PrincipalService, "3f1c9b70-key", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecorder()
			kid, pub, priv := newKeyMaterial(t)
			mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
				AcceptedAudience: "tokamak-core",
				PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
				Revocation:       neverRevoked{},
			}, rec.record)

			gw := gin.New()
			gw.Use(mw)
			gw.GET("/v1/x", func(c *gin.Context) {
				ar, ok := contract.AuthorizedRequestFromContext(c)
				if !ok {
					t.Fatal("authorized request missing")
				}
				if ar.Principal.APIKeyID != tc.wantKeyID {
					t.Fatalf("Principal.APIKeyID = %q, want %q", ar.Principal.APIKeyID, tc.wantKeyID)
				}
				c.Status(http.StatusNoContent)
			})

			token := mintToken(t, tokenSpec{
				kid: kid, priv: priv,
				audience:      "tokamak-core",
				purpose:       contract.PurposeCoreAccess,
				subject:       "42",
				requestID:     "r-keyid",
				permissions:   []string{contract.PurposeCoreAccess},
				principalType: tc.principalType,
				apiKeyID:      tc.claimKeyID,
			})
			req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("status = %d want 204 (body=%s)", w.Code, w.Body.String())
			}
		})
	}
}

// TestAcceptGatewayJWT_CarriesBillingSubjectAndClass is the core half of A2b's
// claim plumbing. Three properties are asserted together because each one is a
// way the payer could silently become wrong:
//
//   - the subject arrives as an opaque string, distinct from the numeric org
//     claim (contract BS-3/PB-8);
//   - an ABSENT subject stays absent and is never defaulted from the org id —
//     PB-9 makes the billing gate fail closed on absence, and a substituted
//     value would replace that refusal with a wrong payer;
//   - the credential CLASS is dropped for non-api_key principals, exactly like
//     the key id, so a hand-crafted-but-validly-signed token cannot assert a
//     class the gateway never verified.
func TestAcceptGatewayJWT_CarriesBillingSubjectAndClass(t *testing.T) {
	for _, tc := range []struct {
		name          string
		principalType pkgdelegation.PrincipalType
		claimClass    string
		claimSubject  string
		wantClass     contract.KeyClass
		wantSubject   string
		wantPrincipal contract.PrincipalType
	}{
		{
			name:          "api key carries class and subject",
			principalType: pkgdelegation.PrincipalAPIKey,
			claimClass:    "inference",
			claimSubject:  "org_0123456789abcdef",
			wantClass:     contract.KeyClassInference,
			wantSubject:   "org_0123456789abcdef",
			wantPrincipal: contract.PrincipalAPIKey,
		},
		{
			name:          "unbound api key carries no subject",
			principalType: pkgdelegation.PrincipalAPIKey,
			claimClass:    "inference",
			claimSubject:  "",
			wantClass:     contract.KeyClassInference,
			wantSubject:   "",
			wantPrincipal: contract.PrincipalAPIKey,
		},
		{
			name:          "management class round-trips",
			principalType: pkgdelegation.PrincipalAPIKey,
			claimClass:    "MANAGEMENT",
			claimSubject:  "org_0123456789abcdef",
			wantClass:     contract.KeyClassManagement,
			wantSubject:   "org_0123456789abcdef",
			wantPrincipal: contract.PrincipalAPIKey,
		},
		{
			name:          "session principal keeps its subject but gets no class",
			principalType: pkgdelegation.PrincipalUser,
			claimClass:    "inference",
			claimSubject:  "org_0123456789abcdef",
			wantClass:     contract.KeyClassUnset,
			wantSubject:   "org_0123456789abcdef",
			wantPrincipal: contract.PrincipalUser,
		},
		{
			name:          "service principal gets no class",
			principalType: pkgdelegation.PrincipalService,
			claimClass:    "management",
			claimSubject:  "",
			wantClass:     contract.KeyClassUnset,
			wantSubject:   "",
			wantPrincipal: contract.PrincipalService,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecorder()
			kid, pub, priv := newKeyMaterial(t)
			mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
				AcceptedAudience: "tokamak-core",
				PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
				Revocation:       neverRevoked{},
			}, rec.record)

			gw := gin.New()
			gw.Use(mw)
			gw.GET("/v1/x", func(c *gin.Context) {
				ar, ok := contract.AuthorizedRequestFromContext(c)
				if !ok {
					t.Fatal("authorized request missing")
				}
				if ar.Principal.BillingSubjectID != tc.wantSubject {
					t.Errorf("BillingSubjectID = %q, want %q", ar.Principal.BillingSubjectID, tc.wantSubject)
				}
				if ar.Principal.KeyClass != tc.wantClass {
					t.Errorf("KeyClass = %q, want %q", ar.Principal.KeyClass, tc.wantClass)
				}
				if ar.Principal.Type != tc.wantPrincipal {
					t.Errorf("Principal.Type = %q, want %q", ar.Principal.Type, tc.wantPrincipal)
				}
				// The numeric org claim is 7 in every minted fixture. It must
				// stay independent of the subject: present when the subject is
				// absent, and never used to fill it in.
				if ar.Principal.OrgID != 7 {
					t.Errorf("OrgID = %d, want 7", ar.Principal.OrgID)
				}
				c.Status(http.StatusNoContent)
			})

			token := mintToken(t, tokenSpec{
				kid: kid, priv: priv,
				audience:        "tokamak-core",
				purpose:         contract.PurposeCoreAccess,
				subject:         "42",
				requestID:       "r-billing",
				permissions:     []string{contract.PurposeCoreAccess},
				principalType:   tc.principalType,
				credentialClass: tc.claimClass,
				billingSubject:  tc.claimSubject,
			})
			req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				t.Fatalf("status = %d want 204 (body=%s)", w.Code, w.Body.String())
			}
		})
	}
}

type neverRevoked struct{}

func (neverRevoked) IsRevoked(string) (bool, error) { return false, nil }

type alwaysRevoked struct{}

func (alwaysRevoked) IsRevoked(string) (bool, error) { return true, nil }

// TestAcceptGatewayJWT_FormerTransitionalPathsNowVerify guards the
// narrowed isTransitionalServiceOwnedPath skip list. /v1/pm/task-agent,
// /v1/pm/task-executions, and /api/agent-delegations (non-webhooks)
// reach Core through the compat fallback. They used to bypass AcceptGatewayJWT
// and left AuthorizedRequest unset, which downstream
// RequireAuthorizedRequest turned into a 401. Now they must verify
// against the inbound token like any other Core route — the gateway
// mints a JWT whose audience includes tokamak-core so this hop
// succeeds with audience "tokamak-core".
func TestAcceptGatewayJWT_FormerTransitionalPathsNowVerify(t *testing.T) {
	formerTransitional := []string{
		"/v1/pm/task-agent/status/task-123",
		"/v1/pm/task-executions/task-123",
		"/api/agent-delegations/task-123/status",
	}
	for _, path := range formerTransitional {
		t.Run(path, func(t *testing.T) {
			rec := newRecorder()
			kid, pub, priv := newKeyMaterial(t)
			mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
				AcceptedAudience: "tokamak-core",
				PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
				Revocation:       neverRevoked{},
			}, rec.record)
			gw := gin.New()
			gw.Use(mw)
			arSeen := false
			gw.GET(path, func(c *gin.Context) {
				if _, ok := contract.AuthorizedRequestFromContext(c); ok {
					arSeen = true
				}
				c.Status(http.StatusOK)
			})

			// No token → 401 (would have been 200 under the old skip).
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("no-token: status = %d, want 401 (path %s is no longer transitional)", w.Code, path)
			}
			if arSeen {
				t.Fatalf("AR set on no-token request to %s", path)
			}

			// With a valid Core-audience token → 200 and AR is populated.
			arSeen = false
			token := mintToken(t, tokenSpec{
				kid: kid, priv: priv,
				audience:    "tokamak-core",
				purpose:     contract.PurposeCoreAccess,
				subject:     "1",
				requestID:   "r-former-" + path,
				permissions: []string{contract.PurposeCoreAccess},
			})
			req = httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			w = httptest.NewRecorder()
			gw.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("valid-token: status = %d, want 200 (body=%s)", w.Code, w.Body.String())
			}
			if !arSeen {
				t.Fatalf("AR not populated for %s after verification", path)
			}
		})
	}
}

// TestAcceptGatewayJWT_StillSkipsWebhooksAndAuth keeps the genuine
// bypass paths (auth-service surfaces, OTLP ingest)
// at status 200 with no Authorization header — those carry HMAC /
// API-key auth that downstream middleware handles.
func TestAcceptGatewayJWT_StillSkipsWebhooksAndAuth(t *testing.T) {
	skipped := []string{
		"/api/auth/identity",
		"/auth/login",
		"/v1/me/identity",
		// OTLP ingest endpoints — runner uses X-API-Key validated by
		// the OTLPAPIKey middleware (registered alongside the route).
		// AcceptGatewayJWT must let them through unchecked so that
		// middleware can run and answer 200+{} on validation failure
		// (the OTLP retry-storm contract).
		"/v1/metrics/iss_abc/v1/logs",
		"/v1/metrics/iss_abc/v1/metrics",
		"/v1/telemetry/users/42/v1/logs",
		"/v1/telemetry/users/42/v1/metrics",
	}
	for _, path := range skipped {
		t.Run(path, func(t *testing.T) {
			rec := newRecorder()
			kid, pub, _ := newKeyMaterial(t)
			mw := AcceptGatewayJWT(AcceptGatewayJWTConfig{
				AcceptedAudience: "tokamak-core",
				PublicKeys:       coreauth.NewStaticKeyResolver(map[string]ed25519.PublicKey{kid: pub}),
				Revocation:       neverRevoked{},
			}, rec.record)
			gw := gin.New()
			gw.Use(mw)
			gw.GET(path, func(c *gin.Context) { c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			gw.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("skip-path %s: status = %d, want 200", path, w.Code)
			}
		})
	}
}

// The agent claims reach the principal only on api_key principals and only
// when the identity is well-formed — the same guard APIKeyID and KeyClass
// carry, for the same reason: a validly-signed token must not be able to
// attach an agent to a session request or smuggle an unvalidated string into
// the usage fact (workspace redesign).
func TestBuildARCarriesAgentAttributionOnlyForAPIKeys(t *testing.T) {
	claims := &pkgdelegation.Claims{
		TokamakPrincipalType:          pkgdelegation.PrincipalAPIKey,
		TokamakPrincipalAPIKeyID:      "11111111-1111-1111-1111-111111111111",
		TokamakPrincipalAgentType:     "custom",
		TokamakPrincipalAgentID:       " custom:0123456789abcdef ",
		TokamakPrincipalAgentRevision: 3,
	}
	claims.Subject = "7"
	ar := buildAR(claims)
	if ar.Principal.AgentID != "custom:0123456789abcdef" || ar.Principal.AgentType != "custom" || ar.Principal.AgentRevision != 3 {
		t.Fatalf("agent attribution not carried: %+v", ar.Principal)
	}

	// The type is derived from the validated identity, never trusted from
	// its own claim.
	claims.TokamakPrincipalAgentType = "codex"
	if got := buildAR(claims).Principal.AgentType; got != "custom" {
		t.Fatalf("agent type must follow the identity, got %q", got)
	}

	// A malformed identity is dropped whole.
	claims.TokamakPrincipalAgentID = "Support assistant"
	if p := buildAR(claims).Principal; p.AgentID != "" || p.AgentType != "" || p.AgentRevision != 0 {
		t.Fatalf("malformed identity must be dropped: %+v", p)
	}

	// So is a well-formed identity without the positive revision every
	// assignment carries: never a half-stamped triple.
	claims.TokamakPrincipalAgentID = "codex"
	claims.TokamakPrincipalAgentRevision = 0
	if p := buildAR(claims).Principal; p.AgentID != "" || p.AgentType != "" || p.AgentRevision != 0 {
		t.Fatalf("identity without a revision must be dropped: %+v", p)
	}

	// A session principal never carries one, whatever the token says.
	session := &pkgdelegation.Claims{
		TokamakPrincipalType:          pkgdelegation.PrincipalUser,
		TokamakPrincipalAgentType:     "codex",
		TokamakPrincipalAgentID:       "codex",
		TokamakPrincipalAgentRevision: 1,
	}
	session.Subject = "7"
	if p := buildAR(session).Principal; p.AgentID != "" || p.AgentType != "" || p.AgentRevision != 0 || p.Type != contract.PrincipalUser {
		t.Fatalf("session principal must not carry agent attribution: %+v", p)
	}
}

// The agent's capture ceiling is read only beside the agent it belongs to:
// a personal key or a session token cannot carry one, whatever it says.
func TestBuildARCarriesCaptureCapOnlyForAgentKeys(t *testing.T) {
	claims := &pkgdelegation.Claims{
		TokamakPrincipalType:             pkgdelegation.PrincipalAPIKey,
		TokamakPrincipalAPIKeyID:         "11111111-1111-1111-1111-111111111111",
		TokamakPrincipalServiceAccountID: "sa_0123456789abcdef0123",
		TokamakPrincipalCaptureCap:       " off ",
	}
	claims.Subject = "7"
	if p := buildAR(claims).Principal; p.CaptureCap != "off" || p.ServiceAccountID != "sa_0123456789abcdef0123" {
		t.Fatalf("agent capture cap not carried: %+v", p)
	}

	claims.TokamakPrincipalServiceAccountID = ""
	if p := buildAR(claims).Principal; p.CaptureCap != "" {
		t.Fatalf("a personal key must not carry a capture cap: %+v", p)
	}

	session := &pkgdelegation.Claims{
		TokamakPrincipalType:             pkgdelegation.PrincipalUser,
		TokamakPrincipalServiceAccountID: "sa_0123456789abcdef0123",
		TokamakPrincipalCaptureCap:       "off",
	}
	session.Subject = "7"
	if p := buildAR(session).Principal; p.CaptureCap != "" || p.ServiceAccountID != "" {
		t.Fatalf("a session principal must not carry a capture cap: %+v", p)
	}
}

// The agent's name is read only beside the agent it names, and only in the
// shape auth issues.
func TestBuildARCarriesServiceAccountNameOnlyForAgentKeys(t *testing.T) {
	claims := &pkgdelegation.Claims{
		TokamakPrincipalType:               pkgdelegation.PrincipalAPIKey,
		TokamakPrincipalAPIKeyID:           "11111111-1111-1111-1111-111111111111",
		TokamakPrincipalServiceAccountID:   "sa_0123456789abcdef0123",
		TokamakPrincipalServiceAccountName: " invoice-reader ",
	}
	claims.Subject = "7"
	if p := buildAR(claims).Principal; p.ServiceAccountName != "invoice-reader" {
		t.Fatalf("agent name not carried: %+v", p)
	}

	claims.TokamakPrincipalServiceAccountName = "Ada Lovelace"
	if p := buildAR(claims).Principal; p.ServiceAccountName != "" {
		t.Fatalf("a malformed agent name must be dropped: %+v", p)
	}

	claims.TokamakPrincipalServiceAccountName = "invoice-reader"
	claims.TokamakPrincipalServiceAccountID = ""
	if p := buildAR(claims).Principal; p.ServiceAccountName != "" {
		t.Fatalf("a personal key must not carry an agent name: %+v", p)
	}

	session := &pkgdelegation.Claims{
		TokamakPrincipalType:               pkgdelegation.PrincipalUser,
		TokamakPrincipalServiceAccountID:   "sa_0123456789abcdef0123",
		TokamakPrincipalServiceAccountName: "invoice-reader",
	}
	session.Subject = "7"
	if p := buildAR(session).Principal; p.ServiceAccountName != "" {
		t.Fatalf("a session principal must not carry an agent name: %+v", p)
	}
}
