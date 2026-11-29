package middlewares

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/gateway/routing"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// TestRequireAuthorizedRequest_RejectsWhenMissing verifies the
// core engine's first defense — plan §4.6 / step 0.4 acceptance
// criterion 6: "synthetic request to core engine WITHOUT AuthorizedRequest
// set → 401".
func TestRequireAuthorizedRequest_RejectsWhenMissing(t *testing.T) {
	core := gin.New()
	core.Use(RequireAuthorizedRequest())
	core.GET("/v1/anything", func(c *gin.Context) {
		c.String(http.StatusOK, "should not reach here")
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/anything", nil)
	rec := httptest.NewRecorder()
	core.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when AuthorizedRequest missing, got %d (body=%q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "AuthorizedRequest") {
		t.Fatalf("expected error body to mention AuthorizedRequest, got %q", rec.Body.String())
	}
}

// TestRequireAuthorizedRequest_AllowsWhenPresent verifies a request
// with a populated AuthorizedRequest passes through.
func TestRequireAuthorizedRequest_AllowsWhenPresent(t *testing.T) {
	core := gin.New()
	// Inject a populated AuthorizedRequest before the require middleware
	// runs — simulates the gateway-side PopulateAuthorizedRequest.
	core.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: 42, Type: contract.PrincipalUser},
		})
		c.Next()
	})
	core.Use(RequireAuthorizedRequest())
	core.GET("/v1/anything", func(c *gin.Context) {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		c.JSON(http.StatusOK, gin.H{"principal_id": ar.Principal.ID})
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/anything", nil)
	rec := httptest.NewRecorder()
	core.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when AuthorizedRequest present, got %d (body=%q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"principal_id":42`) {
		t.Fatalf("handler did not see AuthorizedRequest, body=%q", rec.Body.String())
	}
}

// TestTwoEnginesAndInProcessDispatcher verifies the step-0.4 wiring
// end-to-end with a synthetic two-engine setup that mirrors what
// http_server.go does in production:
//
//  1. gateway engine receives the request,
//  2. gateway middleware populates AuthorizedRequest (stand-in for
//     the full auth chain),
//  3. gateway has no matching route, so gin.NoRoute fires,
//  4. InProcessProxy hands off to the core engine via HandleContext,
//  5. core's RequireAuthorizedRequest sees the populated AR,
//  6. the core-mounted handler responds.
//
// Plan §6.5: "The 'proxy' is a function call. Replacing it with HTTP
// is a cmd/-only change."
func TestTwoEnginesAndInProcessDispatcher(t *testing.T) {
	core := gin.New()
	core.Use(RequireAuthorizedRequest())
	core.GET("/v1/echo", func(c *gin.Context) {
		ar, _ := contract.AuthorizedRequestFromContext(c)
		c.JSON(http.StatusOK, gin.H{"saw_principal_id": ar.Principal.ID})
	})

	gw := gin.New()
	// Gateway populates AuthorizedRequest. In production this is the
	// AuthMiddleware → PopulateAuthorizedRequest chain on the
	// `protected` group; for the test we set it directly.
	gw.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: 7, Type: contract.PrincipalUser},
		})
		c.Next()
	})
	gw.NoRoute(routing.NewInProcessProxy(core).Handler())

	req := httptest.NewRequest(http.MethodGet, "/v1/echo", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected gateway→core dispatch to succeed, got %d (body=%q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"saw_principal_id":7`) {
		t.Fatalf("AuthorizedRequest did not survive in-process dispatch, body=%q", rec.Body.String())
	}
}

// TestTwoEngines_CoreRejectsWhenGatewaySkipsAuth verifies the safety
// net: even if a future operator misconfigures the gateway to skip
// AuthorizedRequest population, the core engine still 401s — there is
// no path to reach a core-mounted handler without an AuthorizedRequest.
// Sentinel-flag pattern rather than t.Fatal-inside-handler so the test
// machinery sees the response code rather than racing handler-side
// fatals against the response writer.
func TestTwoEngines_CoreRejectsWhenGatewaySkipsAuth(t *testing.T) {
	var handlerRan bool

	core := gin.New()
	core.Use(RequireAuthorizedRequest())
	core.GET("/v1/sensitive", func(c *gin.Context) {
		handlerRan = true
		c.String(http.StatusOK, "should-not-reach")
	})

	gw := gin.New()
	// Note: NO middleware sets AuthorizedRequest. Simulates a
	// misconfigured gateway.
	gw.NoRoute(routing.NewInProcessProxy(core).Handler())

	req := httptest.NewRequest(http.MethodGet, "/v1/sensitive", nil)
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if handlerRan {
		t.Fatal("handler ran despite missing AuthorizedRequest — core safety net failed")
	}
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 from core safety net, got %d (body=%q)", rec.Code, rec.Body.String())
	}
}
