package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestIsHealthProbe(t *testing.T) {
	for _, p := range []string{"/healthz", "/readyz", "/healthcheck", "/healthz/"} {
		if !isHealthProbe(http.MethodGet, p) {
			t.Fatalf("%s should be a health probe", p)
		}
	}
	for _, p := range []string{"/v1/models", "/v1/chat/completions", "/healthzz", "/v1/healthz"} {
		if isHealthProbe(http.MethodGet, p) {
			t.Fatalf("%s must not be treated as a health probe", p)
		}
	}
	// A write to a probe path is not a probe.
	if isHealthProbe(http.MethodPost, "/healthz") {
		t.Fatal("POST /healthz is not a health probe")
	}
}

func TestIsConcurrencyExempt(t *testing.T) {
	if !isConcurrencyExempt(http.MethodGet, pathJWKS) {
		t.Fatal("JWKS must not be shed: every other service verifies tokens through it")
	}
	if !isConcurrencyExempt(http.MethodGet, "/readyz") {
		t.Fatal("health probes must not be shed")
	}
	if isConcurrencyExempt(http.MethodGet, "/v1/models") {
		t.Fatal("ordinary traffic must remain subject to the ceiling")
	}
}

// The loop this closes: the ceiling answers 503 before the health handler
// runs, the container healthcheck fails, the orchestrator kills the pod, and
// its load moves to replicas that then saturate sooner.
func TestLimitConcurrency_HealthProbesBypassTheCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	limiter := newConcurrencyLimiter(Config{MaxInflight: 1})
	if _, ok := limiter.acquire(classControl); !ok {
		t.Fatal("setup: could not fill the pool")
	}

	r := gin.New()
	r.Use(limitConcurrency(limiter))
	r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.GET("/readyz", func(c *gin.Context) { c.String(http.StatusOK, "ready") })
	r.GET("/v1/models", func(c *gin.Context) { c.String(http.StatusOK, "models") })

	for _, probe := range []string{"/healthz", "/readyz"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, probe, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s got %d while saturated; a shed probe kills the pod", probe, w.Code)
		}
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("ordinary traffic got %d; the ceiling must still shed it", w.Code)
	}
}

func TestLimitConcurrency_CredentialRouteRefusalIsUncacheable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	limiter := newConcurrencyLimiter(Config{MaxInflight: 1})
	release, ok := limiter.acquire(classControl)
	if !ok {
		t.Fatal("setup: could not fill the pool")
	}
	defer release()

	r := gin.New()
	r.Use(credentialRouteCacheHeaders())
	r.Use(limitConcurrency(limiter))
	r.GET("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/auth/refresh-token", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("credential route got %d, want 503", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := w.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
}

func TestEdgeRateLimit_HealthProbesAreNotLimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 1}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.RemoteAddr = "10.0.0.1:1111"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("probe %d got %d; a rate-limited healthcheck kills the pod", i+1, w.Code)
		}
	}
}

// gin routes an unregistered method to NoRoute, so any valid HTTP token
// reaches the metrics middleware. Unbounded label children grow gateway
// memory without limit.
func TestNormalizeMethod_BoundsCardinality(t *testing.T) {
	for _, m := range []string{
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions,
		http.MethodConnect, http.MethodTrace,
	} {
		if got := normalizeMethod(m); got != m {
			t.Fatalf("known method %s collapsed to %q", m, got)
		}
	}
	for _, m := range []string{"PROPFIND", "MKCOL", "BREW", "", "get", "ATTACKER-CHOSEN"} {
		if got := normalizeMethod(m); got != "other" {
			t.Fatalf("unknown method %q must collapse to \"other\", got %q", m, got)
		}
	}
}
