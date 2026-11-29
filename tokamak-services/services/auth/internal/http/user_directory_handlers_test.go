package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestInternalUserPathSegmentsParsesBothPrefixes(t *testing.T) {
	for _, path := range []string{
		"/api/auth/internal/users/42/api-keys",
		"/auth/internal/users/42/api-keys",
	} {
		id, segments, ok := internalUserPathSegments(path)
		if !ok {
			t.Fatalf("%s: expected a match", path)
		}
		if id != 42 {
			t.Fatalf("%s: expected user 42, got %d", path, id)
		}
		if len(segments) != 1 || segments[0] != "api-keys" {
			t.Fatalf("%s: unexpected segments %v", path, segments)
		}
	}
}

func TestInternalUserPathSegmentsKeepsDeeperVerbs(t *testing.T) {
	// The revoke verb is two segments deep; the sibling parser in
	// user_admin_handlers.go fixes the count at two and would reject it.
	id, segments, ok := internalUserPathSegments("/api/auth/internal/users/7/sessions/revoke")
	if !ok || id != 7 {
		t.Fatalf("expected user 7, got id=%d ok=%v", id, ok)
	}
	if len(segments) != 2 || segments[0] != "sessions" || segments[1] != "revoke" {
		t.Fatalf("unexpected segments %v", segments)
	}
}

func TestInternalUserPathSegmentsRejectsNonsense(t *testing.T) {
	for _, path := range []string{
		"/api/auth/internal/users/",
		"/api/auth/internal/users/abc/api-keys",
		"/api/auth/internal/users/0/api-keys",
		"/api/auth/internal/users/-1/sessions",
		"/api/auth/internal/organizations/1/members",
		"/auth/api-keys",
	} {
		if _, _, ok := internalUserPathSegments(path); ok {
			t.Fatalf("%s: should not have matched", path)
		}
	}
}

// The directory dispatcher shares its prefix with two siblings. It must
// decline everything it does not own, or the suspend verbs and the system-key
// mint stop working.
func TestDirectoryDispatcherDeclinesItsSiblingsRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/auth/internal/users/1/activate"},
		{http.MethodPost, "/api/auth/internal/users/1/deactivate"},
		{http.MethodPost, "/api/auth/internal/users/1/system-key"},
		{http.MethodGet, "/api/auth/internal/users/disabled"},
		{http.MethodGet, "/api/auth/rbac/roles"},
		// Right shape, wrong verb: a GET on the revoke path is not a read.
		{http.MethodGet, "/api/auth/internal/users/1/sessions/revoke"},
		// Right verb, wrong shape.
		{http.MethodPost, "/api/auth/internal/users/1/api-keys"},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(tc.method, tc.path, nil)

		if handled := handleUserDirectoryRoutes(c, nil, nil); handled {
			t.Fatalf("%s %s was claimed by the directory dispatcher", tc.method, tc.path)
		}
	}
}

// Every route it does own must demand a service token before it touches the
// store — the whole surface reads other people's accounts.
func TestDirectoryRoutesRefuseAnUnauthenticatedCaller(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/auth/internal/users/1/api-keys"},
		{http.MethodGet, "/api/auth/internal/users/1/sessions"},
		{http.MethodGet, "/api/auth/internal/users/1/organizations"},
		{http.MethodPost, "/api/auth/internal/users/1/sessions/revoke"},
		{http.MethodGet, "/api/auth/internal/users/directory"},
		{http.MethodGet, "/api/auth/internal/users/service-principal-names"},
		{http.MethodGet, "/auth/internal/users/service-principal-names"},
	} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(tc.method, tc.path, nil)

		handled := handleUserDirectoryRoutes(c, nil, nil)
		if !handled {
			t.Fatalf("%s %s should be claimed by the directory dispatcher", tc.method, tc.path)
		}
		// nil service-token service answers 503; what matters is that it
		// never fell through to the store with no credential checked.
		if rec.Code == http.StatusOK {
			t.Fatalf("%s %s answered 200 without a service token", tc.method, tc.path)
		}
	}
}

func TestParseLimitClampsAndFallsBack(t *testing.T) {
	cases := []struct {
		raw      string
		fallback int
		max      int
		want     int
	}{
		{"", 50, 200, 50},
		{"nonsense", 50, 200, 50},
		{"0", 50, 200, 50},
		{"-5", 50, 200, 50},
		{"10", 50, 200, 10},
		{"9999", 50, 200, 200},
		{" 25 ", 50, 200, 25},
	}
	for _, tc := range cases {
		if got := parseLimit(tc.raw, tc.fallback, tc.max); got != tc.want {
			t.Fatalf("parseLimit(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestIsTruthyReadsTheUsualFlagSpellings(t *testing.T) {
	for _, yes := range []string{"1", "true", "TRUE", "Yes", "on"} {
		if !isTruthy(yes) {
			t.Fatalf("%q should read as true", yes)
		}
	}
	for _, no := range []string{"", "0", "false", "no", "off"} {
		if isTruthy(no) {
			t.Fatalf("%q should read as false", no)
		}
	}
}
