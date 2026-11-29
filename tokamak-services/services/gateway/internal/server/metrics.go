package server

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/contract/serviceruntime"
)

// Gateway-owned Prometheus series.
//
// Before this file the busiest component in the stack published only Go
// runtime, process and build-info collectors: no request count, no status
// breakdown, no latency, no authorization outcome. Every threshold in the
// rate limiter and the circuit breaker needs these numbers to be set
// honestly, which is why they land in the same change.
//
// Cardinality discipline: no series is labelled with a raw request path.
// `route` carries the MATCHED POLICY's pattern — one of the bounded set of
// entries in gatewayRoutePolicies — so the label space is the size of the
// policy table rather than the size of the internet.
var (
	metricRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_requests_total",
		Help: "Requests handled by the gateway, by method, route class, matched policy and status.",
	}, []string{"method", "class", "route", "status"})

	metricRequestDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_gateway_request_duration_seconds",
		Help:    "End-to-end gateway request duration.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
	}, []string{"class"})

	// The same duration split by how the request ended.
	// tokamak_gateway_request_duration_seconds is unchanged; this series lets
	// a latency panel exclude refusals, which in October 2026 were 98.7% of
	// inference traffic (one client looping on an unknown model) and made
	// the inference p50 a measure of how fast a 404 is.
	metricRequestOutcomeDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_gateway_request_outcome_duration_seconds",
		Help:    "End-to-end gateway request duration by route class and outcome: success (1xx-3xx), not_found (404), client_error (other 4xx), client_closed (499), server_error (5xx).",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
	}, []string{"class", "outcome"})

	metricUpstreamDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_gateway_upstream_duration_seconds",
		Help:    "Time spent awaiting an upstream service, separable from gateway overhead.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300},
	}, []string{"service"})

	metricUpstreamErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_upstream_errors_total",
		Help: "Upstream failures by service and classified reason.",
	}, []string{"service", "reason"})

	metricInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_gateway_inflight_requests",
		Help: "Requests currently in flight, by route class.",
	}, []string{"class"})

	metricIdentityDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "tokamak_gateway_identity_duration_seconds",
		Help:    "Duration of the auth identity resolution hop.",
		Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 3},
	})

	// The four outcomes are the distinction the identity code already draws
	// with care and reported nowhere: "auth rejected this credential" is the
	// caller's problem, "auth could not answer" is ours, and paging on the
	// sum of the two wakes the wrong person.
	metricIdentityResults = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_identity_results_total",
		Help: "Identity resolution outcomes: ok, rejected, unavailable, mirrored.",
	}, []string{"result"})

	metricAuthzDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_authz_decisions_total",
		Help: "Authorization outcomes by decision, permission and scope kind.",
	}, []string{"decision", "permission", "scope_kind"})

	metricKeyClassRefusals = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_key_class_refusals_total",
		Help: "API key refusals by the route class gate, by machine-readable code.",
	}, []string{"code"})

	metricDelegationMints = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_delegation_mints_total",
		Help: "Delegation JWT mints by audience and result.",
	}, []string{"audience", "result"})

	metricRateLimitEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_ratelimit_events_total",
		Help: "Rate limit outcomes by dimension. 'would_block' is observe mode.",
	}, []string{"dimension", "outcome"})

	metricRateLimitSaturated = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_gateway_ratelimit_saturated_total",
		Help: "Requests admitted without accounting because the bucket map was full.",
	})

	metricBreakerState = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_gateway_breaker_state",
		Help: "Circuit breaker state per upstream: 0 closed, 1 half-open, 2 open.",
	}, []string{"service"})

	metricRetries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_upstream_retries_total",
		Help: "Upstream retry attempts by service and outcome.",
	}, []string{"service", "outcome"})

	metricBodyRejections = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_body_rejections_total",
		Help: "Requests refused for exceeding the class body limit.",
	}, []string{"class"})

	metricShed = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_shed_total",
		Help: "Requests shed by the concurrency ceiling.",
	}, []string{"class"})

	metricUnmatchedRoutes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_gateway_unmatched_routes_total",
		Help: "Requests whose path matched no entry in the gateway policy table.",
	})

	metricEphemeralKey = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_gateway_ephemeral_signing_key",
		Help: "1 when the delegation signing key was generated at boot rather than supplied.",
	})

	// Who ended a proxied response early. The request
	// series already file these as 499 or 502; this names the cause directly,
	// so a cluster of client_gone at one duration (the edge's timeout) reads
	// off a dashboard without reconstructing it from status codes.
	metricStreamAbort = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_gateway_stream_abort_total",
		Help: "Proxied responses cut mid-body, by cause: client_gone (the caller hung up) or upstream_reset (the upstream truncated a response the caller was still reading).",
	}, []string{"cause"})
)

// Stream abort causes; the only two values tokamak_gateway_stream_abort_total
// carries.
const (
	streamAbortClientGone    = "client_gone"
	streamAbortUpstreamReset = "upstream_reset"
)

func init() {
	// Both series exist from boot, so "no aborts" reads as 0 rather than as a
	// missing series.
	metricStreamAbort.WithLabelValues(streamAbortClientGone)
	metricStreamAbort.WithLabelValues(streamAbortUpstreamReset)
}

// clientWentAway reports whether the caller's connection is already gone.
//
// net/http cancels a request's context when the peer disconnects, so this is
// the only signal available once a mid-stream failure has been flattened into
// a panic value. A nil request is treated as "still there" so an unattributed
// failure is counted as a server fault rather than quietly written off.
func clientWentAway(r *http.Request) bool {
	if r == nil {
		return false
	}
	ctx := r.Context()
	if ctx == nil {
		return false
	}
	return ctx.Err() != nil
}

