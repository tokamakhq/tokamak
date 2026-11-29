package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// errBreakerOpen is returned instead of dialling when an upstream's circuit
// is open. It reaches the proxy's ErrorHandler, which maps it to 503 with a
// Retry-After rather than the flat 502 every failure used to become.
var errBreakerOpen = errors.New("upstream circuit open")

type breakerState int32

const (
	breakerClosed breakerState = iota
	breakerHalfOpen
	breakerOpen
)

// circuitBreaker fails fast while an upstream is known bad.
//
// Without one, a dead core turns every inbound request into a connection
// attempt that occupies a goroutine until its timeout — so the gateway
// converts an upstream outage into its own resource exhaustion, and
// recovers slowly afterwards because the backlog dials all at once.
//
// The window resets rather than sliding continuously: an error RATIO is
// only meaningful over a bounded sample, and MinRequests keeps a window
// with two calls in it from tripping on one failure.
type circuitBreaker struct {
	service string
	ratio   float64
	minReqs int
	openFor time.Duration
	now     func() time.Time

	mu          sync.Mutex
	state       breakerState
	failures    int
	total       int
	windowStart time.Time
	openedAt    time.Time
	// probing marks that a half-open trial request is already in flight.
	// Without it every concurrent caller took the default branch and was
	// admitted, so recovery threw the whole backlog at an upstream that had
	// just proved it was unwell — the opposite of what half-open is for.
	probing bool
	// probeSeq identifies the CURRENT half-open trial. allow hands it to the
	// one request it admits as the probe, and record/abandon act on the
	// half-open state only for the holder of that number.
	//
	// Without the identity check, `record` asked only whether the breaker is
	// half-open NOW. A long request admitted while the breaker was still
	// closed — a streaming generation outlives an openFor window easily —
	// finishes during someone else's trial and decides it: its success closes
	// the circuit and releases the whole backlog onto an upstream the real
	// probe has not answered for yet, and its failure re-opens a circuit that
	// was recovering. The verdict of a request that started before the outage
	// says nothing about the upstream's health after it, so it is discarded
	// rather than misapplied.
	probeSeq uint64
}

// probePermit identifies the half-open trial a request was admitted as.
// noProbe is what every ordinary (closed-state) admission carries.
type probePermit uint64

const noProbe probePermit = 0

func newCircuitBreaker(service string, cfg Config) *circuitBreaker {
	b := &circuitBreaker{
		service: service,
		ratio:   cfg.BreakerErrorRatio,
		minReqs: cfg.BreakerMinRequests,
		openFor: cfg.BreakerOpenFor,
		now:     time.Now,
	}
	b.windowStart = b.now()
	metricBreakerState.WithLabelValues(service).Set(float64(breakerClosed))
	return b
}

// allow reports whether a request may be attempted, and — when it is the
// half-open trial — the permit that entitles it to decide the outcome.
func (b *circuitBreaker) allow() (bool, probePermit) {
	if b == nil {
		return true, noProbe
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()

	switch b.state {
	case breakerOpen:
		if now.Sub(b.openedAt) < b.openFor {
			return false, noProbe
		}
		// Probe with a single request; a success closes, a failure re-opens.
		b.setStateLocked(breakerHalfOpen, now)
		return true, b.beginProbeLocked()
	case breakerHalfOpen:
		if b.probing {
			return false, noProbe
		}
		return true, b.beginProbeLocked()
	default:
		return true, noProbe
	}
}

// beginProbeLocked takes the single trial slot and mints its permit.
func (b *circuitBreaker) beginProbeLocked() probePermit {
	b.probing = true
	b.probeSeq++
	return probePermit(b.probeSeq)
}

// isProbeLocked reports whether permit belongs to the trial in flight now.
func (b *circuitBreaker) isProbeLocked(permit probePermit) bool {
	return permit != noProbe && b.state == breakerHalfOpen &&
		b.probing && uint64(permit) == b.probeSeq
}

// abandon releases a half-open probe slot without recording a verdict, for
// an attempt that produced no evidence about the upstream.
func (b *circuitBreaker) abandon(permit probePermit) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.isProbeLocked(permit) {
		b.probing = false
	}
}

func (b *circuitBreaker) record(success bool, permit probePermit) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()

	if b.state == breakerHalfOpen {
		// Only the request holding the current permit may decide the trial.
		// Anything else finishing now started in a different state and has
		// nothing to say about this one.
		if !b.isProbeLocked(permit) {
			return
		}
		b.probing = false
		if success {
			b.setStateLocked(breakerClosed, now)
		} else {
			b.setStateLocked(breakerOpen, now)
		}
		return
	}
	// A stale probe verdict arriving after the trial already concluded must
	// not be folded into the fresh window either.
	if permit != noProbe && uint64(permit) != b.probeSeq {
		return
	}

	if now.Sub(b.windowStart) >= b.openFor {
		b.windowStart = now
		b.failures, b.total = 0, 0
	}
	b.total++
	if !success {
		b.failures++
	}
	if b.total >= b.minReqs && float64(b.failures)/float64(b.total) >= b.ratio {
		b.setStateLocked(breakerOpen, now)
	}
}

