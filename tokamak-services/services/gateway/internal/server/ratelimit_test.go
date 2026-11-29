package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	dto "github.com/prometheus/client_model/go"

	"tokamak/contract"
)

func testLimiter(t *testing.T, now *time.Time) *rateLimiter {
	t.Helper()
	l := &rateLimiter{
		buckets: map[string]*rateBucket{},
		maxKeys: 1000,
		now:     func() time.Time { return *now },
		stop:    make(chan struct{}),
	}
	l.setFailOpen(true)
	t.Cleanup(l.close)
	return l
}

func TestRateLimiter_BurstThenRefusal(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 60, Burst: 3}

	for i := 0; i < 3; i++ {
		if v := l.consume("k", rule); !v.Allowed {
			t.Fatalf("request %d refused inside burst", i+1)
		}
	}
	v := l.consume("k", rule)
	if v.Allowed {
		t.Fatal("4th request inside a burst of 3 should be refused")
	}
	if v.ResetAfter <= 0 {
		t.Fatalf("refusal must carry a positive reset, got %v", v.ResetAfter)
	}
}

func TestRateLimiter_RefillsOverTime(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 60, Burst: 1}

	if v := l.consume("k", rule); !v.Allowed {
		t.Fatal("first request refused")
	}
	if v := l.consume("k", rule); v.Allowed {
		t.Fatal("second request should exhaust a burst of 1")
	}
	// 60 rpm == 1 token/sec.
	now = now.Add(time.Second)
	if v := l.consume("k", rule); !v.Allowed {
		t.Fatal("token should have refilled after one second")
	}
}

func TestRateLimiter_PeekDoesNotConsume(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 60, Burst: 1}

	for i := 0; i < 5; i++ {
		if v := l.peek("k", rule); !v.Allowed {
			t.Fatalf("peek %d refused; peek must not spend tokens", i)
		}
	}
	if v := l.consume("k", rule); !v.Allowed {
		t.Fatal("the token must still be there after five peeks")
	}
}

func TestRateLimiter_DisabledRuleAlwaysAllows(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 0}
	for i := 0; i < 100; i++ {
		if v := l.consume("k", rule); !v.Allowed {
			t.Fatal("a rule with RPM 0 must be inert, not a zero-capacity bucket")
		}
	}
}

func TestRateLimiter_KeysAreIndependent(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 60, Burst: 1}
	l.consume("a", rule)
	if v := l.consume("b", rule); !v.Allowed {
		t.Fatal("exhausting one key must not affect another")
	}
}

// The default: a full bucket map must not start refusing traffic, because a
// memory bound that turns into an outage is worse than the unbounded map it
// replaced.
func TestRateLimiter_SaturatedMapFailsOpenByDefault(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	l.maxKeys = 1
	rule := rateRule{Dimension: "test", RPM: 1, Burst: 1}

	l.consume("first", rule)
	for i := 0; i < 10; i++ {
		if v := l.consume("other", rule); !v.Allowed {
			t.Fatal("a saturated bucket map must admit traffic by default")
		}
	}
}

// ...but GATEWAY_RATELIMIT_FAIL_MODE=closed must actually bind. A setting
// that is documented, plumbed through Config and never read is
// indistinguishable from one that does not work.
func TestRateLimiter_SaturatedMapHonorsFailClosed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	l.maxKeys = 1
	l.setFailOpen(false)
	rule := rateRule{Dimension: "test", RPM: 1, Burst: 1}

	l.consume("first", rule)
	if v := l.consume("other", rule); v.Allowed {
		t.Fatal("fail-closed mode must shed rather than admit unaccounted traffic")
	}
}

func TestLoadConfig_FailModeClosed(t *testing.T) {
	t.Setenv("GATEWAY_RATELIMIT_FAIL_MODE", "closed")
	if LoadConfig().RateLimitFailOpen {
		t.Fatal("fail mode 'closed' must reach Config")
	}
	t.Setenv("GATEWAY_RATELIMIT_FAIL_MODE", "")
	if !LoadConfig().RateLimitFailOpen {
		t.Fatal("default fail mode must be open")
	}
}

