// Package testclient is the shared HTTP harness for tokamak end-to-end
// suites. It centralizes:
//
//   - env-driven configuration (gateway URL, access token, direct service URLs)
//   - a shared *http.Client + base URL
//   - typed makeRequest helpers (with auto Authorization header)
//   - assertion / parsing helpers
//   - cleanup tracking (LIFO delete-on-finish)
//
// Each suite calls Setup() in its TestMain. After that, the package-level
// state (BaseURL, GatewayURL, AccessToken, HTTPClient) is read-only.
package testclient

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Package-level state populated by Setup().
var (
	BaseURL     string       // primary entry point (defaults to gateway)
	GatewayURL  string       // explicit gateway URL when distinct from BaseURL
	AuthURL     string       // optional direct Auth URL
	AccessToken string       // shared bearer (JWT or API key)
	TestRunID   string       // unique prefix for resources created during the run
	HTTPClient  *http.Client // shared client with 30s timeout
)

var (
	cleanupMu      sync.Mutex
	cleanupEntries []cleanupEntry
)

type cleanupEntry struct {
	method string
	url    string // absolute URL, since some cleanups hit direct service URLs
}

// Setup initializes the package-level state. Call once from TestMain.
// If authentication fails it prints a warning but does not exit — tests
// that depend on auth should call SkipIfNoAuth.
func Setup() {
	BaseURL = envOr("TEST_LLM_API_URL", "http://localhost:8080")
	GatewayURL = envOr("TEST_GATEWAY_URL", BaseURL)
	AuthURL = os.Getenv("TEST_AUTH_DIRECT_URL")

	HTTPClient = &http.Client{Timeout: 30 * time.Second}
	TestRunID = generateRunID()

	if err := authenticate(); err != nil {
		fmt.Fprintf(os.Stderr, "testclient: authentication warning: %v\n", err)
	}
}

// RunSuite is the canonical TestMain body for boundary suites:
//
//	func TestMain(m *testing.M) { os.Exit(testclient.RunSuite(m)) }
//
// It performs Setup() before the suite, then Teardown() after, and
// returns the exit code so callers stay one-liners. Suites that need
// custom setup can still call Setup/Teardown directly.
func RunSuite(m *testing.M) int {
	Setup()
	code := m.Run()
	Teardown()
	return code
}

// Teardown runs registered cleanups in LIFO order. Call from TestMain
// after m.Run(). Errors are logged to stderr but never fail the suite.
func Teardown() {
	cleanupMu.Lock()
	entries := make([]cleanupEntry, len(cleanupEntries))
	copy(entries, cleanupEntries)
	cleanupEntries = nil
	cleanupMu.Unlock()

	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		req, err := http.NewRequest(entry.method, entry.url, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "testclient: cleanup build %s %s: %v\n", entry.method, entry.url, err)
			continue
		}
		if AccessToken != "" {
			req.Header.Set("Authorization", "Bearer "+AccessToken)
		}
		resp, err := HTTPClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "testclient: cleanup do %s %s: %v\n", entry.method, entry.url, err)
			continue
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
			// expected
		default:
			fmt.Fprintf(os.Stderr, "testclient: cleanup unexpected status %d for %s %s\n",
				resp.StatusCode, entry.method, entry.url)
		}
	}
}

// TrackForCleanup registers a path (relative to BaseURL) to be deleted
// when the suite finishes.
func TrackForCleanup(method, path string) {
	TrackURL(method, BaseURL+path)
}

// TrackURL is like TrackForCleanup but takes an absolute URL — useful
// for cleaning up resources created against a direct service URL.
func TrackURL(method, url string) {
	cleanupMu.Lock()
	defer cleanupMu.Unlock()
	cleanupEntries = append(cleanupEntries, cleanupEntry{method: method, url: url})
}

