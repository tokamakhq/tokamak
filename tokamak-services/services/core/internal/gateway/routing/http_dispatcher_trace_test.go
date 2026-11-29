// Trace-continuity test for the HTTPDispatcher. Plan §4.1.
//
// The wire-level property under test is: an inbound request to the
// gateway carrying a W3C `traceparent` header must surface at the
// stub-core handler with the SAME trace-id on its inbound traceparent.
// This is the integration-time guarantee that backs the Grafana cross-
// service trace dashboard regardless of whether a real OTel SDK is
// installed.
//
// Without an SDK the global TracerProvider is a no-op, but the
// propagation.TraceContext propagator we install at runtime boot still
// copies the header through. The dispatcher's otelhttp.NewTransport
// performs Inject on the outbound; with no real span in context the
// inject is a no-op, and httputil.ReverseProxy's default header copy
// preserves the original inbound traceparent end-to-end. Either way,
// the trace-id observed by core MUST equal the trace-id the client
// sent.
package routing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"tokamak/contract"
)

func TestHTTPDispatcher_TraceparentFlowsAcrossHop(t *testing.T) {
	// Install the same propagator the runtime would install at boot.
	// Idempotent — repeating this in a test is safe.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var observedTraceparent atomic.Value
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observedTraceparent.Store(r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusOK)
	}))
	defer core.Close()

	m, _, _, err := EphemeralMinter()
	if err != nil {
		t.Fatalf("EphemeralMinter: %v", err)
	}
	d, err := NewHTTPDispatcher(HTTPDispatcherOptions{CoreURL: core.URL, Minter: m})
	if err != nil {
		t.Fatalf("NewHTTPDispatcher: %v", err)
	}

	gw := gin.New()
	// Same shape as runtime: extract inbound traceparent into the
	// request context before the dispatcher's otelhttp transport
	// touches the outbound.
	gw.Use(func(c *gin.Context) {
		ctx := otel.GetTextMapPropagator().Extract(
			c.Request.Context(),
			propagation.HeaderCarrier(c.Request.Header),
		)
		c.Request = c.Request.WithContext(ctx)
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
			Principal: contract.Principal{ID: 1, Type: contract.PrincipalUser},
			RequestID: "req-trace",
		})
		c.Next()
	})
	gw.NoRoute(d.Handler())

	gws := httptest.NewServer(gw)
	defer gws.Close()

	// Synthetic W3C traceparent: version 00, fixed 32-char trace-id,
	// 16-char span-id, sampled flag.
	const wantTraceID = "0af7651916cd43dd8448eb211c80319c"
	const tp = "00-" + wantTraceID + "-b7ad6b7169203331-01"

	req, err := http.NewRequest(http.MethodGet, gws.URL+"/v1/anything", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("traceparent", tp)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	got, _ := observedTraceparent.Load().(string)
	if got == "" {
		t.Fatalf("stub core observed empty traceparent — header dropped on hop")
	}
	// Verify the trace-id matches. Format: 00-<traceid>-<spanid>-<flags>.
	parts := strings.Split(got, "-")
	if len(parts) < 3 {
		t.Fatalf("malformed traceparent at core: %q", got)
	}
	if parts[1] != wantTraceID {
		t.Fatalf("trace-id at core = %s, want %s (gateway → core hop broke trace continuity)", parts[1], wantTraceID)
	}
}