func TestParseRateLimitMode(t *testing.T) {
	cases := map[string]rateLimitMode{
		"":         rateLimitOff,
		"off":      rateLimitOff,
		"nonsense": rateLimitOff,
		"observe":  rateLimitObserve,
		"shadow":   rateLimitObserve,
		"enforce":  rateLimitEnforce,
		"ENFORCE":  rateLimitEnforce,
	}
	for in, want := range cases {
		if got := parseRateLimitMode(in); got != want {
			t.Fatalf("parseRateLimitMode(%q) = %q want %q", in, got, want)
		}
	}
}

// The zero value of Config must not half-enable the limiter.
func TestRateLimitMode_ZeroValueIsInactive(t *testing.T) {
	var cfg Config
	if cfg.RateLimitMode.active() {
		t.Fatal("zero-value RateLimitMode must be inactive")
	}
}

func edgeRouter(t *testing.T, cfg Config) (*gin.Engine, *rateLimiter) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg.normalize(), l))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	// Mark it the way the real handlers do: a REJECTED credential, not a
	// dependency failure that merely surfaced as 401.
	r.GET("/unauthorized", func(c *gin.Context) {
		markCredentialRejected(c)
		c.Status(http.StatusUnauthorized)
	})
	return r, l
}

func TestEdgeRateLimit_AnonymousIPIsLimited(t *testing.T) {
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 2, RLAuthFailIPRPM: 100}
	r, _ := edgeRouter(t, cfg)

	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.7:5555"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: got %d want 200", i+1, w.Code)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "203.0.113.7:5555"
	r.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d want 429", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 must carry Retry-After")
	}
	if w.Header().Get("RateLimit-Limit") == "" {
		t.Fatal("429 must carry RateLimit-Limit")
	}
	// core owns X-RateLimit-* for usage budgets; the edge must not collide.
	if w.Header().Get("X-RateLimit-Limit") != "" {
		t.Fatal("edge limiter must not emit X-RateLimit-*, which core uses for budgets")
	}
}

func TestEdgeRateLimit_ObserveModeDoesNotRefuse(t *testing.T) {
	cfg := Config{RateLimitMode: rateLimitObserve, RLAnonIPRPM: 1, RLAuthFailIPRPM: 100}
	r, _ := edgeRouter(t, cfg)
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.9:5555"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("observe mode must never refuse; request %d got %d", i+1, w.Code)
		}
	}
}

func TestEdgeRateLimit_OffModeIsInert(t *testing.T) {
	cfg := Config{RateLimitMode: rateLimitOff, RLAnonIPRPM: 1}
	r, _ := edgeRouter(t, cfg)
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.10:5555"
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("off mode must never refuse; request %d got %d", i+1, w.Code)
		}
	}
}

// A credentialed caller is governed by the principal dimensions, not by the
// anonymous IP bucket — otherwise one tenant behind a NAT throttles another.
func TestEdgeRateLimit_CredentialedTrafficSkipsAnonBucket(t *testing.T) {
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 100}
	r, _ := edgeRouter(t, cfg)
	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.11:5555"
		req.Header.Set("X-API-Key", "sk-test")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("authenticated request %d refused by the anonymous bucket (%d)", i+1, w.Code)
		}
	}
}

// The brute-force gate charges a token per FAILURE, so valid traffic is
// never throttled by it, and a run of 401s eventually closes the door.
func TestEdgeRateLimit_AuthFailureGate(t *testing.T) {
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 0, RLAuthFailIPRPM: 2}
	r, _ := edgeRouter(t, cfg)

	call := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "203.0.113.12:5555"
		r.ServeHTTP(w, req)
		return w.Code
	}

	// The budget is the bucket's CAPACITY — authFailBurst, not the RPM. The
	// two used to be the same number; separating them is what keeps a NAT's
	// concurrency off an abuse threshold.
	budget := authFailBurst(cfg.RLAuthFailIPRPM)
	for i := 0; i < budget; i++ {
		if got := call("/unauthorized"); got != http.StatusUnauthorized {
			t.Fatalf("failure %d got %d", i+1, got)
		}
	}
	if got := call("/x"); got != http.StatusTooManyRequests {
		t.Fatalf("after exhausting the failure budget the source must be refused, got %d", got)
	}
}

