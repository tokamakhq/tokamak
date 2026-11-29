package v1

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/config"
)

// newOIDCTestRoute wires a V1Route whose Keycloak points at a stub upstream.
// It returns the route plus a pointer to the form values the stub last saw,
// so tests can assert what Core actually sent on the wire.
func newOIDCTestRoute(t *testing.T, status int, body string) (*V1Route, *url.Values, *http.Header) {
	t.Helper()
	seen := &url.Values{}
	seenHeader := &http.Header{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("upstream could not parse form: %v", err)
		}
		*seen = r.PostForm
		*seenHeader = r.Header.Clone()
		if got := r.URL.Path; got != "/realms/tokamak/protocol/openid-connect/token" {
			t.Errorf("upstream path = %q, want the realm token endpoint", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(upstream.Close)

	return &V1Route{cfg: &config.Config{
		KeycloakBaseURL:  upstream.URL,
		KeycloakRealm:    "tokamak",
		KeycloakClientID: "tokamak-client",
		OAuthRedirectURI: "https://dev.example.com/auth/callback",
	}}, seen, seenHeader
}

func postOIDC(t *testing.T, route *V1Route, payload string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/auth/oidc/token", strings.NewReader(payload))
	c.Request.Header.Set("Content-Type", "application/json")
	route.PostOIDCToken(c)
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("OIDC credential cache headers missing for status %d", rec.Code)
	}
	return rec
}

// The happy path is the whole point of the endpoint: the browser sends only
// code + verifier, and Core supplies the client and redirect from config.
func TestPostOIDCTokenAuthorizationCodeInjectsServerSideClient(t *testing.T) {
	route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at","refresh_token":"rt"}`)

	rec := postOIDC(t, route, `{"grant_type":"authorization_code","code":"the-code","code_verifier":"the-verifier"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	want := map[string]string{
		"grant_type":    "authorization_code",
		"code":          "the-code",
		"code_verifier": "the-verifier",
		"client_id":     "tokamak-client",
		"redirect_uri":  "https://dev.example.com/auth/callback",
	}
	for k, v := range want {
		if got := seen.Get(k); got != v {
			t.Errorf("upstream %s = %q, want %q", k, got, v)
		}
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v", err)
	}
	if out["access_token"] != "at" {
		t.Errorf("access_token = %v, want the upstream token passed through", out["access_token"])
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store — tokens must not be cached", got)
	}
}

// A caller must not be able to steer the exchange at another client, and a
// redirect target outside the allowlist must be refused outright rather than
// quietly replaced — a silent substitution would mask a misconfigured frontend
// as a confusing upstream error.
func TestPostOIDCTokenRejectsUnknownRedirectAndPinsClient(t *testing.T) {
	route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at"}`)

	rec := postOIDC(t, route, `{"grant_type":"authorization_code","code":"c","code_verifier":"v",`+
		`"client_id":"attacker-client","redirect_uri":"https://evil.example/steal"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a non-allowlisted redirect_uri", rec.Code)
	}
	if len(*seen) != 0 {
		t.Errorf("upstream was called with %v, want no upstream call at all", *seen)
	}
	if body := rec.Body.String(); strings.Contains(body, "evil.example") {
		t.Errorf("error body %s echoes the rejected redirect back to the caller", body)
	}
}

func TestPostOIDCTokenPinsClientIDRegardlessOfCallerInput(t *testing.T) {
	route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at"}`)

	rec := postOIDC(t, route, `{"grant_type":"authorization_code","code":"c","code_verifier":"v",`+
		`"client_id":"attacker-client"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := seen.Get("client_id"); got != "tokamak-client" {
		t.Errorf("client_id = %q, want the configured client — caller input must be ignored", got)
	}
}

// The admin console lives on its own origin with its own callback, so a
// second, allowlisted redirect_uri has to be redeemable.
func TestPostOIDCTokenHonoursAllowlistedRedirectURI(t *testing.T) {
	const adminCallback = "https://admin-dev.example.com/auth/callback"
	route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at"}`)
	// Whitespace around configured entries must not defeat the match — env
	// lists are hand-edited.
	route.cfg.OAuthRedirectURIsExtra = []string{"  " + adminCallback + " "}

	rec := postOIDC(t, route, `{"grant_type":"authorization_code","code":"c","code_verifier":"v",`+
		`"redirect_uri":"`+adminCallback+`"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	if got := seen.Get("redirect_uri"); got != adminCallback {
		t.Errorf("redirect_uri = %q, want the admin callback passed through", got)
	}
}

// resolveOIDCRedirectURI is the security-critical comparison, so pin it
// directly — especially the near-miss shapes a prefix or suffix match would
// wrongly admit, each of which would hand a victim's code to another host.
func TestResolveOIDCRedirectURIMatchesExactlyOnly(t *testing.T) {
	const deflt = "https://dev.example.com/auth/callback"
	extra := []string{"https://admin-dev.example.com/auth/callback"}

	t.Run("absent falls back to the default", func(t *testing.T) {
		got, ok := resolveOIDCRedirectURI("", deflt, extra)
		if !ok || got != deflt {
			t.Fatalf("got (%q, %v), want (%q, true)", got, ok, deflt)
		}
		if got, ok := resolveOIDCRedirectURI("   ", deflt, extra); !ok || got != deflt {
			t.Fatalf("blank: got (%q, %v), want (%q, true)", got, ok, deflt)
		}
	})

	for _, allowed := range []string{deflt, extra[0]} {
		if got, ok := resolveOIDCRedirectURI(allowed, deflt, extra); !ok || got != allowed {
			t.Errorf("allowed %q: got (%q, %v), want it honoured", allowed, got, ok)
		}
	}

	for _, bad := range []string{
		"https://evil.example/steal",
		// Suffix games.
		"https://dev.example.com.evil.example/auth/callback",
		"https://admin-dev.example.com.evil.example/auth/callback",
		// Prefix games.
		"https://dev.example.com/auth/callback.evil",
		"https://dev.example.com/auth/callback/../../evil",
		// Query/fragment appended to an otherwise-allowed value.
		"https://dev.example.com/auth/callback?next=https://evil.example",
		"https://dev.example.com/auth/callback#@evil.example",
		// Scheme downgrade and userinfo.
		"http://dev.example.com/auth/callback",
		"https://dev.example.com@evil.example/auth/callback",
		// Case variation on the host is still not a byte match, and Keycloak
		// compares bytes too.
		"https://DEV.example.com/auth/callback",
	} {
		if got, ok := resolveOIDCRedirectURI(bad, deflt, extra); ok {
			t.Errorf("redirect_uri %q was admitted as %q, want rejected", bad, got)
		}
	}
}

func TestPostOIDCTokenRefreshGrantSendsNoRedirectURI(t *testing.T) {
	route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at2"}`)

	rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"rt"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := seen.Get("grant_type"); got != "refresh_token" {
		t.Errorf("grant_type = %q", got)
	}
	if got := seen.Get("refresh_token"); got != "rt" {
		t.Errorf("refresh_token = %q", got)
	}
	if got := seen.Get("redirect_uri"); got != "" {
		t.Errorf("redirect_uri = %q, want unset for the refresh grant", got)
	}
}

// Keycloak's own error must survive untouched, so the SPA keeps seeing real
// OAuth error codes instead of a Core-invented one.
func TestPostOIDCTokenPassesUpstreamErrorThrough(t *testing.T) {
	route, _, _ := newOIDCTestRoute(t, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Code not valid"}`)

	rec := postOIDC(t, route, `{"grant_type":"authorization_code","code":"stale","code_verifier":"v"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want the upstream 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("body = %s, want the upstream OAuth error preserved", rec.Body.String())
	}
}

// An oversized upstream body must fail loudly. Forwarding it truncated under a
// 200 would hand the browser invalid JSON and surface as an inscrutable
// client-side parse error instead of a diagnosable server one.
func TestPostOIDCTokenRejectsOversizedUpstreamResponse(t *testing.T) {
	huge := `{"access_token":"` + strings.Repeat("x", oidcTokenMaxResponseBytes+64) + `"}`
	route, _, _ := newOIDCTestRoute(t, http.StatusOK, huge)

	rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"rt"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for an oversized upstream response", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "xxxx") {
		t.Error("truncated upstream body was forwarded to the caller")
	}
}

// A response exactly at the cap is still valid and must pass through — the
// cap-detection read must not treat the boundary as an overflow.
func TestPostOIDCTokenAllowsResponseExactlyAtCap(t *testing.T) {
	const prefix = `{"access_token":"`
	const suffix = `"}`
	filler := strings.Repeat("x", oidcTokenMaxResponseBytes-len(prefix)-len(suffix))
	body := prefix + filler + suffix
	if len(body) != oidcTokenMaxResponseBytes {
		t.Fatalf("test fixture is %d bytes, want exactly %d", len(body), oidcTokenMaxResponseBytes)
	}
	route, _, _ := newOIDCTestRoute(t, http.StatusOK, body)

	rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"rt"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 at exactly the cap", rec.Code)
	}
	if rec.Body.Len() != oidcTokenMaxResponseBytes {
		t.Errorf("forwarded %d bytes, want the full %d", rec.Body.Len(), oidcTokenMaxResponseBytes)
	}
}

// The end user's IP is forwarded for attribution in Keycloak's event log. It is
// best-effort only (see the X-Forwarded-For note in oidc_token.go); this pins
// that the header is populated, not that it can be trusted.
func TestPostOIDCTokenForwardsClientIP(t *testing.T) {
	route, _, hdr := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at"}`)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/auth/oidc/token",
		strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-Forwarded-For", "203.0.113.9")
	route.PostOIDCToken(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := hdr.Get("X-Forwarded-For"); got != "203.0.113.9" {
		t.Errorf("upstream X-Forwarded-For = %q, want the caller IP", got)
	}
}

func TestPostOIDCTokenPreservesOpaqueUpstreamBodies(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		body := "opaque upstream body\nwith exact whitespace\n"
		route, _, _ := newOIDCTestRoute(t, status, body)
		rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"fixture"}`)
		if rec.Code != status || rec.Body.String() != body {
			t.Fatal("OIDC upstream wire body/status changed")
		}
	}
}

func TestPostOIDCTokenRejectsBadRequests(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{"unsupported grant", `{"grant_type":"password","username":"a","password":"b"}`},
		{"missing grant", `{"code":"c","code_verifier":"v"}`},
		{"code without verifier", `{"grant_type":"authorization_code","code":"c"}`},
		{"verifier without code", `{"grant_type":"authorization_code","code_verifier":"v"}`},
		{"blank refresh token", `{"grant_type":"refresh_token","refresh_token":"   "}`},
		{"not json", `not-json`},
		{"oversized request", strings.Repeat("x", oidcTokenMaxRequestBytes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			route, seen, _ := newOIDCTestRoute(t, http.StatusOK, `{"access_token":"at"}`)
			rec := postOIDC(t, route, tc.payload)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if len(*seen) != 0 {
				t.Errorf("upstream was called with %v, want no upstream call at all", *seen)
			}
		})
	}
}

type oidcFailingTransport struct{ err error }

func (f oidcFailingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(oidcFailingReader{})}, nil
}

type oidcFailingReader struct{}

func (oidcFailingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestPostOIDCTokenLocalFailureCacheHeaders(t *testing.T) {
	original := oidcTokenClient
	t.Cleanup(func() { oidcTokenClient = original })
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"transport", errors.New("transport failed"), http.StatusBadGateway},
		{"timeout", context.DeadlineExceeded, http.StatusGatewayTimeout},
		{"read", nil, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oidcTokenClient = &http.Client{Transport: oidcFailingTransport{err: tc.err}}
			route := &V1Route{cfg: &config.Config{KeycloakBaseURL: "https://idp.example.invalid", KeycloakRealm: "test", KeycloakClientID: "test"}}
			rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"test-refresh"}`)
			if rec.Code != tc.status || strings.Contains(rec.Body.String(), "test-refresh") {
				t.Fatal("failure status or credential echo changed")
			}
		})
	}
	route := &V1Route{cfg: &config.Config{KeycloakBaseURL: ":invalid", KeycloakRealm: "test", KeycloakClientID: "test"}}
	if rec := postOIDC(t, route, `{"grant_type":"refresh_token","refresh_token":"test-refresh"}`); rec.Code != http.StatusBadGateway {
		t.Fatal("request construction failure status changed")
	}
}

// An unconfigured deployment must say so rather than dial an empty URL.
func TestPostOIDCTokenRequiresOAuthConfig(t *testing.T) {
	cases := map[string]*config.Config{
		"nil config":   nil,
		"no base url":  {KeycloakRealm: "tokamak", KeycloakClientID: "tokamak-client"},
		"no realm":     {KeycloakBaseURL: "https://kc.example", KeycloakClientID: "tokamak-client"},
		"no client id": {KeycloakBaseURL: "https://kc.example", KeycloakRealm: "tokamak"},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			rec := postOIDC(t, &V1Route{cfg: cfg}, `{"grant_type":"refresh_token","refresh_token":"rt"}`)
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rec.Code)
			}
		})
	}
}
