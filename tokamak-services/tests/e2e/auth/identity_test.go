package auth_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
)

// TestIdentityHappyPath asserts the canonical /v1/me/identity surface
// returns the calling principal's identity. The gateway proxies to
// tokamak-auth which terminates the JWT/API-key.
func TestIdentityHappyPath(t *testing.T) {
	testclient.SkipIfNoAuth(t)
	resp, body := testclient.Get(t, "/v1/me/identity")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	doc := testclient.ParseJSON(t, body)
	if _, ok := doc["id"]; !ok {
		t.Fatalf("expected 'id' in identity response, got: %s", string(body))
	}
}

// TestLegacyAuthMeRedirects verifies /auth/me 308s to /v1/me/identity
// (URL pattern split). Clients pinned to the old path keep working.
func TestLegacyAuthMeRedirects(t *testing.T) {
	testclient.SkipIfNoAuth(t)
	// Disable redirects so we observe the 308 directly.
	client := *testclient.HTTPClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, _ := http.NewRequest(http.MethodGet, testclient.BaseURL+"/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+testclient.AccessToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPermanentRedirect && resp.StatusCode != http.StatusOK {
		// Some deploys may have already swapped to a 200 passthrough;
		// either is acceptable as long as auth still resolves.
		t.Fatalf("expected 308 (or 200), got %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusPermanentRedirect {
		loc := resp.Header.Get("Location")
		if !strings.Contains(loc, "/v1/me/identity") {
			t.Fatalf("expected Location to point at /v1/me/identity, got %q", loc)
		}
	}
}

// TestIdentityUnauthenticated asserts that a request without any
// credential is rejected before reaching auth.
func TestIdentityUnauthenticated(t *testing.T) {
	testclient.SkipIfNoAPI(t)
	resp, body := testclient.DoWithToken(t, http.MethodGet, "/v1/me/identity", nil, "-")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous /v1/me/identity want 401, got %d body=%s", resp.StatusCode, string(body))
	}
}