// The auth mounts are served by a plain proxy that resolves no identity, so
// nothing there calls markCredentialRejected — leaving the most direct
// credential-checking endpoints in the system as the ones the brute-force
// gate did not cover. A 401 that AUTH wrote is auth's own verdict on the
// credential, and safe to charge.
func TestEdgeRateLimit_AuthProxyRejectionChargesTheGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 0, RLAuthFailIPRPM: 2}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	// What the plain auth proxy does: relay auth's status, mark nothing.
	r.POST("/*path", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })

	call := func() int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/identity", nil)
		req.RemoteAddr = "203.0.113.13:5555"
		req.Header.Set("Authorization", "Bearer guess")
		r.ServeHTTP(w, req)
		return w.Code
	}

	budget := authFailBurst(cfg.RLAuthFailIPRPM)
	for i := 0; i < budget; i++ {
		if got := call(); got != http.StatusUnauthorized {
			t.Fatalf("guess %d got %d, want the relayed 401", i+1, got)
		}
	}
	if got := call(); got != http.StatusTooManyRequests {
		t.Fatalf("got %d; guessing against /api/auth/identity was never charged to the gate", got)
	}
}

func TestPrincipalRules_APIKeyClassSelectsRule(t *testing.T) {
	cfg := Config{RLKeyInferenceRPM: 600, RLKeyManagementRPM: 120, RLOrgRPM: 3000}.normalize()

	inference := identityResponse{AuthMethod: "api_key", APIKeyID: "key-1", KeyClass: "inference", OrganizationID: 5}
	rules := principalRules(cfg.traffic(), inference, classInference, http.MethodPost)
	if len(rules) == 0 || rules[0].rule.Dimension != "key_inference" {
		t.Fatalf("expected key_inference first, got %+v", rules)
	}
	if rules[0].rule.RPM != 600 {
		t.Fatalf("got RPM %d", rules[0].rule.RPM)
	}

	management := identityResponse{AuthMethod: "api_key", APIKeyID: "key-2", KeyClass: "management", OrganizationID: 5}
	rules = principalRules(cfg.traffic(), management, classBilling, http.MethodGet)
	if rules[0].rule.Dimension != "key_management" {
		t.Fatalf("expected key_management, got %q", rules[0].rule.Dimension)
	}
}

func TestPrincipalRules_SessionPrincipalUsesSessionRule(t *testing.T) {
	cfg := Config{RLSessionRPM: 600, RLOrgRPM: 3000}.normalize()
	session := identityResponse{AuthMethod: "jwt", ID: "user-9", OrganizationID: 7}
	rules := principalRules(cfg.traffic(), session, classControl, http.MethodGet)
	if len(rules) != 2 {
		t.Fatalf("expected session + org, got %+v", rules)
	}
	if rules[0].rule.Dimension != "session" || rules[1].rule.Dimension != "org" {
		t.Fatalf("wrong dimensions: %+v", rules)
	}
}

// Billing mutations get their own bucket; billing READS do not, so the
// credential that spent the credits can still read the balance.
func TestPrincipalRules_BillingMutationOnly(t *testing.T) {
	cfg := Config{RLSessionRPM: 600, RLBillingMutateRPM: 20, RLOrgRPM: 3000}.normalize()
	id := identityResponse{AuthMethod: "jwt", ID: "user-1", OrganizationID: 3, BillingSubjectID: "org_abc"}

	write := principalRules(cfg.traffic(), id, classBilling, http.MethodPost)
	if !hasDimension(write, "billing_mutation") {
		t.Fatalf("POST to billing must carry the mutation dimension: %+v", write)
	}
	read := principalRules(cfg.traffic(), id, classBilling, http.MethodGet)
	if hasDimension(read, "billing_mutation") {
		t.Fatalf("GET on billing must not be charged the mutation bucket: %+v", read)
	}
}

func TestPrincipalRules_BillingKeyedOnSubjectNotNumericOrg(t *testing.T) {
	cfg := Config{RLBillingMutateRPM: 20}.normalize()
	id := identityResponse{AuthMethod: "jwt", ID: "u", OrganizationID: 42, BillingSubjectID: "org_public"}
	for _, r := range principalRules(cfg.traffic(), id, classBilling, http.MethodPost) {
		if r.rule.Dimension == "billing_mutation" && !strings.Contains(r.key, "org_public") {
			t.Fatalf("billing bucket must key on the billing subject, got %q", r.key)
		}
	}
}

