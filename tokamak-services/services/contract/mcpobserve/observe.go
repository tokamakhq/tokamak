// Package mcpobserve records MCP operational metadata, never credentials,
// caller-supplied arguments, response content, or billing usage.
package mcpobserve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/trace"
)

type Recorder struct {
	service          string
	requests         *prometheus.CounterVec
	duration         *prometheus.HistogramVec
	inflight         *prometheus.GaugeVec
	protocol         *prometheus.CounterVec
	protocolDuration *prometheus.HistogramVec
}

var durationBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60}

func New(service string) *Recorder {
	return &Recorder{service: service,
		requests:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tokamak_mcp_http_requests_total", Help: "MCP HTTP requests at this service, including refusals."}, []string{"component", "operation", "method", "status", "outcome"}),
		duration:         prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "tokamak_mcp_http_duration_seconds", Help: "MCP HTTP duration at this service.", Buckets: durationBuckets}, []string{"component", "operation"}),
		inflight:         prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tokamak_mcp_http_inflight", Help: "MCP HTTP requests currently executing."}, []string{"component", "operation"}),
		protocol:         prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tokamak_mcp_protocol_calls_total", Help: "MCP messages processed by core, including rejected protocol messages."}, []string{"method", "tool", "outcome"}),
		protocolDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "tokamak_mcp_protocol_duration_seconds", Help: "MCP protocol execution duration.", Buckets: durationBuckets}, []string{"method", "tool"}),
	}
}

func (r *Recorder) Collectors() []prometheus.Collector {
	return []prometheus.Collector{r.requests, r.duration, r.inflight, r.protocol, r.protocolDuration}
}

type contextKey struct{}

// Access is request-local, synchronized because SDK dispatch may use a goroutine.
type Access struct {
	mu                                        sync.Mutex
	actorID, organizationID                   int64
	grantID, requestID, method, tool, outcome string
}

// Snapshot contains only the same normalized metadata emitted by access logs.
type Snapshot struct {
	ActorID, OrganizationID                   int64
	GrantID, RequestID, Method, Tool, Outcome string
}

func (a *Access) Snapshot() Snapshot {
	if a == nil {
		return Snapshot{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return Snapshot{a.actorID, a.organizationID, a.grantID, a.requestID, a.method, a.tool, a.outcome}
}

func FromContext(ctx context.Context) *Access {
	access, _ := ctx.Value(contextKey{}).(*Access)
	return access
}

func (a *Access) Identity(actorID, organizationID int64, grantID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.actorID, a.organizationID, a.grantID = actorID, organizationID, identifier(grantID)
}

func (a *Access) Protocol(method, tool, outcome string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.method, a.tool, a.outcome = Method(method), Tool(tool), Outcome(outcome)
}

func Operation(path string) string {
	path = strings.TrimPrefix(path, "/api")
	switch path {
	case "/v1/mcp":
		return "resource"
	case "/.well-known/oauth-authorization-server":
		return "discovery"
	case "/.well-known/oauth-protected-resource/v1/mcp":
		return "discovery"
	case "/auth/mcp/authorize":
		return "authorize"
	case "/auth/mcp/token":
		return "token"
	case "/auth/mcp/identity":
		return "identity"
	case "/auth/mcp/config":
		return "config"
	case "/auth/mcp/organization-settings":
		return "settings"
	case "/auth/mcp/connections":
		return "connections"
	case "/auth/mcp/register":
		return "register"
	}
	if strings.HasPrefix(path, "/auth/mcp/connections/") {
		return "revoke"
	}
	if strings.HasPrefix(path, "/auth/mcp/clients/") {
		return "client"
	}
	if strings.HasPrefix(path, "/auth/mcp/") {
		return "unknown"
	}
	return ""
}

func (r *Recorder) HTTP() gin.HandlerFunc {
	return func(c *gin.Context) {
		operation := Operation(c.Request.URL.Path)
		if operation == "" {
			c.Next()
			return
		}
		access := &Access{requestID: identifier(c.Writer.Header().Get("X-Request-ID"))}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), contextKey{}, access))
		requestContext := c.Request.Context()
		started := time.Now()
		r.inflight.WithLabelValues(r.service, operation).Inc()
		defer func() {
			failure := recover()
			status := c.Writer.Status()
			outcome := HTTPOutcome(status)
			if failure == http.ErrAbortHandler { //nolint:errorlint // recover() yields the exact http.ErrAbortHandler sentinel, as net/http itself compares it
				if requestContext.Err() != nil {
					status, outcome = 499, "cancelled"
				} else {
					status, outcome = 502, "error"
				}
			} else if failure != nil {
				status, outcome = 500, "panic"
			} else if requestContext.Err() != nil {
				status, outcome = 499, "cancelled"
			}
			elapsed := time.Since(started)
			r.inflight.WithLabelValues(r.service, operation).Dec()
			r.requests.WithLabelValues(r.service, operation, HTTPMethod(c.Request.Method), strconv.Itoa(status), outcome).Inc()
			r.duration.WithLabelValues(r.service, operation).Observe(elapsed.Seconds())
			event := log.Info().Str("service", r.service).Str("operation", operation).Str("http_method", HTTPMethod(c.Request.Method)).Int("http_status", status).Str("outcome", outcome).Dur("duration", elapsed)
			event.Str("request_id", access.requestID)
			span := trace.SpanContextFromContext(c.Request.Context())
			if span.IsValid() {
				event.Str("trace_id", span.TraceID().String())
			}
			access.mu.Lock()
			if access.actorID > 0 && access.organizationID > 0 {
				event.Int64("actor_id", access.actorID).Int64("organization_id", access.organizationID).Str("grant_id", access.grantID)
			}
			if access.method != "" {
				event.Str("mcp_method", access.method).Str("tool", access.tool).Str("protocol_outcome", access.outcome)
			}
			access.mu.Unlock()
			event.Msg("mcp_http_access")
			if failure != nil {
				panic(failure)
			}
		}()
		c.Next()
	}
}

