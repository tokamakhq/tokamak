package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	dto "github.com/prometheus/client_model/go"
)

func notFoundCtx(method string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, "/v1/chat/completions", nil)
	return c, rec
}

var notFoundKey = identityResponse{ID: "7", AuthMethod: "api_key", APIKeyID: "key-1", KeyClass: "inference"}

// Observe (the default): a key that keeps getting 404s drains its bucket and
// is counted as would_block, but nothing is refused, and a 2xx never charges.
func TestNotFoundBudgetObservesWithoutRefusing(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{NotFoundLimitMode: rateLimitObserve, RLKeyNotFoundRPM: 3}
	before := rateEventCount(t, notFoundDimension, "would_block")

	for i := 0; i < 10; i++ { // successes never charge
		c, _ := notFoundCtx(http.MethodPost)
		b, ok := checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference)
		if !ok || b == nil {
			t.Fatal("an inference POST from an API key must be governed and admitted")
		}
		b.settle(http.StatusOK)
	}
	if len(l.buckets) != 0 {
		t.Fatal("a key that never got a 404 was put in the bucket map")
	}
	for i := 0; i < 3; i++ {
		c, _ := notFoundCtx(http.MethodPost)
		b, _ := checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference)
		b.settle(http.StatusNotFound)
	}
	c, rec := notFoundCtx(http.MethodPost)
	b, ok := checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference)
	if !ok || b == nil || c.IsAborted() || rec.Code != http.StatusOK {
		t.Fatal("observe mode refused a request")
	}
	if got := rateEventCount(t, notFoundDimension, "would_block") - before; got != 1 {
		t.Fatalf("would_block delta %v, want 1", got)
	}
	// The bucket refills at the configured rate.
	now = now.Add(time.Minute)
	c, _ = notFoundCtx(http.MethodPost)
	checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference)
	if got := rateEventCount(t, notFoundDimension, "would_block") - before; got != 1 {
		t.Fatalf("a refilled bucket was still counted (delta %v)", got)
	}
}

func TestNotFoundBudgetEnforceRefusesWith429(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{NotFoundLimitMode: rateLimitEnforce, RLKeyNotFoundRPM: 1}
	c, _ := notFoundCtx(http.MethodPost)
	b, _ := checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference)
	b.settle(http.StatusNotFound)
	c, rec := notFoundCtx(http.MethodPost)
	if _, ok := checkNotFoundBudget(c, cfg, l, notFoundKey, true, classInference); ok || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("enforce: admitted=%v status=%d, want a 429", ok, rec.Code)
	}
	// Another key is unaffected.
	other := notFoundKey
	other.APIKeyID = "key-2"
	c, _ = notFoundCtx(http.MethodPost)
	if _, ok := checkNotFoundBudget(c, cfg, l, other, true, classInference); !ok {
		t.Fatal("one key's 404s refused another key")
	}
}

func TestNotFoundBudgetGovernsOnlyAPIKeyInferencePosts(t *testing.T) {
	now := time.Unix(1700000000, 0)
	l := testLimiter(t, &now)
	cfg := Config{NotFoundLimitMode: rateLimitObserve, RLKeyNotFoundRPM: 3}
	session := identityResponse{ID: "7", AuthMethod: "jwt"}
	cases := map[string]struct {
		cfg      Config
		method   string
		identity identityResponse
		resolved bool
		class    routeClass
	}{
		"session caller":        {cfg, http.MethodPost, session, true, classInference},
		"unresolved identity":   {cfg, http.MethodPost, notFoundKey, false, classInference},
		"control-plane route":   {cfg, http.MethodPost, notFoundKey, true, classControl},
		"GET":                   {cfg, http.MethodGet, notFoundKey, true, classInference},
		"mode off":              {Config{NotFoundLimitMode: rateLimitOff, RLKeyNotFoundRPM: 3}, http.MethodPost, notFoundKey, true, classInference},
		"zero-value config":     {Config{}, http.MethodPost, notFoundKey, true, classInference},
		"rpm 0 (dimension off)": {Config{NotFoundLimitMode: rateLimitEnforce}, http.MethodPost, notFoundKey, true, classInference},
	}
	for name, tc := range cases {
		c, _ := notFoundCtx(tc.method)
		if b, ok := checkNotFoundBudget(c, tc.cfg, l, tc.identity, tc.resolved, tc.class); b != nil || !ok {
			t.Fatalf("%s: governed=%v admitted=%v, want ungoverned and admitted", name, b != nil, ok)
		}
	}
	var nilBudget *notFoundBudget
	nilBudget.settle(http.StatusNotFound) // must not panic
}

func TestRequestOutcomeLabelsAreBounded(t *testing.T) {
	for status, want := range map[int]string{
		200: "success", 204: "success", 302: "success", 400: "client_error", 401: "client_error",
		404: "not_found", 429: "client_error", 499: "client_closed", 500: "server_error", 503: "server_error",
	} {
		if got := requestOutcome(status); got != want {
			t.Fatalf("requestOutcome(%d) = %q, want %q", status, got, want)
		}
	}
	// The outcome series is observed beside the unchanged class-only series.
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(observeRequests())
	r.POST("/v1/chat/completions", func(c *gin.Context) { c.Status(http.StatusNotFound) })
	before := outcomeSamples(t, string(classForRequest(http.MethodPost, "/v1/chat/completions")), "not_found")
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if got := outcomeSamples(t, string(classForRequest(http.MethodPost, "/v1/chat/completions")), "not_found") - before; got != 1 {
		t.Fatalf("not_found samples delta %d, want 1", got)
	}
}

func outcomeSamples(t *testing.T, class, outcome string) uint64 {
	t.Helper()
	h, err := metricRequestOutcomeDuration.GetMetricWithLabelValues(class, outcome)
	if err != nil {
		t.Fatal(err)
	}
	m := &dto.Metric{}
	if err := h.(interface{ Write(*dto.Metric) error }).Write(m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}