func hasDimension(rules []rateCandidate, dim string) bool {
	for _, r := range rules {
		if r.rule.Dimension == dim {
			return true
		}
	}
	return false
}

func TestPrincipalRateLimit_RefusesWhenExhausted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLKeyInferenceRPM: 1, RLKeyInferenceBurst: 1}.normalize()
	identity := identityResponse{AuthMethod: "api_key", APIKeyID: "k", KeyClass: string(contract.KeyClassInference)}

	newCtx := func() (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		return c, w
	}

	c, _ := newCtx()
	if !principalRateLimit(c, cfg, l, identity, true) {
		t.Fatal("first request must pass")
	}
	c, w := newCtx()
	if principalRateLimit(c, cfg, l, identity, true) {
		t.Fatal("second request must be refused")
	}
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d want 429", w.Code)
	}
}

func TestPrincipalRateLimit_UnresolvedIdentityIsNotGated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLKeyInferenceRPM: 1}.normalize()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if !principalRateLimit(c, cfg, l, identityResponse{}, false) {
		t.Fatal("an unresolved identity must not be gated here")
	}
}

// Eviction must never hand a depleted key a fresh burst. A limiter that can
// be reset by going quiet for the sweep interval is not a limiter.
func TestRateLimiter_SweepPreservesDepletedBucket(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	// Burst far larger than the per-second refill, so idling for the sweep
	// interval does NOT refill the bucket.
	rule := rateRule{Dimension: "test", RPM: 6, Burst: 600}

	for i := 0; i < 600; i++ {
		l.consume("k", rule)
	}
	if v := l.consume("k", rule); v.Allowed {
		t.Fatal("precondition: bucket should be exhausted")
	}

	now = now.Add(2 * rateSweepInterval)
	l.sweep(rateSweepInterval)

	if _, ok := l.buckets["k"]; !ok {
		t.Fatal("a bucket that has not refilled must survive the sweep")
	}
}

// A bucket that would have refilled anyway is still reclaimed — dropping it
// is observably identical to keeping it.
func TestRateLimiter_SweepEvictsRefilledBucket(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	rule := rateRule{Dimension: "test", RPM: 600, Burst: 10}

	l.consume("k", rule)
	now = now.Add(2 * rateSweepInterval)
	l.sweep(rateSweepInterval)

	if _, ok := l.buckets["k"]; ok {
		t.Fatal("a fully refilled idle bucket should be reclaimed")
	}
}

func TestRateLimiter_EvictionUnderSaturationKeepsDepleted(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	l.maxKeys = 1
	rule := rateRule{Dimension: "test", RPM: 6, Burst: 600}

	for i := 0; i < 600; i++ {
		l.consume("victim", rule)
	}
	now = now.Add(2 * rateSweepInterval)

	l.consume("newcomer", rule)
	if _, ok := l.buckets["victim"]; !ok {
		t.Fatal("saturation eviction must not reclaim a depleted bucket either")
	}
}

// An API key whose id auth did not supply must not fall through to the
// looser SESSION limit — that inverts the privilege the key classes exist to
// express, handing a management key the bigger allowance.
func TestPrincipalRules_UnidentifiedAPIKeyGetsTheStrictestRule(t *testing.T) {
	cfg := Config{RLKeyInferenceRPM: 600, RLKeyManagementRPM: 120, RLSessionRPM: 6000, RLOrgRPM: 3000}.normalize()
	id := identityResponse{AuthMethod: "api_key", ID: "principal-1", OrganizationID: 4} // no APIKeyID, no KeyClass

	rules := principalRules(cfg.traffic(), id, classInference, http.MethodPost)
	if len(rules) == 0 {
		t.Fatal("an api-key principal must always get a credential bucket")
	}
	if rules[0].rule.Dimension == "session" {
		t.Fatal("an api-key principal fell through to the session limit")
	}
	if rules[0].rule.RPM != 120 {
		t.Fatalf("expected the strictest class limit (120), got %d", rules[0].rule.RPM)
	}
	if !strings.HasPrefix(rules[0].key, "key-unidentified:") {
		t.Fatalf("bucket should be keyed on the principal, got %q", rules[0].key)
	}
}

