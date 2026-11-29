package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func requestFrom(peer string, xff ...string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = peer
	for _, v := range xff {
		req.Header.Add("X-Forwarded-For", v)
	}
	return req
}

// With no trusted proxies configured the header is ignored entirely. An
// unconfigured deployment must under-trust, not over-trust.
func TestClientIPResolver_IgnoresForwardedWhenNoProxyTrusted(t *testing.T) {
	r := mustResolver(newClientIPResolver(nil, "test"))
	got := r.resolve(requestFrom("10.1.2.3:4444", "1.2.3.4"))
	if got != "10.1.2.3" {
		t.Fatalf("got %q, want the peer address", got)
	}
}

// The defect this closes: gin trusts every proxy by default, so a caller
// choosing a fresh X-Forwarded-For gets a fresh rate-limit bucket per
// request.
func TestClientIPResolver_SpoofedForwardedIsIgnoredFromUntrustedPeer(t *testing.T) {
	r := mustResolver(newClientIPResolver([]string{"10.0.0.0/8"}, "test"))
	got := r.resolve(requestFrom("203.0.113.9:5555", "1.2.3.4"))
	if got != "203.0.113.9" {
		t.Fatalf("got %q; an untrusted peer must not be able to assert its own address", got)
	}
}

func TestClientIPResolver_UsesForwardedFromTrustedProxy(t *testing.T) {
	r := mustResolver(newClientIPResolver([]string{"10.0.0.0/8"}, "test"))
	got := r.resolve(requestFrom("10.0.0.1:5555", "198.51.100.7"))
	if got != "198.51.100.7" {
		t.Fatalf("got %q want 198.51.100.7", got)
	}
}

// A caller can prepend anything it likes; the resolver must stop at the
// furthest hop the infrastructure actually vouches for.
func TestClientIPResolver_StopsAtFirstUntrustedHop(t *testing.T) {
	r := mustResolver(newClientIPResolver([]string{"10.0.0.0/8"}, "test"))
	got := r.resolve(requestFrom("10.0.0.1:5555", "1.1.1.1, 198.51.100.7, 10.0.0.5"))
	if got != "198.51.100.7" {
		t.Fatalf("got %q want 198.51.100.7 (the last untrusted hop)", got)
	}
}

func TestClientIPResolver_BareAddressIsAcceptedAsCIDR(t *testing.T) {
	r := mustResolver(newClientIPResolver([]string{"10.0.0.1"}, "test"))
	if got := r.resolve(requestFrom("10.0.0.1:5555", "198.51.100.7")); got != "198.51.100.7" {
		t.Fatalf("got %q", got)
	}
}

func TestIPAccessControl_DenyList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	gate, err := ipAccessControl(nil, []string{"203.0.113.0/24"})
	if err != nil {
		t.Fatalf("ipAccessControl: %v", err)
	}
	r.Use(gate)
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "203.0.113.5:1111"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("got %d want 403", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "198.51.100.5:1111"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d want 200", w.Code)
	}
}

// An allow-list is exclusive: naming what is permitted refuses everything
// else, which is the only reading that makes an allow-list useful.
func TestIPAccessControl_AllowListIsExclusive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	gate, err := ipAccessControl([]string{"198.51.100.0/24"}, nil)
	if err != nil {
		t.Fatalf("ipAccessControl: %v", err)
	}
	r.Use(gate)
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "203.0.113.5:1111"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unlisted source got %d want 403", w.Code)
	}
}

func TestSecurityHeaders_SetOnByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(securityHeaders(Config{}.normalize()))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	for _, h := range []string{"X-Content-Type-Options", "Referrer-Policy", "X-Frame-Options"} {
		if w.Header().Get(h) == "" {
			t.Fatalf("missing %s", h)
		}
	}
}

// HSTS on a plaintext hop is a promise the origin cannot keep.
func TestSecurityHeaders_HSTSOnlyOverTLS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := Config{HSTSMaxAge: 31536000}.normalize()
	r := gin.New()
	r.Use(securityHeaders(cfg))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS must not be announced over plaintext")
	}

	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	r.ServeHTTP(w, req)
	if w.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("unconfigured peer must not assert forwarded TLS")
	}
}

