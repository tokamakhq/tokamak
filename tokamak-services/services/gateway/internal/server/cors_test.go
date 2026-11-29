package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestCORSMiddleware_CredentialedOrigins pins the fix that lets the
// cookie-based auth calls (preview-login / refresh-token / logout, which use
// fetch `credentials: "include"`) work cross-origin: a wildcard "*" origin is
// rejected by browsers on credentialed requests, so for an allowed Origin the
// gateway must echo the Origin and set Access-Control-Allow-Credentials: true.
// Any other origin keeps the permissive non-credentialed wildcard.
func TestCORSMiddleware_CredentialedOrigins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	allowed := []string{"http://localhost:3001"}

	cases := []struct {
		name            string
		origin          string
		wantAllowOrigin string
		wantCredentials string // "" means header must be absent
	}{
		{"allowed origin reflected with credentials", "http://localhost:3001", "http://localhost:3001", "true"},
		{"unlisted origin falls back to wildcard, no credentials", "https://evil.example.com", "*", ""},
		{"no origin (server-to-server) keeps wildcard", "", "*", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(corsMiddleware(allowed))
			r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != tc.wantAllowOrigin {
				t.Errorf("Allow-Origin = %q, want %q", got, tc.wantAllowOrigin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != tc.wantCredentials {
				t.Errorf("Allow-Credentials = %q, want %q", got, tc.wantCredentials)
			}
		})
	}
}

// TestCORSMiddleware_PreflightShortCircuits ensures an OPTIONS preflight is
// answered 204 with the CORS headers present (so the browser proceeds to the
// real credentialed request).
func TestCORSMiddleware_PreflightShortCircuits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddleware([]string{"http://localhost:3001"}))

	req := httptest.NewRequest(http.MethodOptions, "/auth/preview-login", nil)
	req.Header.Set("Origin", "http://localhost:3001")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("preflight Allow-Credentials = %q, want true", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:3001" {
		t.Errorf("preflight Allow-Origin = %q, want echoed origin", got)
	}
}

func TestModelMetadataPreflightAllowsProviderData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddleware([]string{"http://localhost:33001"}))
	req := httptest.NewRequest(http.MethodOptions, "/v1/models", nil)
	req.Header.Set("Origin", "http://localhost:33001")
	req.Header.Set("Access-Control-Request-Headers", "authorization,x-provider-data")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "x-provider-data") {
		t.Fatal("model metadata header unavailable to browsers")
	}
}
