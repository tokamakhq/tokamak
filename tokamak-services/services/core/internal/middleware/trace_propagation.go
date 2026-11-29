// Trace propagation — Plan §4.1 (Phase 4).
//
// Extracts the W3C traceparent / tracestate / baggage headers from an
// inbound request into the gin request's Context() so the
// HTTPDispatcher's otelhttp.NewTransport can inject them onto the
// outbound hop. The gateway → core span chain stays continuous
// regardless of whether a real OTel SDK is configured.
package middlewares

import (
	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

// ExtractTraceparent reads the W3C trace-context (traceparent +
// tracestate) and baggage headers from the inbound request and pulls
// them into the request's Context(). Cheap (header read + context
// copy); safe to mount unconditionally. Requests without a traceparent
// fall through with an empty span context.
//
// The global propagator is initialized once at boot in
// internal/bootstrap/runtime/otel.go to the W3C composite
// (TraceContext + Baggage). Without a real OTel SDK installed the
// propagator still works — the trace-id flows across the gateway →
// core hop unchanged because httputil.ReverseProxy + otelhttp.Inject
// preserve the inbound trace-id when no new span is started.
func ExtractTraceparent() gin.HandlerFunc {
	propagator := otel.GetTextMapPropagator()
	return func(c *gin.Context) {
		ctx := propagator.Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}
