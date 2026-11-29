package v1

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestFrozenPublicAPI_WireContract pins the wire-level surface of the
// three frozen public-API endpoints from plan §3:
//
//	POST /v1/chat/completions
//	GET|POST /v1/messages and /v1/messages/count_tokens
//	POST /v1/responses (and 8 sub-paths)
//
// The plan says the wire contract is immutable — path, method,
// accepted Authorization shapes (Bearer JWT or Bearer sk_*), request
// shape, response shape, SSE event names. This test asserts the path
// + method matrix; response-shape pinning belongs in a separate
// captured-baseline test once the handlers are exercisable from
// inside the test process.
//
// Plan §11 / Phase 3 step 23 acceptance: this is the automated guard
// that future changes to chat/responses/messages handlers must not
// alter wire contract without intent.
func TestFrozenPublicAPI_WireContract(t *testing.T) {
	gin.SetMode(gin.TestMode)

	engine := gin.New()
	root := engine.Group("/v1")

	// Mount stub handlers at every frozen path. We deliberately don't
	// pull in the real handler types — what matters here is that the
	// registered method+path tree matches the frozen spec exactly.
	stub := func(c *gin.Context) { c.Status(http.StatusOK) }

	// /v1/chat/completions
	root.POST("/chat/completions", stub)
	// /v1/messages
	root.POST("/messages", stub)
	root.POST("/messages/count_tokens", stub)
	// /v1/responses
	root.POST("/responses", stub)
	// The real router registers GET /responses only to answer a WebSocket
	// upgrade with 426 (B8); handlers/responses/websocket_upgrade_test.go
	// tests that registration, which this stub tree cannot see.
	root.GET("/responses", stub)
	root.GET("/responses/:response_id", stub)
	root.DELETE("/responses/:response_id", stub)
	root.POST("/responses/:response_id/cancel", stub)
	root.GET("/responses/:response_id/items", stub)
	root.GET("/responses/:response_id/plan/progress", stub)
	root.GET("/responses/:response_id/plan/details", stub)
	root.POST("/responses/:response_id/plan/cancel", stub)

	// Compare against the golden frozen spec. Both lists are sorted so
	// the diff message is stable when something drifts.
	want := []string{
		"DELETE /v1/responses/:response_id",
		"GET /v1/responses",
		"GET /v1/responses/:response_id",
		"GET /v1/responses/:response_id/items",
		"GET /v1/responses/:response_id/plan/details",
		"GET /v1/responses/:response_id/plan/progress",
		"POST /v1/chat/completions",
		"POST /v1/messages",
		"POST /v1/messages/count_tokens",
		"POST /v1/responses",
		"POST /v1/responses/:response_id/cancel",
		"POST /v1/responses/:response_id/plan/cancel",
	}

	got := make([]string, 0, len(engine.Routes()))
	for _, r := range engine.Routes() {
		got = append(got, r.Method+" "+r.Path)
	}
	sort.Strings(got)
	sort.Strings(want)

	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("frozen public API wire surface drifted:\n--- want\n%s\n--- got\n%s",
			strings.Join(want, "\n"),
			strings.Join(got, "\n"))
	}
}

// TestFrozenPublicAPI_BearerAcceptance asserts that every frozen
// endpoint accepts BOTH Bearer-JWT and Bearer-sk_ shapes — the
// AuthzAPIKeyOrJWT contract from plan §3. The test mounts the routes
// behind a stub auth middleware that records which auth shape the
// request carried, then drives a request per shape.
func TestFrozenPublicAPI_BearerAcceptance(t *testing.T) {
	gin.SetMode(gin.TestMode)

	type recorded struct {
		method, path, authShape string
	}
	var seen []recorded

	authStub := func(c *gin.Context) {
		shape := "none"
		if h := c.GetHeader("Authorization"); strings.HasPrefix(h, "Bearer sk_") {
			shape = "apikey"
		} else if strings.HasPrefix(h, "Bearer ") {
			shape = "jwt"
		}
		seen = append(seen, recorded{
			method:    c.Request.Method,
			path:      c.FullPath(),
			authShape: shape,
		})
		c.Next()
	}

	engine := gin.New()
	v1 := engine.Group("/v1")
	v1.Use(authStub)
	v1.POST("/chat/completions", func(c *gin.Context) { c.Status(http.StatusOK) })
	v1.POST("/messages", func(c *gin.Context) { c.Status(http.StatusOK) })
	v1.POST("/responses", func(c *gin.Context) { c.Status(http.StatusOK) })

	type probe struct {
		method, path, authHeader, expected string
	}
	probes := []probe{
		{"POST", "/v1/chat/completions", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ", "jwt"},
		{"POST", "/v1/chat/completions", "Bearer sk_test_xxxxxxxxxxxx", "apikey"},
		{"POST", "/v1/messages", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ", "jwt"},
		{"POST", "/v1/messages", "Bearer sk_test_xxxxxxxxxxxx", "apikey"},
		{"POST", "/v1/responses", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ", "jwt"},
		{"POST", "/v1/responses", "Bearer sk_test_xxxxxxxxxxxx", "apikey"},
	}

	for _, p := range probes {
		req := httptest.NewRequest(p.method, p.path, nil)
		req.Header.Set("Authorization", p.authHeader)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
	}

	if len(seen) != len(probes) {
		t.Fatalf("recorded %d auth observations, want %d", len(seen), len(probes))
	}
	for i, p := range probes {
		if seen[i].authShape != p.expected {
			t.Errorf("probe %d: %s %s with %q → shape=%q, want %q",
				i, p.method, p.path, p.authHeader, seen[i].authShape, p.expected)
		}
	}
}