func TestSecurityHeaders_ForwardedSchemeTrust(t *testing.T) {
	for _, tc := range []struct {
		name, peer      string
		values          []string
		nativeTLS, want bool
	}{
		{"trusted", "10.0.0.1:443", []string{"https"}, false, true},
		{"untrusted", "203.0.113.1:443", []string{"https"}, false, false},
		{"bad peer", "not-an-ip", []string{"https"}, false, false},
		{"http", "10.0.0.1:443", []string{"http"}, false, false},
		{"missing", "10.0.0.1:443", nil, false, false},
		{"duplicate", "10.0.0.1:443", []string{"https", "https"}, false, false},
		{"list", "10.0.0.1:443", []string{"https,http"}, false, false},
		{"whitespace", "10.0.0.1:443", []string{" https "}, false, false},
		{"malformed", "10.0.0.1:443", []string{"https://example.com"}, false, false},
		{"native TLS", "203.0.113.1:443", []string{"http"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			r.Use(securityHeaders(Config{HSTSMaxAge: 31536000, TrustedProxies: []string{"10.0.0.0/8"}}))
			r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.RemoteAddr = tc.peer
			// A caller's forwarded client address is not the trusted immediate peer.
			req.Header.Set("X-Forwarded-For", "10.0.0.1")
			for _, v := range tc.values {
				req.Header.Add("X-Forwarded-Proto", v)
			}
			if tc.nativeTLS {
				req.TLS = &tls.ConnectionState{}
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if (w.Header().Get("Strict-Transport-Security") != "") != tc.want {
				t.Fatalf("unexpected HSTS: %v", w.Header())
			}
		})
	}
}

func TestCORSStrict_UnlistedOriginGetsNoGrant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddlewareWithMode([]string{"https://app.example.com"}, true))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	r.ServeHTTP(w, req)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("strict mode must grant nothing to an unlisted origin, got %q", got)
	}
}

func TestCORSStrict_ListedOriginStillWorks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddlewareWithMode([]string{"https://app.example.com"}, true))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "https://app.example.com")
	r.ServeHTTP(w, req)
	if w.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatal("listed origin must still be echoed")
	}
	if w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("credentialed grant missing")
	}
}

// The permissive default is preserved so enabling strict mode stays an
// explicit deployment decision.
func TestCORSDefault_KeepsWildcardFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(corsMiddleware([]string{"https://app.example.com"}))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Origin", "https://other.example")
	r.ServeHTTP(w, req)
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("default mode should keep the historical wildcard")
	}
}

func TestHashCredential_IsStableAndNotThePlaintext(t *testing.T) {
	a := hashCredential("sk-secret")
	if a == "" || a == "sk-secret" {
		t.Fatal("credential must be hashed, never used raw as a bucket key")
	}
	if a != hashCredential("sk-secret") {
		t.Fatal("hash must be stable")
	}
	if a == hashCredential("sk-other") {
		t.Fatal("distinct credentials must not collide")
	}
}

// ── readiness ────────────────────────────────────────────────────────────

// mustReadinessCheck builds the probe, failing the test on a config error.
func mustReadinessCheck(t *testing.T, cfg Config) func(context.Context) error {
	t.Helper()
	check, err := readinessCheck(cfg)
	if err != nil {
		t.Fatalf("readinessCheck: %v", err)
	}
	return check
}

func TestReadinessCheck_FailsWhenAuthIsDown(t *testing.T) {
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer core.Close()

	cfg := Config{CoreURL: core.URL, AuthURL: "http://127.0.0.1:1"}.normalize()
	err := mustReadinessCheck(t, cfg)(context.Background())
	if err == nil {
		t.Fatal("auth is on the critical path of every authenticated request; readiness must fail when it is down")
	}
}

func TestReadinessCheck_PassesWhenPeersAreUp(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	cfg := Config{CoreURL: up.URL, AuthURL: up.URL}.normalize()
	if err := mustReadinessCheck(t, cfg)(context.Background()); err != nil {
		t.Fatalf("expected ready, got %v", err)
	}
}

// Billing's absence must degrade one route family, never remove the whole
// public API from the load balancer.
func TestReadinessCheck_BillingOutageDoesNotAffectReadiness(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	cfg := Config{CoreURL: up.URL, AuthURL: up.URL, BillingURL: "http://127.0.0.1:1"}.normalize()
	if err := mustReadinessCheck(t, cfg)(context.Background()); err != nil {
		t.Fatalf("billing must not gate readiness, got %v", err)
	}
}

func TestReadinessCheck_FailsWhileDraining(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	cfg := Config{CoreURL: up.URL, AuthURL: up.URL}.normalize()
	check := mustReadinessCheck(t, cfg)
	if err := check(context.Background()); err != nil {
		t.Fatalf("precondition: %v", err)
	}

	draining.Store(true)
	t.Cleanup(func() { draining.Store(false) })

	err := check(context.Background())
	if err == nil {
		t.Fatal("a draining instance must report not-ready so the LB deregisters it")
	}
	if !errors.Is(err, errDraining) {
		t.Fatalf("expected errDraining, got %v", err)
	}
}

