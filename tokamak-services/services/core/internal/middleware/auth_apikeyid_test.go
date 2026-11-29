package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain"
)

// TestDelegatedPrincipalCarriesAPIKeyID pins the A5 seam: the canonical key
// id from the delegation JWT's tokamak.principal.api_key_id claim must
// surface through APIKeyIDFromContext on the gateway-fronted path, where
// core never sees the raw key.
func TestDelegatedPrincipalCarriesAPIKeyID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	keyID := "a3f1c5d2-8b4e-4f6a-9c7d-1e2f3a4b5c6d"

	p := principalFromAuthorizedRequest(contract.AuthorizedRequest{
		Principal: contract.Principal{
			ID:       42,
			Type:     contract.PrincipalAPIKey,
			APIKeyID: keyID,
		},
		RequestID: "req-1",
	}, "issuer")
	if p.AuthMethod != domain.AuthMethodAPIKey {
		t.Fatalf("auth method = %s, want api key", p.AuthMethod)
	}
	if p.Credentials["api_key_id"] != keyID {
		t.Fatalf("api_key_id not bridged into credentials: %+v", p.Credentials)
	}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	setPrincipal(c, p)
	got := APIKeyIDFromContext(c)
	if got == nil || *got != keyID {
		t.Fatalf("APIKeyIDFromContext = %v, want %s", got, keyID)
	}

	// A session principal (no key claim) must resolve nil, not empty string.
	session := principalFromAuthorizedRequest(contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 42, Type: contract.PrincipalUser},
		RequestID: "req-2",
	}, "issuer")
	if _, ok := session.Credentials["api_key_id"]; ok {
		t.Fatalf("session principal must not carry an api_key_id credential: %+v", session.Credentials)
	}
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	setPrincipal(c2, session)
	if id := APIKeyIDFromContext(c2); id != nil {
		t.Fatalf("session principal must not resolve a key id, got %v", *id)
	}
}
