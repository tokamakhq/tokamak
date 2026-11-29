package server

import (
	"context"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

type ctxKey int

const routeClassCtxKey ctxKey = iota

func withRouteClass(r *http.Request, class routeClass) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), routeClassCtxKey, class))
}

func routeClassFrom(ctx context.Context) routeClass {
	if v, ok := ctx.Value(routeClassCtxKey).(routeClass); ok {
		return v
	}
	return classControl
}

// newUpstreamTransport builds a pooled transport with a first-byte ceiling.
//
// ResponseHeaderTimeout is the right knob for this service and a context
// deadline is the wrong one: it bounds time-to-first-byte only, so a
// generation that streams for ten minutes is fine while a connected-but-
// silent upstream still fails. A context deadline would bound the whole
// exchange and cut SSE streams mid-flight.
func newUpstreamTransport(cfg Config, headerTimeout time.Duration) http.RoundTripper {
	dialer := &net.Dialer{
		Timeout:   cfg.UpstreamConnectTimeout,
		KeepAlive: 30 * time.Second,
	}
	return otelhttp.NewTransport(&http.Transport{
		DialContext:           dialer.DialContext,
		MaxIdleConns:          400,
		MaxIdleConnsPerHost:   200,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: headerTimeout,
	})
}

// classAwareTransport routes each request to the transport whose first-byte
// ceiling suits its traffic class.
//
// One global 5-minute ceiling was sized for the worst case — a large
// non-streaming generation — and then applied to everything. A control-plane
// read against a hung core therefore held its connection for five minutes
// before the caller learned anything, which is both a bad answer and, at
// volume, a way to exhaust the pool waiting on a service that is already
// gone. Splitting by class keeps the generous ceiling exactly where it is
// needed and gives every other route a timeout proportional to its work.
type classAwareTransport struct {
	byClass  map[routeClass]http.RoundTripper
	fallback http.RoundTripper
}

func newClassAwareTransport(cfg Config) *classAwareTransport {
	inference := newUpstreamTransport(cfg, cfg.TimeoutInference)
	control := newUpstreamTransport(cfg, cfg.TimeoutControl)
	return &classAwareTransport{
		byClass: map[routeClass]http.RoundTripper{
			classInference: inference,
			// OTLP ingest posts protobuf batches that core writes through
			// before answering; it shares the generous ceiling rather than
			// the control-plane one.
			classIngest: inference,
			classUpload: newUpstreamTransport(cfg, cfg.TimeoutInference),
			// Billing, control and public share one pool: same ceiling, same
			// traffic shape. Three identical transports would be three
			// connection pools competing for the same upstream.
			classBilling: control,
			classControl: control,
			classPublic:  control,
		},
		fallback: control,
	}
}

func (t *classAwareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt, ok := t.byClass[routeClassFrom(req.Context())]; ok {
		return rt.RoundTrip(req)
	}
	return t.fallback.RoundTrip(req)
}