func TestPrincipalRules_ManagementKeyKeepsItsTighterLimit(t *testing.T) {
	cfg := Config{RLKeyInferenceRPM: 600, RLKeyManagementRPM: 120, RLSessionRPM: 6000}.normalize()
	id := identityResponse{AuthMethod: "api_key", APIKeyID: "k1", KeyClass: "management", ID: "p"}
	rules := principalRules(cfg.traffic(), id, classBilling, http.MethodPost)
	if rules[0].rule.RPM != 120 {
		t.Fatalf("got %d want 120", rules[0].rule.RPM)
	}
}

// A session principal is still a session principal.
func TestPrincipalRules_SessionUnaffected(t *testing.T) {
	cfg := Config{RLSessionRPM: 600, RLOrgRPM: 3000}.normalize()
	id := identityResponse{AuthMethod: "jwt", ID: "user-1", OrganizationID: 2}
	if got := principalRules(cfg.traffic(), id, classControl, http.MethodGet)[0].rule.Dimension; got != "session" {
		t.Fatalf("got %q want session", got)
	}
}

// The credential header is UNVERIFIED at the edge pass, so it must not buy
// an exemption from the IP bucket on a route whose principal pass never
// runs. A public billing webhook with a junk Authorization header was
// charged to no limiter at all.
func TestEdgeRateLimit_PublicRouteWithJunkCredentialIsStillMetered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 2, RLAuthFailIPRPM: 100}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	call := func() int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe", nil)
		req.RemoteAddr = "203.0.113.50:4444"
		req.Header.Set("Authorization", "Bearer junk-not-validated-yet")
		r.ServeHTTP(w, req)
		return w.Code
	}
	if first, second := call(), call(); first != http.StatusOK || second != http.StatusOK {
		t.Fatal("the first two requests should be admitted")
	}
	if got := call(); got != http.StatusTooManyRequests {
		t.Fatalf("got %d; an unverified header must not exempt a public route from the IP bucket", got)
	}
}

// A caller on an authenticated route is still governed by the principal
// pass, so it keeps its exemption.
func TestEdgeRateLimit_CredentialedPrivateRouteStillExempt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 100}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	for i := 0; i < 5; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "203.0.113.51:4444"
		req.Header.Set("X-API-Key", "sk-test")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d got %d; principal-governed traffic keeps its exemption", i+1, w.Code)
		}
	}
}

// The OTLP key is unverified, so rotating it must not mint a fresh burst.
// A stable IP dimension has to carry the floor.
func TestIngestRateLimit_RotatingKeysCannotEvadeTheLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLIngestKeyRPM: 3}.normalize()

	call := func(key string) bool {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/metrics/task-1/v1/logs", nil)
		c.Request.RemoteAddr = "203.0.113.60:5555"
		c.Request.Header.Set("X-API-Key", key)
		c.Set(callerIPKey, "203.0.113.60")
		return ingestRateLimit(c, cfg, l)
	}
	allowed := 0
	for i := 0; i < 10; i++ {
		if call(fmt.Sprintf("random-key-%d", i)) {
			allowed++
		}
	}
	if allowed > 3 {
		t.Fatalf("%d requests admitted with 10 distinct keys; the IP floor did not hold", allowed)
	}
}

// An auth OUTAGE must not burn the shared brute-force bucket. Before this,
// identity failures that were our problem surfaced as 401 and charged the
// IP, so a few minutes of auth being down kept answering 429 to an entire
// NAT after auth recovered.
func TestEdgeRateLimit_AuthOutageDoesNotChargeTheBruteForceBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 0, RLAuthFailIPRPM: 2}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	// A 401 that is NOT a credential rejection — the shape an auth outage
	// used to produce.
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.RemoteAddr = "203.0.113.70:5555"
		r.ServeHTTP(w, req)
		if w.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d got 429; a dependency failure must not charge the credential gate", i+1)
		}
	}
}

// Direct auth-proxy mounts never reach the principal pass, so an unverified
// header must not exempt them from the edge bucket.
func TestPrincipalPassCharges_DirectAuthMountsAreMetered(t *testing.T) {
	for _, p := range []string{"/api/auth/preview-login", "/auth/callback", "/v1/me/identity", "/v1/me/organizations"} {
		if principalPassCharges(http.MethodPost, p) {
			t.Fatalf("%s is served without a forwarder; the principal pass never charges it", p)
		}
	}
	for _, p := range []string{"/v1/chat/completions", "/v1/models", "/v1/billing/credits"} {
		if !principalPassCharges(http.MethodPost, p) {
			t.Fatalf("%s does reach the principal pass and should keep its exemption", p)
		}
	}
	if principalPassCharges(http.MethodPost, "/v1/billing/webhooks/stripe") {
		t.Fatal("a public route returns before identity resolution and must stay metered at the edge")
	}
}

