package serviceauth_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	pkgdelegation "tokamak/contract/authz/delegation"
	"tokamak/contract/serviceauth"
)

type staticKeys struct{ k map[string]ed25519.PublicKey }

func (s staticKeys) PublicKey(kid string) (ed25519.PublicKey, error) {
	if v, ok := s.k[kid]; ok {
		return v, nil
	}
	return nil, pkgdelegation.ErrUnknownKey
}

func TestAcceptGatewayJWT_SkipPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mw := serviceauth.AcceptGatewayJWT(serviceauth.AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-ads",
		AllowedPurposes:  []string{"ads-access"},
		PublicKeys:       staticKeys{},
		SkipPath:         func(p string) bool { return p == "/healthz" },
	})
	r := gin.New()
	r.Use(mw)
	r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("skip path: want 200, got %d", rr.Code)
	}
}

func TestAcceptGatewayJWT_MissingToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mw := serviceauth.AcceptGatewayJWT(serviceauth.AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-ads",
		AllowedPurposes:  []string{"ads-access"},
		PublicKeys:       staticKeys{},
	})
	r := gin.New()
	r.Use(mw)
	r.GET("/api/agent-delegations/anything", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/agent-delegations/anything", nil)
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: want 401, got %d", rr.Code)
	}
}

func TestAcceptGatewayJWT_ValidToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid := "test-key"
	now := time.Now()
	claims := pkgdelegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   "42",
			Audience:  jwt.ClaimStrings{"tokamak-ads"},
			ExpiresAt: jwt.NewNumericDate(now.Add(60 * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
		TokamakPrincipalType:           pkgdelegation.PrincipalUser,
		TokamakPrincipalEmail:          "test@corp.test",
		TokamakPrincipalOrganizationID: 7,
		TokamakDelegationPurpose:       "ads-access",
		TokamakDelegationPermissions:   []string{"ads.dispatch.create"},
		TokamakSnapshotVersion:         1,
		TokamakRequestID:               "req-1",
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}

	mw := serviceauth.AcceptGatewayJWT(serviceauth.AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-ads",
		AllowedPurposes:  []string{"ads-access"},
		PublicKeys:       staticKeys{k: map[string]ed25519.PublicKey{kid: pub}},
	})
	r := gin.New()
	r.Use(mw)
	var sawClaims bool
	r.GET("/api/agent-delegations/dispatch", func(c *gin.Context) {
		if _, ok := c.Get("delegation.claims"); ok {
			sawClaims = true
		}
		c.String(http.StatusOK, "ok")
	})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/agent-delegations/dispatch", nil)
	req.Header.Set("Authorization", "Bearer "+signed)
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("good token: want 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !sawClaims {
		t.Fatalf("expected handler to see delegation.claims")
	}
}

func TestAcceptGatewayJWT_AudienceMismatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	kid := "k"
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, pkgdelegation.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    pkgdelegation.Issuer,
			Subject:   "1",
			Audience:  jwt.ClaimStrings{"tokamak-core"}, // wrong audience
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Minute)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        "1",
		},
		TokamakPrincipalType:         pkgdelegation.PrincipalUser,
		TokamakDelegationPurpose:     "ads-access",
		TokamakDelegationPermissions: []string{"x"},
		TokamakRequestID:             "r",
	})
	tok.Header["kid"] = kid
	signed, _ := tok.SignedString(priv)

	mw := serviceauth.AcceptGatewayJWT(serviceauth.AcceptGatewayJWTConfig{
		AcceptedAudience: "tokamak-ads",
		AllowedPurposes:  []string{"ads-access"},
		PublicKeys:       staticKeys{k: map[string]ed25519.PublicKey{kid: pub}},
	})
	r := gin.New()
	r.Use(mw)
	r.GET("/x", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(signed))
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong audience: want 401, got %d", rr.Code)
	}
}

func TestRequireRevocationOrAllowPermissive_RealCheckerPassesThrough(t *testing.T) {
	type stub struct{ pkgdelegation.RevocationChecker }
	real := stub{}
	got, err := serviceauth.RequireRevocationOrAllowPermissive(real)
	if err != nil {
		t.Fatalf("real checker should pass through, got err: %v", err)
	}
	if got != real {
		t.Fatalf("real checker should be returned unchanged")
	}
}

func TestRequireRevocationOrAllowPermissive_FailClosedByDefault(t *testing.T) {
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "")
	_, err := serviceauth.RequireRevocationOrAllowPermissive(nil)
	if err == nil {
		t.Fatalf("expected error when no checker is configured and opt-in env unset")
	}
}

func TestRequireRevocationOrAllowPermissive_OptInAllowsPermissive(t *testing.T) {
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")
	got, err := serviceauth.RequireRevocationOrAllowPermissive(nil)
	if err != nil {
		t.Fatalf("opt-in must succeed, got %v", err)
	}
	if _, ok := got.(serviceauth.PermissiveRevocation); !ok {
		t.Fatalf("expected PermissiveRevocation, got %T", got)
	}
}
