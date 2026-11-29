package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	dto "github.com/prometheus/client_model/go"

	"tokamak/contract/serviceruntime"
)

// tokamak_gateway_stream_abort_total names the cause that the 499/502 tests in
// metrics_test.go infer from the status code: the same ErrAbortHandler is
// client_gone when the request context was cancelled and upstream_reset when
// the caller was still there.
func TestObserveRequests_StreamAbortNamesTheCause(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(observeRequests())
	r.POST("/v1/messages", func(c *gin.Context) { panic(http.ErrAbortHandler) })
	r.POST("/v1/chat/completions", func(c *gin.Context) { panic("boom") })

	serve := func(req *http.Request) {
		defer func() { _ = recover() }()
		r.ServeHTTP(httptest.NewRecorder(), req)
	}

	gone, reset := streamAbortCount(t, streamAbortClientGone), streamAbortCount(t, streamAbortUpstreamReset)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	serve(httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx))
	if got := streamAbortCount(t, streamAbortClientGone); got != gone+1 {
		t.Fatalf("a cancelled caller should count one client_gone abort, got delta %v", got-gone)
	}
	if got := streamAbortCount(t, streamAbortUpstreamReset); got != reset {
		t.Fatalf("a client abort must not count as an upstream reset, got delta %v", got-reset)
	}

	serve(httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if got := streamAbortCount(t, streamAbortUpstreamReset); got != reset+1 {
		t.Fatalf("a truncation with a live caller should count one upstream_reset abort, got delta %v", got-reset)
	}

	// An ordinary panic is not a stream abort at all.
	gone, reset = streamAbortCount(t, streamAbortClientGone), streamAbortCount(t, streamAbortUpstreamReset)
	serve(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if streamAbortCount(t, streamAbortClientGone) != gone || streamAbortCount(t, streamAbortUpstreamReset) != reset {
		t.Fatal("a plain handler panic was counted as a stream abort")
	}
}

// Both causes are on the scraped registry from boot, before any abort.
func TestStreamAbortSeriesExistBeforeTheFirstAbort(t *testing.T) {
	registerMetrics()
	families, err := serviceruntime.MetricsRegistry().Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	causes := map[string]bool{}
	for _, fam := range families {
		if fam.GetName() != "tokamak_gateway_stream_abort_total" {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "cause" {
					causes[l.GetValue()] = true
				}
			}
		}
	}
	if !causes[streamAbortClientGone] || !causes[streamAbortUpstreamReset] || len(causes) != 2 {
		t.Fatalf("stream abort causes on the registry = %v, want exactly client_gone and upstream_reset", causes)
	}
}

func streamAbortCount(t *testing.T, cause string) float64 {
	t.Helper()
	c, err := metricStreamAbort.GetMetricWithLabelValues(cause)
	if err != nil {
		t.Fatalf("counter: %v", err)
	}
	m := &dto.Metric{}
	if err := c.Write(m); err != nil {
		t.Fatalf("write: %v", err)
	}
	return m.GetCounter().GetValue()
}