// A valid but wrong-class key is rejected 403 by the class gate — which is
// neither a credential rejection (so the brute-force gate ignores it) nor a
// principal charge. Metering has to happen first, or such a key drives
// unlimited identity lookups against auth for free.
func TestPrincipalRateLimit_ChargedBeforeTheClassGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLKeyManagementRPM: 2, RLKeyInferenceRPM: 600}.normalize()

	// A management-class key aimed at an inference route: the class gate
	// will refuse it, but it must be charged on the way.
	identity := identityResponse{
		AuthMethod: "api_key", APIKeyID: "mgmt-key", KeyClass: string(contract.KeyClassManagement),
	}
	newCtx := func() (*gin.Context, *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		return c, w
	}
	for i := 0; i < 2; i++ {
		c, _ := newCtx()
		if !principalRateLimit(c, cfg, l, identity, true) {
			t.Fatalf("request %d should be admitted by the limiter", i+1)
		}
	}
	c, w := newCtx()
	if principalRateLimit(c, cfg, l, identity, true) {
		t.Fatal("a wrong-class key must exhaust its bucket like any other")
	}
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d want 429", w.Code)
	}
}

// rateEventCount reads one rate-limit outcome counter.
func rateEventCount(t *testing.T, dimension, event string) float64 {
	t.Helper()
	c, err := metricRateLimitEvents.GetMetricWithLabelValues(dimension, event)
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	var m = &dto.Metric{}
	if err := c.Write(m); err != nil {
		t.Fatalf("write: %v", err)
	}
	return m.GetCounter().GetValue()
}

// Checking the brute-force bucket without charging it bounds the RATE of
// failed credential attempts but not their CONCURRENCY: tokens were only
// taken after a 401 had been written, so every request in a parallel burst
// read the same full bucket before any of them had been answered. An attacker
// could put as many guesses in flight as the global in-flight ceiling allows
// — 2000 by default — against a limit of 20 per minute, each one costing Auth
// a full identity lookup.
func TestEdgeRateLimit_ConcurrentGuessesCannotOutrunTheBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAuthFailIPRPM: 1}.normalize()

	// The gate's CAPACITY, not its rate: authFailBurstFloor keeps a NAT's
	// legitimate concurrency from hitting an abuse threshold, so the bound a
	// guesser meets is that floor.
	capacity := authFailBurst(cfg.RLAuthFailIPRPM)

	release := make(chan struct{})
	arrived := make(chan struct{}, capacity+1)
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) {
		arrived <- struct{}{}
		<-release
		markCredentialRejected(c)
		c.Status(http.StatusUnauthorized)
	})

	call := func() int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "203.0.113.70:4444"
		req.Header.Set("Authorization", "Bearer guess")
		r.ServeHTTP(w, req)
		return w.Code
	}

	// Fill the bucket with guesses that reach the handler and stay there.
	for i := 0; i < capacity; i++ {
		go call()
	}
	for i := 0; i < capacity; i++ {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d guesses reached the handler", i, capacity)
		}
	}

	// One more, while they are all still in flight, must not reach Auth.
	if got := call(); got != http.StatusTooManyRequests {
		t.Fatalf("a concurrent guess got %d; in-flight attempts outran a bucket of %d", got, capacity)
	}
	close(release)

	select {
	case <-arrived:
		t.Fatal("the refused guess reached the handler")
	default:
	}
}

// ...and the refund keeps the property the check-only shape was written for:
// a caller with valid credentials is never throttled here, however much
// traffic it sends.
func TestEdgeRateLimit_ValidCredentialsAreNeverChargedTheBruteForceBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAuthFailIPRPM: 1}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) {
		// What the real handlers do the moment Auth verifies the credential.
		markCredentialAccepted(c)
		c.Status(http.StatusOK)
	})

	for i := 0; i < 20; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "203.0.113.71:4444"
		req.Header.Set("Authorization", "Bearer good")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d got %d; a verified credential must not burn brute-force capacity", i+1, w.Code)
		}
	}
}

