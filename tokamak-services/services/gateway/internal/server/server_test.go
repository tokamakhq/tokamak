package server

import (
	"net/http"
	"testing"
)

func TestIsPublicCorePath_Swagger(t *testing.T) {
	for _, p := range []string{"/swagger", "/swagger/index.html", "/api/swagger", "/api/swagger/v1"} {
		if !isPublicCorePath(http.MethodGet, p) {
			t.Fatalf("%s must be public", p)
		}
	}
}

// The PKCE token proxy is reached by a browser that is mid-login and holds no
// credential yet, so it must clear the gateway's credential gate on POST — and
// only on POST. If this regresses, the login flow 401s before Core is reached.
func TestIsPublicCorePath_OIDCTokenProxy(t *testing.T) {
	if !isPublicCorePath(http.MethodPost, "/v1/auth/oidc/token") {
		t.Error("POST /v1/auth/oidc/token must be public")
	}
	if isPublicCorePath(http.MethodGet, "/v1/auth/oidc/token") {
		t.Error("GET /v1/auth/oidc/token must NOT be public — the entry is POST-only")
	}
}

func TestIsPublicCorePath_AuthRequiredByDefault(t *testing.T) {
	for _, p := range []string{"/v1/chat/completions", "/v1/models", "/v1/admin/users"} {
		if isPublicCorePath(http.MethodGet, p) {
			t.Fatalf("%s must NOT be public", p)
		}
	}
}

func TestHasCallerCredential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bearer   string
		apiKey   string
		expected bool
	}{
		{"no headers", "", "", false},
		{"bearer only", "Bearer abc", "", true},
		{"api key only", "", "sk_live_x", true},
		{"both", "Bearer abc", "sk_live_x", true},
		{"whitespace only", "   ", "   ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/x", nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", tc.bearer)
			}
			if tc.apiKey != "" {
				req.Header.Set("X-API-Key", tc.apiKey)
			}
			got := hasCallerCredential(req)
			if got != tc.expected {
				t.Fatalf("hasCallerCredential = %v want %v", got, tc.expected)
			}
		})
	}
}