// SkipIfNoAPI skips the test when the gateway healthz is unreachable.
func SkipIfNoAPI(t *testing.T) {
	t.Helper()
	resp, err := HTTPClient.Get(BaseURL + "/healthz")
	if err != nil {
		t.Skipf("API not reachable at %s: %v", BaseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Skipf("API health check failed with status %d", resp.StatusCode)
	}
}

// SkipIfNoAuth skips when no access token is set.
func SkipIfNoAuth(t *testing.T) {
	t.Helper()
	SkipIfNoAPI(t)
	if AccessToken == "" {
		t.Skip("no access token available")
	}
}

// SkipIfNoDirect skips when the given direct URL env var is empty —
// used by tests that need to talk straight to a downstream (e.g. to
// verify the gateway-minted JWT is what makes the request authorized).
func SkipIfNoDirect(t *testing.T, url, envName string) {
	t.Helper()
	if url == "" {
		t.Skipf("%s not set; skipping direct-service test", envName)
	}
}

// Get / Post / Put / Delete / Patch perform an HTTP request against
// BaseURL+path with the shared access token. Returns the response and
// body bytes; the body is fully read and closed.
func Get(t *testing.T, path string) (*http.Response, []byte) {
	return Do(t, http.MethodGet, BaseURL+path, nil, "")
}
func Post(t *testing.T, path string, body interface{}) (*http.Response, []byte) {
	return Do(t, http.MethodPost, BaseURL+path, body, "")
}
func Put(t *testing.T, path string, body interface{}) (*http.Response, []byte) {
	return Do(t, http.MethodPut, BaseURL+path, body, "")
}
func Patch(t *testing.T, path string, body interface{}) (*http.Response, []byte) {
	return Do(t, http.MethodPatch, BaseURL+path, body, "")
}
func Delete(t *testing.T, path string) (*http.Response, []byte) {
	return Do(t, http.MethodDelete, BaseURL+path, nil, "")
}

// DoURL hits an absolute URL (gateway or direct service) without
// prepending BaseURL. Useful for boundary tests that talk to a service
// directly to verify their middleware.
func DoURL(t *testing.T, method, url string, body interface{}) (*http.Response, []byte) {
	return Do(t, method, url, body, "")
}

// DoWithToken overrides the bearer token for this single call. Empty
// `token` means the call goes out unauthenticated.
func DoWithToken(t *testing.T, method, path string, body interface{}, token string) (*http.Response, []byte) {
	return Do(t, method, BaseURL+path, body, token)
}

// Do is the lowest-level helper. method/url/body are required; token
// overrides AccessToken when non-empty, or sets no token when "-" is
// passed (anonymous request).
func Do(t *testing.T, method, url string, body interface{}, token string) (*http.Response, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		j, err := json.Marshal(body)
		require.NoError(t, err, "marshal body")
		r = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, url, r)
	require.NoError(t, err, "build request")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case token == "-":
		// anonymous — leave Authorization blank
	case token != "":
		req.Header.Set("Authorization", "Bearer "+token)
	case AccessToken != "":
		req.Header.Set("Authorization", "Bearer "+AccessToken)
	}
	resp, err := HTTPClient.Do(req)
	require.NoError(t, err, "do request")
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "read body")
	return resp, out
}

// AssertStatus checks the response code; on mismatch it prints the body
// for debugging.
func AssertStatus(t *testing.T, resp *http.Response, expected int, body []byte) {
	t.Helper()
	if resp.StatusCode != expected {
		t.Errorf("expected status %d, got %d. Body: %s", expected, resp.StatusCode, string(body))
	}
}

// RequireStatus is like AssertStatus but fails the test immediately.
func RequireStatus(t *testing.T, resp *http.Response, expected int, body []byte) {
	t.Helper()
	require.Equalf(t, expected, resp.StatusCode, "unexpected status. Body: %s", string(body))
}

// ParseJSON unmarshals into a map.
func ParseJSON(t *testing.T, body []byte) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &m), "parse JSON: %s", string(body))
	return m
}

// ParseJSONInto unmarshals into a typed destination.
func ParseJSONInto(t *testing.T, body []byte, dest interface{}) {
	t.Helper()
	require.NoError(t, json.Unmarshal(body, dest), "parse JSON: %s", string(body))
}

func authenticate() error {
	token := os.Getenv("TEST_ACCESS_TOKEN")
	if token == "" {
		token = os.Getenv("TEST_API_KEY")
	}
	if token == "" {
		// Preview auth (PREVIEW_AUTH_MODE=local) mints a session without an
		// IdP; it is how the boundary CI job and the local stack get a
		// credential. Tried only when nothing explicit was given, and only
		// when the caller opted in, so a suite pointed at a real deployment
		// never quietly authenticates as somebody.
		if os.Getenv("TEST_PREVIEW_LOGIN") == "" {
			return fmt.Errorf("no TEST_ACCESS_TOKEN or TEST_API_KEY set (set TEST_PREVIEW_LOGIN=1 to use /auth/preview-login)")
		}
		t, err := previewLogin()
		if err != nil {
			return err
		}
		token = t
	}
	req, err := http.NewRequest(http.MethodGet, GatewayURL+"/v1/me/identity", nil)
	if err != nil {
		return fmt.Errorf("build identity request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("identity request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token validation failed: %d %s", resp.StatusCode, string(body))
	}
	AccessToken = token
	return nil
}

// previewLogin obtains a session token from the stack's preview-auth endpoint.
// Only reachable when auth runs with PREVIEW_AUTH_MODE=local; anything else
// answers 404 and this returns an error rather than a token.
func previewLogin() (string, error) {
	req, err := http.NewRequest(http.MethodPost, GatewayURL+"/auth/preview-login", bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", fmt.Errorf("build preview-login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("preview-login: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("preview-login failed: %d %s", resp.StatusCode, string(body))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("preview-login: no access_token in response")
	}
	return out.AccessToken, nil
}

func generateRunID() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return "e2e_" + hex.EncodeToString(buf) + "_"
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
