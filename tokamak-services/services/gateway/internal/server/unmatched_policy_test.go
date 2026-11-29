package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func unmatchedCtx(t *testing.T, path string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	return c, w
}

// The historical behaviour: a path with no policy row is forwarded as
// authenticated-only. It is fail-OPEN, so it stays the default and the
// change is opt-in.
func TestUnmatchedPolicy_AuthenticatedModeForwards(t *testing.T) {
	p := &coreProxy{cfg: Config{PolicyUnmatched: unmatchedAuthenticated}.normalize()}
	c, w := unmatchedCtx(t, "/v1/definitely-not-in-the-table")
	if !p.enforceUnmatchedPolicy(c) {
		t.Fatal("authenticated mode must forward")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("nothing should have been written, got %d", w.Code)
	}
}

func TestUnmatchedPolicy_WarnModeForwards(t *testing.T) {
	p := &coreProxy{cfg: Config{PolicyUnmatched: unmatchedWarn}.normalize()}
	c, _ := unmatchedCtx(t, "/v1/definitely-not-in-the-table")
	if !p.enforceUnmatchedPolicy(c) {
		t.Fatal("warn mode measures the gap; it must not close it")
	}
}

func TestUnmatchedPolicy_DenyModeRefuses(t *testing.T) {
	p := &coreProxy{cfg: Config{PolicyUnmatched: unmatchedDeny}.normalize()}
	c, w := unmatchedCtx(t, "/v1/definitely-not-in-the-table")
	if p.enforceUnmatchedPolicy(c) {
		t.Fatal("deny mode must refuse an unpoliced path")
	}
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d want 404", w.Code)
	}
}

// A path that IS in the table must pass every mode, including deny.
func TestUnmatchedPolicy_KnownRoutesAlwaysPass(t *testing.T) {
	for _, mode := range []unmatchedMode{unmatchedAuthenticated, unmatchedWarn, unmatchedDeny} {
		p := &coreProxy{cfg: Config{PolicyUnmatched: mode}.normalize()}
		for _, path := range []string{"/v1/models", "/v1/chat/completions", "/v1/admin/rbac/roles", "/v1/version"} {
			c, _ := unmatchedCtx(t, path)
			if !p.enforceUnmatchedPolicy(c) {
				t.Fatalf("mode %q refused known route %s", mode, path)
			}
		}
	}
}

// The /api/core alias must resolve through the same normalisation the
// authorization path uses, or deny mode would refuse the whole alias.
func TestUnmatchedPolicy_ResolvesAPICoreAlias(t *testing.T) {
	p := &coreProxy{cfg: Config{PolicyUnmatched: unmatchedDeny}.normalize()}
	c, _ := unmatchedCtx(t, "/api/core/models")
	if !p.enforceUnmatchedPolicy(c) {
		t.Fatal("the /api/core alias must resolve to its /v1 policy")
	}
}