func (b *circuitBreaker) setStateLocked(s breakerState, now time.Time) {
	if b.state == s {
		return
	}
	b.state = s
	b.failures, b.total = 0, 0
	b.windowStart = now
	if s != breakerHalfOpen {
		b.probing = false
	}
	if s == breakerOpen {
		b.openedAt = now
		log.Warn().Str("service", b.service).Msg("gateway circuit breaker opened")
	}
	if s == breakerClosed {
		log.Info().Str("service", b.service).Msg("gateway circuit breaker closed")
	}
	metricBreakerState.WithLabelValues(b.service).Set(float64(s))
}

// resilientTransport adds retry, circuit breaking, upstream timing and
// error classification around a base RoundTripper.
//
// Retries are confined to methods that are idempotent BY DEFINITION —
// GET, HEAD, OPTIONS — and to transport-stage failures, never to an HTTP
// status. That confinement is not conservatism: a retried POST to an
// inference dialect is a second generation, a second provider charge and a
// second settlement, and no amount of latency improvement is worth
// double-billing a customer for one request.
type resilientTransport struct {
	base     http.RoundTripper
	service  string
	breaker  *circuitBreaker
	retryMax int
	backoff  time.Duration
}

func newResilientTransport(base http.RoundTripper, service string, cfg Config) *resilientTransport {
	t := &resilientTransport{
		base:     base,
		service:  service,
		retryMax: cfg.RetryMax,
		backoff:  cfg.RetryBackoffBase,
	}
	if !cfg.DisableBreaker {
		t.breaker = newCircuitBreaker(service, cfg)
	}
	return t
}

func (t *resilientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	allowed, permit := t.breaker.allow()
	if !allowed {
		metricUpstreamErrors.WithLabelValues(t.service, "breaker_open").Inc()
		return nil, errBreakerOpen
	}

	attempts := 1
	if t.retryMax > 0 && isRetryableMethod(req.Method) {
		attempts = t.retryMax + 1
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			if !t.prepareRetry(req, attempt) {
				break
			}
		}

		start := time.Now()
		resp, err := t.base.RoundTrip(req)
		metricUpstreamDuration.WithLabelValues(t.service).Observe(time.Since(start).Seconds())

		if err == nil {
			// A reachable upstream is not a healthy one. The breaker used to
			// see only TRANSPORT failures, so a core answering 503 to
			// everything kept the circuit closed forever — and worse, a
			// half-open probe that came back 503 counted as a success and
			// released the whole backlog onto it. The response is returned
			// untouched either way; all that changes is what the breaker
			// learns from it.
			t.breaker.record(!isUnhealthyUpstreamStatus(resp.StatusCode), permit)
			if isUnhealthyUpstreamStatus(resp.StatusCode) {
				metricUpstreamErrors.WithLabelValues(t.service, "status_"+strconv.Itoa(resp.StatusCode)).Inc()
			}
			if attempt > 0 {
				metricRetries.WithLabelValues(t.service, "succeeded").Inc()
			}
			return resp, nil
		}

		lastErr = err
		reason := classifyUpstreamError(err)

		// Classify BEFORE counting. A body that outgrew its ceiling, or a
		// caller that hung up, is not an upstream failure — counting it in
		// upstream_errors inflates the series an alert watches with traffic
		// the upstream never saw. The oversized case belongs in the body
		// rejection counter, alongside the eager Content-Length path, so both
		// refusals appear in one place.
		if isCallerFault(reason) {
			if reason == "body_too_large" {
				metricBodyRejections.WithLabelValues(string(routeClassFrom(req.Context()))).Inc()
			}
			t.breaker.abandon(permit)
			return nil, err
		}
		metricUpstreamErrors.WithLabelValues(t.service, reason).Inc()

		// Some failures say nothing about the upstream's health, and must
		// not move the breaker:
		//
		//   canceled       — the CALLER hung up. A burst of abandoned
		//                    streaming requests would otherwise trip the
		//                    circuit for everyone else.
		//   body_too_large — the GATEWAY's own body ceiling rejected the
		//                    request. The upstream never saw it. Counting it
		//                    hands any client a trivial denial of service:
		//                    twenty oversized bodies meet the default floor
		//                    and ratio, the core circuit opens, and every
		//                    other tenant starts getting 503 — while each
		//                    offending request is itself correctly answered
		//                    413.
		//
		// Both must ABANDON rather than simply return. When the attempt is
		// the half-open probe, allow() has already taken the single probe
		// slot; returning without telling the breaker anything leaves it held
		// forever and no further probe is ever admitted.
		t.breaker.record(false, permit)
		// A retry is a fresh admission: it needs its own verdict on the
		// breaker's state and, if it becomes the trial, its own permit.
		if allowed, permit = t.breaker.allow(); !allowed {
			break
		}
	}
	if attempts > 1 && lastErr != nil {
		metricRetries.WithLabelValues(t.service, "exhausted").Inc()
	}
	return nil, lastErr
}

