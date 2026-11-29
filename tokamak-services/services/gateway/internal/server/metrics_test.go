package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	dto "github.com/prometheus/client_model/go"
)

// gin's Recovery sits OUTSIDE this middleware, so a panic unwinds past it
// before Recovery catches it. Anything after c.Next() never runs, and the
// in-flight gauge — which only ever goes up — leaks permanently.
func TestObserveRequests_PanicDoesNotLeakInflight(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(observeRequests())
	r.GET("/v1/models", func(c *gin.Context) { panic("boom") })

	before := inflightValue(t, "control")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("expected the recovered 500, got %d", w.Code)
	}
	if after := inflightValue(t, "control"); after != before {
		t.Fatalf("in-flight gauge leaked across a panic: %v -> %v", before, after)
	}
}

func inflightValue(t *testing.T, class string) float64 {
	t.Helper()
	g, err := metricInflight.GetMetricWithLabelValues(class)
	if err != nil {
		t.Fatalf("gauge: %v", err)
	}
	var m = &dto.Metric{}
	if err := g.Write(m); err != nil {
		t.Fatalf("write: %v", err)
	}
	return m.GetGauge().GetValue()
}

// ReverseProxy panics with http.ErrAbortHandler when a client hangs up
// mid-stream. Recording that as 500 would put every abandoned generation
// into the error rate an alert watches.
func TestObserveRequests_ClientAbortIsNotA500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(observeRequests())
	r.GET("/v1/models", func(c *gin.Context) { panic(http.ErrAbortHandler) })

	before := requestCount(t, "GET", "control", "/v1/models", "499")
	before500 := requestCount(t, "GET", "control", "/v1/models", "500")

	// The caller is gone: net/http cancels the request context when the peer
	// disconnects, and that is the only evidence the panic value itself
	// cannot carry.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil).WithContext(ctx)

	w := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }()
		r.ServeHTTP(w, req)
	}()

	if got := requestCount(t, "GET", "control", "/v1/models", "499"); got != before+1 {
		t.Fatalf("client abort should record 499, got delta %v", got-before)
	}
	if got := requestCount(t, "GET", "control", "/v1/models", "500"); got != before500 {
		t.Fatalf("client abort must not inflate the 5xx series, got delta %v", got-before500)
	}
}

// The same panic value also means "the UPSTREAM reset and truncated a
// response the client was still reading". Filing that as 499 hides a genuine
// server-side failure behind a code that means the opposite — the 499 mapping
// pointed the wrong way.
func TestObserveRequests_UpstreamTruncationIsNot499(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(observeRequests())
	r.GET("/v1/models", func(c *gin.Context) { panic(http.ErrAbortHandler) })

	before499 := requestCount(t, "GET", "control", "/v1/models", "499")
	before502 := requestCount(t, "GET", "control", "/v1/models", "502")

	// No cancellation: the client is still on the other end of the socket.
	w := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	}()

	if got := requestCount(t, "GET", "control", "/v1/models", "502"); got != before502+1 {
		t.Fatalf("an upstream truncation with a live client should record 502, got delta %v", got-before502)
	}
	if got := requestCount(t, "GET", "control", "/v1/models", "499"); got != before499 {
		t.Fatalf("an upstream truncation must not be written off as a client disconnect, got delta %v", got-before499)
	}
}

func requestCount(t *testing.T, method, class, route, status string) float64 {
	t.Helper()
	c, err := metricRequests.GetMetricWithLabelValues(method, class, route, status)
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	var m = &dto.Metric{}
	if err := c.Write(m); err != nil {
		t.Fatalf("write: %v", err)
	}
	return m.GetCounter().GetValue()
}
