package middlewares

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain"
)

// TestSetPrincipal_IdentityStaysOnTheRequest pins the direction of the
// identity headers. The resolved principal is stamped onto the REQUEST so
// core's own handlers can read who is calling; it must never be stamped onto
// the RESPONSE, which is what the client receives. A version of this
// middleware mirrored every header onto c.Writer, so each /v1/models and
// inference call handed the caller back their own email, numeric id and scope
// list — and, through the gateway proxy, anyone holding that response.
func TestSetPrincipal_IdentityStaysOnTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/v1/models", nil)

	setPrincipal(c, domain.Principal{
		ID:         "23",
		AuthMethod: domain.AuthMethodAPIKey,
		Subject:    "8972beb8",
		Username:   "member@example.com",
		Email:      "member@example.com",
		Scopes:     []string{"auth.authenticated"},
	})

	// Handlers downstream still see the caller.
	for h, want := range map[string]string{
		"X-Principal-Id": "23",
		"X-Auth-Method":  "apikey",
		"X-User-ID":      "23",
		"X-User-Subject": "8972beb8",
		"X-User-Email":   "member@example.com",
		"X-Scopes":       "auth.authenticated",
	} {
		if got := c.Request.Header.Get(h); got != want {
			t.Errorf("request %s = %q, want %q", h, got, want)
		}
	}

	// The client sees none of it.
	if n := len(c.Writer.Header()); n != 0 {
		t.Fatalf("response carries %d identity header(s), want none: %v", n, c.Writer.Header())
	}
}