// isUnhealthyUpstreamStatus reports whether a response status is evidence
// about the SERVICE rather than about one request.
//
// 502, 503 and 504 are the upstream saying it could not serve — its own
// dependency failed, it is shedding, or it timed out — which is exactly the
// condition the breaker exists to stop hammering.
//
// 500 is deliberately excluded. Core returns it for application faults that
// belong to a single endpoint or a single malformed input, and one buggy
// handler must not open the circuit for every other tenant: that is the same
// shape as the body-limit defect, where a client could trip the breaker for
// everyone by sending oversized requests. A genuinely broken upstream
// reaches 502/503/504 through its own health machinery.
//
// Nothing here retries. Retries stay transport-only, because a retried POST
// to an inference dialect is a second generation and a second charge.
func isUnhealthyUpstreamStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// prepareRetry rewinds the body and waits out the backoff. It returns false
// when the attempt cannot be replayed safely.
func (t *resilientTransport) prepareRetry(req *http.Request, attempt int) bool {
	// http.NoBody is a non-nil ReadCloser that yields nothing, and it is what
	// a bodiless GET actually carries — so a plain `req.Body != nil` check
	// treats every retryable request as unreplayable and silently disables
	// retries entirely.
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0 {
		if req.GetBody == nil {
			return false
		}
		body, err := req.GetBody()
		if err != nil {
			return false
		}
		req.Body = body
	}
	// Exponential backoff, bounded by whatever deadline the caller set: a
	// retry that sleeps past the client's own timeout helps nobody.
	delay := t.backoff << (attempt - 1)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-req.Context().Done():
		return false
	case <-timer.C:
		metricRetries.WithLabelValues(t.service, "attempted").Inc()
		return true
	}
}

// isCallerFault reports whether a failure is attributable to the caller or
// to the gateway's own admission rules rather than to the upstream.
func isCallerFault(reason string) bool {
	switch reason {
	case "canceled", "body_too_large", "body_deadline":
		return true
	default:
		return false
	}
}

// classifyUpstreamError reduces a transport error to a bounded metric label
// and, via upstreamErrorStatus, to an HTTP status that tells the caller
// something true about whose problem it is.
func classifyUpstreamError(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, errBreakerOpen):
		return "breaker_open"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	// A body that outgrew its ceiling fails when the TRANSPORT reads it, not
	// in the middleware that installed the limit — the middleware can only
	// refuse eagerly on a declared Content-Length. Classifying that as a
	// generic upstream fault reported the same oversized request as 502 when
	// it was chunked and 413 when it declared its length.
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		return "body_too_large"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "connect_refused"
	case strings.Contains(msg, "timeout awaiting response headers"):
		return "header_timeout"
	case strings.Contains(msg, "connection reset"):
		return "connection_reset"
	default:
		var operation *net.OpError
		if errors.As(err, &operation) && operation.Op == "dial" {
			return "connect_error"
		}
		return "other"
	}
}

// upstreamErrorStatus maps a classified failure to the status the caller
// gets. The distinction that matters: 503 means "come back", 504 means "we
// waited and it never answered", 502 means "it answered wrongly". Before
// this, every one of them was 502 — which tells a client to give up on a
// condition that clears itself in ten seconds.
func upstreamErrorStatus(reason string) (int, string) {
	switch reason {
	case "body_too_large":
		return http.StatusRequestEntityTooLarge, "request body too large"
	case "body_deadline":
		return http.StatusRequestTimeout, "timed out reading the request body"
	case "breaker_open":
		return http.StatusServiceUnavailable, "upstream temporarily unavailable"
	case "connect_refused", "connect_error", "dns", "connection_reset":
		return http.StatusServiceUnavailable, "upstream unavailable"
	case "timeout", "header_timeout":
		return http.StatusGatewayTimeout, "upstream timed out"
	default:
		return http.StatusBadGateway, "bad gateway"
	}
}