func (r *Recorder) Protocol(ctx context.Context, method, tool, outcome string, elapsed time.Duration) {
	method, tool, outcome = Method(method), Tool(tool), Outcome(outcome)
	r.protocol.WithLabelValues(method, tool, outcome).Inc()
	r.protocolDuration.WithLabelValues(method, tool).Observe(elapsed.Seconds())
	if access := FromContext(ctx); access != nil {
		access.Protocol(method, tool, outcome)
	}
	event := log.Info().Str("service", r.service).Str("mcp_method", method).Str("tool", tool).Str("outcome", outcome).Dur("duration", elapsed)
	if access := FromContext(ctx); access != nil {
		access.mu.Lock()
		event.Str("request_id", access.requestID)
		if access.actorID > 0 && access.organizationID > 0 {
			event.Int64("actor_id", access.actorID).Int64("organization_id", access.organizationID).Str("grant_id", access.grantID)
		}
		access.mu.Unlock()
	}
	span := trace.SpanContextFromContext(ctx)
	if span.IsValid() {
		event.Str("trace_id", span.TraceID().String())
	}
	event.Msg("mcp_protocol_access")
}

func identifier(value string) string {
	if value == "" {
		return ""
	}
	if id, err := uuid.Parse(value); err == nil {
		return id.String()
	}
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:16])
}

func HTTPMethod(method string) string {
	switch method {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS":
		return method
	}
	return "other"
}

func HTTPOutcome(status int) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status == 401 || status == 403:
		return "denied"
	case status >= 500:
		return "error"
	case status >= 400:
		return "invalid"
	default:
		return "success"
	}
}

func Outcome(value string) string {
	switch value {
	case "success", "denied", "invalid", "not_found", "error", "cancelled", "timeout", "panic", "rate_limited":
		return value
	}
	return "error"
}

func Method(value string) string {
	switch value {
	case "initialize", "ping", "tools/list", "tools/call", "notifications/initialized", "notifications/cancelled":
		return value
	}
	return "unknown"
}

func Tool(value string) string {
	switch value {
	case "":
		return "none"
	case "tokamak_get_access", "tokamak_usage_summary", "tokamak_usage_series", "tokamak_usage_breakdown", "tokamak_usage_requests", "tokamak_usage_tools", "tokamak_insights_activity", "tokamak_insights_members", "tokamak_insights_sessions", "tokamak_insights_session", "tokamak_insights_digest":
		return value
	case "none":
		return "none"
	}
	return "unknown"
}
