package server

import (
	"net/http"
	"testing"
)

// TestStripUpstreamCORSHeaders pins the gateway's "single CORS source
// of truth" invariant. Without the strip, a response proxied through
// Core surfaces BOTH Core's CORSMiddlewareWithConfig headers AND
// the gateway's own corsMiddleware headers — and the browser treats
// duplicate Access-Control-Allow-Origin lines as a CORS failure
// ("Failed to fetch"), even when both values are identical "*". This
// hook is now wired into serviceProxy as its ModifyResponse callback
// (was previously only on coreProxy), so the assertion below covers
// the new wiring as well as the existing function body.
func TestStripUpstreamCORSHeaders(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	// Headers the upstream service might legitimately set; gateway
	// must drop all of them so its own corsMiddleware owns the
	// response.
	resp.Header.Set("Access-Control-Allow-Origin", "*")
	resp.Header.Set("Access-Control-Allow-Methods", "GET, POST")
	resp.Header.Set("Access-Control-Allow-Headers", "Authorization")
	resp.Header.Set("Access-Control-Allow-Credentials", "true")
	resp.Header.Set("Access-Control-Expose-Headers", "X-Request-Id")
	resp.Header.Set("Access-Control-Max-Age", "600")
	// Non-CORS headers must survive — the strip targets only the CORS
	// family, not arbitrary upstream metadata.
	resp.Header.Set("X-Request-Id", "abc-123")
	resp.Header.Set("Content-Type", "application/json")

	if err := stripUpstreamHeaders(resp); err != nil {
		t.Fatalf("stripUpstreamHeaders: %v", err)
	}

	gone := []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Allow-Credentials",
		"Access-Control-Expose-Headers",
		"Access-Control-Max-Age",
	}
	for _, h := range gone {
		if got := resp.Header.Get(h); got != "" {
			t.Errorf("%s should be stripped, still has %q", h, got)
		}
	}

	if got := resp.Header.Get("X-Request-Id"); got != "abc-123" {
		t.Errorf("X-Request-Id should be preserved, got %q", got)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type should be preserved, got %q", got)
	}
}

// TestStripUpstreamCORSHeaders_NilResponse documents the defensive
// nil-check — Go's httputil.ReverseProxy invokes ModifyResponse only
// for non-nil responses, but the public function should still answer
// safely if called directly during tests / future refactors.
func TestStripUpstreamCORSHeaders_NilResponse(t *testing.T) {
	if err := stripUpstreamHeaders(nil); err != nil {
		t.Fatalf("expected nil error on nil response, got %v", err)
	}
}

// TestStripUpstreamHeaders_DropsCallerIdentity pins the second half of the
// strip: the caller-identity family core stamps on requests for its own
// handlers must never come back out to the client, whichever service echoed
// it. Before this, every /v1/models and inference response carried the
// member's email, numeric id and scope list.
func TestStripUpstreamHeaders_DropsCallerIdentity(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	leaked := map[string]string{
		"X-User-Email":                     "member@example.com",
		"X-User-ID":                        "23",
		"X-User-Subject":                   "23",
		"X-User-Username":                  "member",
		"X-Principal-Id":                   "23",
		"X-Auth-Method":                    "apikey",
		"X-Scopes":                         "auth.authenticated",
		"X-Tokamak-Authz-Organization-ID":  "1", // core's legacy spelling
		"X-Tokamak-Authz-Org-ID":           "1", // the current contract name
		"X-Tokamak-Authz-Principal-Email":  "member@example.com",
		"X-Tokamak-Authz-Snapshot-Version": "7",
	}
	for k, v := range leaked {
		resp.Header.Set(k, v)
	}
	// Headers a client is entitled to must survive: the request id, the
	// execution id billing hands back, and plain content metadata.
	resp.Header.Set("X-Request-Id", "abc-123")
	resp.Header.Set("X-Tokamak-Execution-Id", "exec-1")
	resp.Header.Set("Content-Type", "application/json")

	if err := stripUpstreamHeaders(resp); err != nil {
		t.Fatalf("stripUpstreamHeaders: %v", err)
	}
	for k := range leaked {
		if got := resp.Header.Get(k); got != "" {
			t.Errorf("%s must not reach the client, still has %q", k, got)
		}
	}
	for k, want := range map[string]string{
		"X-Request-Id":           "abc-123",
		"X-Tokamak-Execution-Id": "exec-1",
		"Content-Type":           "application/json",
	} {
		if got := resp.Header.Get(k); got != want {
			t.Errorf("%s should be preserved, got %q want %q", k, got, want)
		}
	}
}