func TestReadinessCheck_RespectsPeerTimeout(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()

	cfg := Config{CoreURL: slow.URL, AuthURL: slow.URL, ReadyzPeerTimeout: 10 * time.Millisecond}.normalize()
	if err := mustReadinessCheck(t, cfg)(context.Background()); err == nil {
		t.Fatal("a peer slower than the probe timeout must fail readiness")
	}
}

// /healthz is unconditional — it answers 200 whenever the process is alive.
// Probing it would prove only reachability, leaving the gateway "ready"
// while auth cannot reach its database and every request 502s.
func TestReadinessCheck_ProbesReadyzNotHealthz(t *testing.T) {
	// Atomic because peers are probed concurrently: both core and auth point
	// at this one server, so its handler runs on two goroutines at once.
	var healthzHits, readyzHits atomic.Int64
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			healthzHits.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/readyz":
			readyzHits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer peer.Close()

	cfg := Config{CoreURL: peer.URL, AuthURL: peer.URL}.normalize()
	if err := mustReadinessCheck(t, cfg)(context.Background()); err == nil {
		t.Fatal("a peer whose /readyz fails must make the gateway unready")
	}
	if readyzHits.Load() == 0 {
		t.Fatal("readiness never probed /readyz")
	}
	if healthzHits.Load() != 0 {
		t.Fatal("readiness probed the unconditional /healthz")
	}
}

func TestReadinessCheck_ReadyzOKPasses(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer peer.Close()

	cfg := Config{CoreURL: peer.URL, AuthURL: peer.URL}.normalize()
	if err := mustReadinessCheck(t, cfg)(context.Background()); err != nil {
		t.Fatalf("expected ready, got %v", err)
	}
}

// A typo in the peer list silently disabled the whole check: the selection
// came out empty and /readyz answered 200 unconditionally forever.
func TestReadinessCheck_UnknownPeerFailsBoot(t *testing.T) {
	cfg := Config{CoreURL: "http://core", AuthURL: "http://auth", ReadyzPeers: []string{"authz"}}.normalize()
	_, err := readinessCheck(cfg)
	if err == nil {
		t.Fatal("an unrecognized peer name must fail boot, not silently disable readiness")
	}
	if !strings.Contains(err.Error(), "authz") {
		t.Fatalf("the error should name the offending value, got %v", err)
	}
}

// A known peer with no URL is a legitimate deployment shape (a chart that
// always lists billing and clears its URL per environment), so it warns and
// skips rather than failing boot.
func TestReadinessCheck_KnownPeerWithoutURLIsSkipped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	cfg := Config{CoreURL: up.URL, AuthURL: up.URL, ReadyzPeers: []string{"core", "auth", "billing"}}.normalize()
	check, err := readinessCheck(cfg)
	if err != nil {
		t.Fatalf("unset billing URL must not fail boot: %v", err)
	}
	if err := check(context.Background()); err != nil {
		t.Fatalf("expected ready, got %v", err)
	}
}

func TestNewRouter_RejectsUnknownReadinessPeer(t *testing.T) {
	_, err := NewRouter(Config{
		CoreURL:     "http://core:8090",
		AuthURL:     "http://auth:8092",
		ReadyzPeers: []string{"nope"},
	}, testMinter(t), testJWKS(t))
	if err == nil {
		t.Fatal("NewRouter must refuse a config whose readiness peers cannot be resolved")
	}
}

// A typo in the ONLY allow entry used to empty the parsed list, which
// ipAccessControl reads as "no restriction configured" — so the typo
// disabled the restriction, silently, in the direction that admits traffic.
func TestIPAccessControl_MalformedEntryFailsBoot(t *testing.T) {
	if _, err := ipAccessControl([]string{"10.0.0.0/8x"}, nil); err == nil {
		t.Fatal("a malformed allow entry must fail boot, not silently disable the allow-list")
	}
	if _, err := ipAccessControl(nil, []string{"not-an-ip"}); err == nil {
		t.Fatal("a malformed deny entry must fail boot")
	}
	if _, err := ipAccessControl([]string{"10.0.0.0/8"}, []string{"192.168.1.1"}); err != nil {
		t.Fatalf("valid entries must still parse: %v", err)
	}
}

