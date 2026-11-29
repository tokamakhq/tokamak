package routing

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestInProcessProxy_DispatchesUnmatchedRoutesToCore verifies the
// gateway engine's NoRoute fallback hands off to the core engine
// transparently — same response writer, same request, no extra copy.
//
// This is the runtime guarantee that lets cmd/server/main.go register
// gateway routes on one engine, core routes on another, and connect
// them without a TCP loopback today (and with one tomorrow when the
// binary splits — plan §11 reversibility).
func TestInProcessProxy_DispatchesUnmatchedRoutesToCore(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Core engine: a single /core/echo handler.
	core := gin.New()
	core.GET("/core/echo", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"echo": c.Query("msg")})
	})

	// Gateway engine: nothing mounted, dispatch fallback.
	gw := gin.New()
	gw.NoRoute(NewInProcessProxy(core).Handler())

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/core/echo?msg=hello", nil)
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got, want := rec.Body.String(), `{"echo":"hello"}`; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestInProcessProxy_DoesNotMaskGatewayRoutes verifies that a route
// served by the gateway engine itself does NOT fall through to core.
// Otherwise gateway-only paths (auth, identity, swagger) would be
// silently invisible.
func TestInProcessProxy_DoesNotMaskGatewayRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	core := gin.New()
	core.GET("/auth/me", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"who": "core-says-me"})
	})

	gw := gin.New()
	gw.GET("/auth/me", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"who": "gateway-says-me"})
	})
	gw.NoRoute(NewInProcessProxy(core).Handler())

	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/me", nil))

	if got := rec.Body.String(); got != `{"who":"gateway-says-me"}` {
		t.Errorf("body = %q, want gateway response", got)
	}
}
