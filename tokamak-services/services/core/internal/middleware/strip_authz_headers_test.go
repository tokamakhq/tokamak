package middlewares

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// TestStripAuthzHeaders_RemovesEveryListedHeader verifies the
// middleware strips every entry in the three lists owned by
// internal/contract: AllAuthzHeaders, ForwardedIdentityHeaders, and
// LegacyIdentityHeaders. The test enumerates each list explicitly.
//
// Application headers in the bare X-Tokamak-* namespace
// (Dispatch-Source, Event, TaskId) MUST NOT be stripped — they are
// part of the application contract.
//
// Plan §5.3 / §11 Phase 3 step 21.
func TestStripAuthzHeaders_RemovesEveryListedHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(StripAuthzHeaders())

	var seen map[string][]string
	r.GET("/probe", func(c *gin.Context) {
		seen = make(map[string][]string, len(c.Request.Header))
		for k, v := range c.Request.Header {
			seen[k] = v
		}
		c.Status(200)
	})

	req := httptest.NewRequest("GET", "/probe", nil)

	// Spoof every header from each of the three lists.
	for _, h := range contract.AllAuthzHeaders() {
		req.Header.Set(h, "spoofed-"+h)
	}
	for _, h := range contract.ForwardedIdentityHeaders() {
		req.Header.Set(h, "spoofed-"+h)
	}
	for _, h := range contract.LegacyIdentityHeaders() {
		req.Header.Set(h, "spoofed-"+h)
	}

	// Application headers (bare X-Tokamak-* namespace) MUST survive.
	const (
		dispatchSourceHdr = "X-Tokamak-Dispatch-Source"
		eventHdr          = "X-Tokamak-Event"
		taskIDHdr         = "X-Tokamak-TaskId"
	)
	req.Header.Set(dispatchSourceHdr, "slack")
	req.Header.Set(eventHdr, "task.completed")
	req.Header.Set(taskIDHdr, "task-123")

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// Every authz / forwarded / legacy header must be gone.
	mustBeGone := func(name string) {
		t.Helper()
		canonical := canonicalHeaderName(name)
		if _, ok := seen[canonical]; ok {
			t.Errorf("header %q must be stripped on ingress, but it survived", name)
		}
	}
	for _, h := range contract.AllAuthzHeaders() {
		mustBeGone(h)
	}
	for _, h := range contract.ForwardedIdentityHeaders() {
		mustBeGone(h)
	}
	for _, h := range contract.LegacyIdentityHeaders() {
		mustBeGone(h)
	}

	// Application headers must survive.
	mustSurvive := func(name, want string) {
		t.Helper()
		canonical := canonicalHeaderName(name)
		got, ok := seen[canonical]
		if !ok {
			t.Errorf("application header %q was stripped — must pass through", name)
			return
		}
		if len(got) == 0 || got[0] != want {
			t.Errorf("application header %q = %v, want %q", name, got, want)
		}
	}
	mustSurvive(dispatchSourceHdr, "slack")
	mustSurvive(eventHdr, "task.completed")
	mustSurvive(taskIDHdr, "task-123")
}

// TestStripAuthzHeaders_NoListedHeaderOverlapsAppNamespace guards
// against accidental drift: no header in any of the three deny-lists
// may be in the bare X-Tokamak-* application namespace
// (X-Tokamak-* but NOT X-Tokamak-Authz-*). If someone adds an entry
// like "X-Tokamak-Dispatch-Source" to LegacyIdentityHeaders by mistake,
// this catches it.
func TestStripAuthzHeaders_NoListedHeaderOverlapsAppNamespace(t *testing.T) {
	for _, h := range contract.LegacyIdentityHeaders() {
		if strings.HasPrefix(h, "X-Tokamak-") && !strings.HasPrefix(h, "X-Tokamak-Authz-") {
			t.Errorf("legacy-identity entry %q overlaps the bare X-Tokamak-* application namespace", h)
		}
	}
	for _, h := range contract.ForwardedIdentityHeaders() {
		if strings.HasPrefix(h, "X-Tokamak-") {
			t.Errorf("forwarded-identity entry %q overlaps the X-Tokamak-* namespace", h)
		}
	}
	for _, h := range contract.AllAuthzHeaders() {
		if !strings.HasPrefix(h, "X-Tokamak-Authz-") {
			t.Errorf("authz entry %q does not start with X-Tokamak-Authz-", h)
		}
	}
}

// canonicalHeaderName mirrors net/http/textproto's canonicalization:
// "X-Tokamak-Authz-Principal-Id" stays as-is; "X-USER-ID" becomes
// "X-User-Id". gin's c.Request.Header keys use canonical form.
func canonicalHeaderName(s string) string {
	// http.Header.Get/Set already canonicalize; for the map-iteration
	// path we go through textproto.MIMEHeader.Set semantics — which
	// gin uses internally — we capitalize the first letter of each
	// hyphen-separated segment.
	parts := strings.Split(strings.ToLower(s), "-")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, "-")
}