// OTLP ingest carries an X-API-Key that CORE validates, answering 200 even on
// a bad key so exporters do not retry-storm. It can never be a credential
// rejection, so reserving brute-force capacity for it would only let a burst
// of telemetry throttle real logins.
func TestEdgeRateLimit_IngestDoesNotReserveBruteForceCapacity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAuthFailIPRPM: 1}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/metrics/task-1/v1/logs", nil)
		req.RemoteAddr = "203.0.113.72:4444"
		req.Header.Set("X-API-Key", "runner-key")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("telemetry POST %d got %d; ingest must not consume the brute-force bucket", i+1, w.Code)
		}
	}
}

// Observe mode exists to size a limit before enforcing it, so it has to
// evaluate every dimension. `return !refuse(...)` on the IP breach looked
// equivalent and was not: refuse returns false when nothing is enforced, so
// the early return skipped the key check and omitted every ingest_key
// would_block precisely when both dimensions were breached.
func TestIngestRateLimit_ObserveModeRecordsBothDimensions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitObserve, RLIngestKeyRPM: 1}.normalize()

	call := func() bool {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/metrics/task-1/v1/logs", nil)
		c.Request.Header.Set("X-API-Key", "runner-key")
		c.Set(callerIPKey, "203.0.113.73")
		return ingestRateLimit(c, cfg, l)
	}

	call() // drains both buckets
	beforeIP := rateEventCount(t, "ingest_ip", "would_block")
	beforeKey := rateEventCount(t, "ingest_key", "would_block")

	if !call() {
		t.Fatal("observe mode must not stop the request")
	}

	if got := rateEventCount(t, "ingest_ip", "would_block"); got != beforeIP+1 {
		t.Fatalf("ingest_ip would_block delta %v, want 1", got-beforeIP)
	}
	if got := rateEventCount(t, "ingest_key", "would_block"); got != beforeKey+1 {
		t.Fatalf("ingest_key would_block delta %v; the IP breach short-circuited the key check", got-beforeKey)
	}
}

// The reservation must not turn a 20-per-minute abuse threshold into a
// 20-request concurrency ceiling for one NAT. A customer's office, or a burst
// of inference keys sharing an egress IP, is one source — and its concurrency
// was capped below the 60-request burst the inference key rule itself grants.
func TestEdgeRateLimit_ConcurrentValidCredentialsAreNotThrottled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	// The shipped default.
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAuthFailIPRPM: 20}.normalize()

	release := make(chan struct{})
	var refused, served atomic.Int64
	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) {
		// Auth answers, and the gateway hands the token straight back — but
		// the request itself runs on, as a generation does for minutes.
		markCredentialAccepted(c)
		<-release
		c.Status(http.StatusOK)
	})

	// Comfortably above the configured rate and above the inference burst.
	const concurrent = 40
	var wg sync.WaitGroup
	for i := 0; i < concurrent; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.RemoteAddr = "203.0.113.80:4444"
			req.Header.Set("Authorization", "Bearer good")
			r.ServeHTTP(w, req)
			if w.Code == http.StatusTooManyRequests {
				refused.Add(1)
			} else {
				served.Add(1)
			}
		}()
	}
	// Let them pile up before any of them can finish.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := refused.Load(); got != 0 {
		t.Fatalf("%d of %d concurrent valid requests were refused by the brute-force gate", got, concurrent)
	}
	if got := served.Load(); got != concurrent {
		t.Fatalf("served %d of %d", got, concurrent)
	}
}