// statusClientClosedRequest is nginx's 499: the caller went away before the
// response completed. Not a standard code, but the conventional one, and it
// keeps abandoned streams out of both the success and the 5xx series.
const statusClientClosedRequest = 499

// markClientClosed records 499 on the writer without emitting anything.
//
// gin's ResponseWriter.WriteHeader only REMEMBERS the code until the first
// write, so on a connection the caller already dropped this is pure
// bookkeeping: it changes what observeRequests reports and nothing the caller
// could have seen either way. Without it the writer keeps its default 200 and
// an abandoned request is counted as a served one.
func markClientClosed(w http.ResponseWriter) {
	if w == nil {
		return
	}
	w.WriteHeader(statusClientClosedRequest)
}

// registerMetrics adds the gateway collectors to the scraped registry.
// serviceruntime.RegisterMetrics tolerates duplicate registration, so a
// test that builds two routers in one process does not panic.
func registerMetrics() {
	serviceruntime.RegisterMetrics(
		metricRequests, metricRequestDuration, metricRequestOutcomeDuration, metricUpstreamDuration,
		metricUpstreamErrors, metricInflight, metricIdentityDuration,
		metricIdentityResults, metricAuthzDecisions, metricKeyClassRefusals,
		metricDelegationMints, metricRateLimitEvents, metricRateLimitSaturated,
		metricBreakerState, metricRetries, metricBodyRejections, metricShed,
		metricUnmatchedRoutes, metricEphemeralKey, metricStreamAbort,
	)
}

// observeRequests is the RED middleware. It records the matched policy
// rather than the path, and splits gateway overhead from upstream time by
// subtracting the upstream duration recorded on the context.
func observeRequests() gin.HandlerFunc {
	return func(c *gin.Context) {
		class := string(classForContext(c))
		route := routeLabelForContext(c)

		metricInflight.WithLabelValues(class).Inc()
		start := time.Now()

		// Deferred, because gin's Recovery middleware sits OUTSIDE this one:
		// a panic in a downstream handler unwinds past here before Recovery
		// catches it, so anything written after c.Next() simply never runs.
		// The in-flight gauge would then be permanently incremented — it only
		// ever goes up — and the recovered 500 would be missing from the
		// request and duration series entirely.
		defer func() {
			status := c.Writer.Status()
			// Gin's Recovery sits OUTSIDE this middleware, so on a panic we
			// unwind FIRST and the writer still reports its default 200 — the
			// 500 the client actually receives is written later. Recording
			// the observed status would file every recovered panic as a
			// success and quietly flatten the error rate an alert watches.
			// Re-panic so Recovery still does its job.
			if r := recover(); r != nil {
				status = http.StatusInternalServerError
				// ReverseProxy panics with http.ErrAbortHandler whenever the
				// response-body copy fails mid-stream — and that covers two
				// opposite faults with one value: the CLIENT hung up on an
				// abandoned generation, or the UPSTREAM reset the connection
				// and truncated a response the client was still reading.
				//
				// The panic value cannot tell them apart; the request context
				// can. net/http cancels it when the peer goes away, so a live
				// context at this point means the client is still there and
				// the truncation was the upstream's. Mapping both to 499
				// filed every upstream reset as ordinary client behaviour and
				// hid it from the error rate an alert watches — the exact
				// blind spot 499 was introduced to remove, pointed the other
				// way.
				if err, isErr := r.(error); isErr && errors.Is(err, http.ErrAbortHandler) {
					if clientWentAway(c.Request) {
						status = statusClientClosedRequest
						metricStreamAbort.WithLabelValues(streamAbortClientGone).Inc()
					} else {
						status = http.StatusBadGateway
						metricStreamAbort.WithLabelValues(streamAbortUpstreamReset).Inc()
					}
				}
				metricInflight.WithLabelValues(class).Dec()
				metricRequests.WithLabelValues(
					normalizeMethod(c.Request.Method), class, route, strconv.Itoa(status),
				).Inc()
				elapsed := time.Since(start).Seconds()
				metricRequestDuration.WithLabelValues(class).Observe(elapsed)
				metricRequestOutcomeDuration.WithLabelValues(class, requestOutcome(status)).Observe(elapsed)
				panic(r)
			}
			metricInflight.WithLabelValues(class).Dec()
			metricRequests.WithLabelValues(
				normalizeMethod(c.Request.Method), class, route, strconv.Itoa(status),
			).Inc()
			elapsed := time.Since(start).Seconds()
			metricRequestDuration.WithLabelValues(class).Observe(elapsed)
			metricRequestOutcomeDuration.WithLabelValues(class, requestOutcome(status)).Observe(elapsed)
		}()

		c.Next()
	}
}

// requestOutcome folds a status onto the bounded outcome label.
func requestOutcome(status int) string {
	switch {
	case status == http.StatusNotFound:
		return "not_found"
	case status == statusClientClosedRequest:
		return "client_closed"
	case status >= 500:
		return "server_error"
	case status >= 400:
		return "client_error"
	default:
		return "success"
	}
}

// routeLabelForContext returns the memoized policy-pattern label.
func routeLabelForContext(c *gin.Context) string {
	if v, ok := c.Get(routeLabelKey); ok {
		if label, ok := v.(string); ok {
			return label
		}
	}
	label := matchedRouteLabel(c.Request.Method, c.Request.URL.Path)
	c.Set(routeLabelKey, label)
	return label
}

// matchedRouteLabel returns the policy pattern a request matched, or
// "unmatched". Never the request's own path.
func matchedRouteLabel(method, path string) string {
	policy, ok := matchRoutePolicy(method, coreAuthorizationPathFor(path))
	if !ok {
		return "unmatched"
	}
	if policy.ExactPath != "" {
		return policy.ExactPath
	}
	return policy.PathPrefix
}