func TestNewRouter_RejectsMalformedIPList(t *testing.T) {
	_, err := NewRouter(Config{
		CoreURL: "http://core:8090", AuthURL: "http://auth:8092",
		IPDeny: []string{"garbage"},
	}, testMinter(t), testJWKS(t))
	if err == nil {
		t.Fatal("NewRouter must refuse a malformed IP list rather than mount a no-op gate")
	}
}

func TestNewClientIPResolver_RejectsMalformedCIDR(t *testing.T) {
	if _, err := newClientIPResolver([]string{"10.0.0.0/99"}, "TEST"); err == nil {
		t.Fatal("expected an error for an impossible prefix length")
	}
	if _, err := newClientIPResolver([]string{"10.0.0.0/8", "", "  "}, "TEST"); err != nil {
		t.Fatalf("blank entries are ignorable, not errors: %v", err)
	}
}

func TestIPAccessControl_CredentialRouteRefusalIsUncacheable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gate, err := ipAccessControl([]string{"198.51.100.0/24"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(credentialRouteCacheHeaders())
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(gate)
	r.GET("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/refresh-token", nil)
	req.RemoteAddr = "203.0.113.94:4444"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("credential route got %d, want 403", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := w.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
}

// Auth and billing were on the generic transport: fixed 30s header timeout,
// no breaker, no typed errors. A dead upstream must now produce the same
// classified 503 the core proxy gives, not a flat 502.
func TestServiceProxy_DeadUpstreamIsClassified(t *testing.T) {
	gin.SetMode(gin.TestMode)
	proxy, err := serviceProxy(Config{}.normalize(), "http://127.0.0.1:1", "auth")
	if err != nil {
		t.Fatalf("serviceProxy: %v", err)
	}
	router := gin.New()
	router.Use(credentialRouteCacheHeaders())
	router.GET("/*path", proxy)
	front := httptest.NewServer(router)
	defer front.Close()

	resp, err := http.Get(front.URL + "/api/auth/refresh-token")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("got %d want 503 — a refused upstream is 'come back', not 'it answered wrongly'", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("a 503 from the service proxy must carry Retry-After")
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store on credential-route transport refusal", got)
	}
	if got := resp.Header.Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache on credential-route transport refusal", got)
	}
}

// An allow-list naming ingress CIDRs has no reason to mention loopback, and
// without an exemption the container's own `curl localhost/healthz` is
// refused 403 — so a healthy gateway reports unhealthy forever and gets
// restarted, because its prober is not a customer.
func TestIPAccessControl_HealthProbeSurvivesAnAllowList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gate, err := ipAccessControl([]string{"198.51.100.0/24"}, nil)
	if err != nil {
		t.Fatalf("ipAccessControl: %v", err)
	}
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(gate)
	r.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	r.GET("/v1/models", func(c *gin.Context) { c.String(http.StatusOK, "models") })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("loopback health probe got %d; the container's own probe must not be locked out", w.Code)
	}

	// Ordinary traffic from an unlisted source is still refused.
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unlisted source got %d; the allow-list must still bind", w.Code)
	}
}

// Core and billing fetch the delegation JWKS straight from this gateway —
// their Compose files and rendered manifests both default
// TOKAMAK_DELEGATION_JWKS_URL to it — from pod addresses no client allow-list
// names. A 403 there is not a degraded edge: it is every other service unable
// to VERIFY a gateway-minted token, so the whole API fails closed on the first
// cold start or key rotation after the allow-list is turned on.
func TestIPAccessControl_JWKSSurvivesAnAllowList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	gate, err := ipAccessControl([]string{"198.51.100.0/24"}, nil)
	if err != nil {
		t.Fatalf("ipAccessControl: %v", err)
	}
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(gate)
	r.GET(pathJWKS, func(c *gin.Context) { c.String(http.StatusOK, "{}") })
	r.GET("/v1/models", func(c *gin.Context) { c.String(http.StatusOK, "models") })

	call := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		// A cluster-internal peer: exactly the shape of address an operator
		// writing a client allow-list never thinks to include.
		req.RemoteAddr = "10.42.0.9:5555"
		r.ServeHTTP(w, req)
		return w.Code
	}

	if got := call(pathJWKS); got != http.StatusOK {
		t.Fatalf("JWKS fetch from a peer got %d; verifiers would be unable to validate any gateway token", got)
	}
	// ...and the exemption stays narrow: it is these two endpoints, not the API.
	if got := call("/v1/models"); got != http.StatusForbidden {
		t.Fatalf("customer traffic from outside the allow-list got %d, want 403", got)
	}
}