// A reservation abandoned on an early return is never given back. A
// credential-bearing request that met an exhausted anonymous bucket was
// refused 429 *and* kept its brute-force token — so repeating a refusal that
// validated no credential at all drained the gate and eventually locked out
// the valid traffic behind that NAT.
func TestEdgeRateLimit_RefusalElsewhereDoesNotDrainTheBruteForceGate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 2}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.POST("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	const ip = "203.0.113.90:4444"
	call := func(path string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.RemoteAddr = ip
		req.Header.Set("Authorization", "Bearer good")
		r.ServeHTTP(w, req)
		return w.Code
	}

	// A public route on a SERVICE proxy: edge-metered, so the tiny anonymous
	// bucket refuses everything after the first.
	refusals := 0
	for i := 0; i < authFailBurst(cfg.RLAuthFailIPRPM)+6; i++ {
		if call("/v1/billing/webhooks/stripe") == http.StatusTooManyRequests {
			refusals++
		}
	}
	if refusals == 0 {
		t.Fatal("the anonymous bucket never refused; the test proves nothing")
	}

	// None of those refusals judged a credential, so the brute-force budget
	// must be untouched — a private route is exempt from the anonymous bucket
	// and governed only by the gate.
	if got := call("/v1/chat/completions"); got != http.StatusOK {
		t.Fatalf("got %d after %d unrelated refusals; the gate leaked a token on every one", got, refusals)
	}
}

// coreProxy.handler does NOT return early on a public route: it resolves
// whatever credential the request carries and runs the principal pass. Saying
// otherwise charged those requests twice — once to the shared anonymous IP
// bucket and again to the caller's key and organization — so a client that
// attaches its API key globally burned inference quota polling /v1/version,
// and was throttled by strangers behind the same NAT while doing it.
func TestPrincipalPassCharges_MatchesWhereTheMountActuallyCharges(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"public core route resolves identity", http.MethodGet, "/v1/version", true},
		{"public core swagger", http.MethodGet, "/swagger/index.html", true},
		{"private core route", http.MethodPost, "/v1/chat/completions", true},
		{"public service-proxy route returns early", http.MethodPost, "/v1/billing/webhooks/stripe", false},
		{"private service-proxy route resolves identity", http.MethodGet, "/v1/billing/wallet", true},
		{"auth mount has no forwarder at all", http.MethodPost, "/api/auth/preview-login", false},
		{"auth mount /v1/me surface", http.MethodGet, "/v1/me/identity", false},
	}
	for _, tc := range cases {
		if got := principalPassCharges(tc.method, tc.path); got != tc.want {
			t.Errorf("%s: principalPassCharges(%s %s) = %v, want %v", tc.name, tc.method, tc.path, got, tc.want)
		}
	}
}

// ...and end to end: a credentialed public core request is not also charged
// to the anonymous bucket it shares with everyone behind its NAT.
func TestEdgeRateLimit_CredentialedPublicCoreRouteIsNotDoubleCharged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 100}.normalize()

	r := gin.New()
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.GET("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	for i := 0; i < 10; i++ {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/version", nil)
		req.RemoteAddr = "203.0.113.91:4444"
		req.Header.Set("Authorization", "Bearer good")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("probe %d got %d; the principal pass already meters this route", i+1, w.Code)
		}
	}

	// The exemption still needs a credential: anonymous callers keep the bucket.
	anon := func() int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/version", nil)
		req.RemoteAddr = "203.0.113.92:4444"
		r.ServeHTTP(w, req)
		return w.Code
	}
	if anon() != http.StatusOK {
		t.Fatal("the first anonymous probe should be admitted")
	}
	if got := anon(); got != http.StatusTooManyRequests {
		t.Fatalf("anonymous traffic got %d; a public route with no principal must stay IP-metered", got)
	}
}

func TestEdgeRateLimit_CredentialRouteRefusalIsUncacheable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{RateLimitMode: rateLimitEnforce, RLAnonIPRPM: 1, RLAuthFailIPRPM: 100}.normalize()

	r := gin.New()
	r.Use(credentialRouteCacheHeaders())
	r.Use(resolveClientIP(mustResolver(newClientIPResolver(nil, "test"))))
	r.Use(edgeRateLimit(cfg, l))
	r.GET("/*path", func(c *gin.Context) { c.Status(http.StatusOK) })

	request := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "203.0.113.93:4444"
		r.ServeHTTP(w, req)
		return w
	}
	if w := request("/auth/refresh-token"); w.Code != http.StatusOK {
		t.Fatalf("first credential-route request got %d", w.Code)
	}
	w := request("/auth/refresh-token")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second credential-route request got %d, want 429", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := w.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	// The edge policy must not change for ordinary routes.
	w = request("/v1/models")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Cache-Control") != "" || w.Header().Get("Pragma") != "" {
		t.Fatal("credential cache policy leaked to a non-credential route")
	}
}