// MountHealth hands the whole check one two-second context. Probing peers in
// sequence spent that budget cumulatively, so two peers each answering well
// inside their own timeout still made /readyz report 503 — the gateway taking
// itself out of rotation over the arithmetic of its own health check.
func TestReadinessCheck_PeersShareTheDeadlineConcurrently(t *testing.T) {
	const peerLatency = 600 * time.Millisecond
	slow := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(peerLatency)
			w.WriteHeader(http.StatusOK)
		}))
	}
	core, auth := slow(), slow()
	defer core.Close()
	defer auth.Close()

	cfg := Config{
		CoreURL: core.URL, AuthURL: auth.URL,
		ReadyzPeers:       []string{"core", "auth"},
		ReadyzPeerTimeout: time.Second,
	}.normalize()

	// A shared budget that fits either peer but not both in series.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	start := time.Now()
	if err := mustReadinessCheck(t, cfg)(ctx); err != nil {
		t.Fatalf("two healthy peers must report ready: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*peerLatency {
		t.Fatalf("probes took %v; they ran in sequence and spent the shared deadline twice", elapsed)
	}
}

// /readyz is public and exempt from the IP gate, the concurrency ceiling and
// the rate limiter — all three deliberately, so a saturated gateway cannot
// fail its own healthcheck and get itself killed. That made it the one
// unauthenticated endpoint with an unbounded fan-out: every GET launched a
// fresh probe into core AND auth, so a flood of the cheapest public request
// in the system became a flood against the dependency every authenticated
// request needs. Load shedding routes around the health path, so the health
// path has to bound itself.
func TestReadinessCheck_ConcurrentProbesCoalesceIntoOneFanOut(t *testing.T) {
	var coreHits, authHits atomic.Int64
	server := func(hits *atomic.Int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/readyz" {
				hits.Add(1)
				// Long enough that the followers are genuinely concurrent.
				time.Sleep(100 * time.Millisecond)
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
	}
	core, auth := server(&coreHits), server(&authHits)
	defer core.Close()
	defer auth.Close()

	check := mustReadinessCheck(t, Config{CoreURL: core.URL, AuthURL: auth.URL}.normalize())

	const callers = 50
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := check(context.Background()); err != nil {
				t.Errorf("probe failed: %v", err)
			}
		}()
	}
	wg.Wait()

	// Followers of the in-flight probe, then callers served from the cache.
	// Either way the peers see one fan-out, not fifty.
	if got := coreHits.Load(); got != 1 {
		t.Fatalf("core saw %d probes for %d callers; a public endpoint can flood a critical peer", got, callers)
	}
	if got := authHits.Load(); got != 1 {
		t.Fatalf("auth saw %d probes for %d callers; a public endpoint can flood a critical peer", got, callers)
	}
}

// ...and the cache is a bound, not a freeze: past the TTL the next caller
// re-probes, so a peer that actually goes down is reported.
func TestReadinessGate_ReprobesAfterTheTTL(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var probes atomic.Int64
	result := errors.New("peer down")

	gate := &readinessGate{
		ttl: time.Second,
		now: func() time.Time { return now },
		probe: func(context.Context) error {
			probes.Add(1)
			return result
		},
	}

	if err := gate.check(context.Background()); err == nil {
		t.Fatal("the probe's verdict must reach the caller")
	}
	now = now.Add(500 * time.Millisecond)
	if err := gate.check(context.Background()); err == nil {
		t.Fatal("the cached verdict must still reach the caller")
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("%d probes inside one TTL, want 1", got)
	}

	now = now.Add(time.Second)
	result = nil
	if err := gate.check(context.Background()); err != nil {
		t.Fatalf("a recovered peer must be reported once the TTL lapses: %v", err)
	}
	if got := probes.Load(); got != 2 {
		t.Fatalf("%d probes across two TTLs, want 2", got)
	}
}

// Draining is this process's own state and must never be served from the
// cache: a pod that has begun shutting down leaves the rotation on the very
// next probe, not up to a TTL later.
func TestReadinessCheck_DrainingIsNotCached(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer peer.Close()

	check := mustReadinessCheck(t, Config{CoreURL: peer.URL, AuthURL: peer.URL}.normalize())
	if err := check(context.Background()); err != nil {
		t.Fatalf("expected ready, got %v", err)
	}

	draining.Store(true)
	t.Cleanup(func() { draining.Store(false) })

	if err := check(context.Background()); !errors.Is(err, errDraining) {
		t.Fatalf("got %v; a draining pod must report not-ready immediately, not after the cache expires", err)
	}
}
