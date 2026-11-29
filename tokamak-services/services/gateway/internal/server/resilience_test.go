package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// roundTripErr performs the round trip and closes any response body: the
// callers only assert on the error.
func roundTripErr(tr http.RoundTripper, req *http.Request) error {
	resp, err := tr.RoundTrip(req)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return err
}

type stubRoundTripper struct {
	calls atomic.Int32
	fn    func(req *http.Request, call int) (*http.Response, error)
}

func (s *stubRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	n := int(s.calls.Add(1))
	return s.fn(req, n)
}

func okResponse() *http.Response {
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader("ok")),
		Header:     http.Header{},
	}
}

func testResilientCfg() Config {
	return Config{
		RetryMax:           2,
		RetryBackoffBase:   time.Microsecond,
		BreakerMinRequests: 3,
		BreakerErrorRatio:  0.5,
		BreakerOpenFor:     50 * time.Millisecond,
	}.normalize()
}

func TestResilientTransport_RetriesIdempotentMethod(t *testing.T) {
	stub := &stubRoundTripper{fn: func(_ *http.Request, call int) (*http.Response, error) {
		if call < 3 {
			return nil, errors.New("connection refused")
		}
		return okResponse(), nil
	}}
	tr := newResilientTransport(stub, "core", testResilientCfg())

	req := httptest.NewRequest(http.MethodGet, "http://core/v1/models", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	defer resp.Body.Close()
	if got := stub.calls.Load(); got != 3 {
		t.Fatalf("expected 3 attempts, got %d", got)
	}
}

// The rule that must never regress: a retried inference POST is a second
// generation, a second provider charge and a second settlement.
func TestResilientTransport_NeverRetriesPost(t *testing.T) {
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return nil, errors.New("connection refused")
	}}
	tr := newResilientTransport(stub, "core", testResilientCfg())

	req := httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", strings.NewReader("{}"))
	if err := roundTripErr(tr, req); err == nil {
		t.Fatal("expected the error to surface")
	}
	if got := stub.calls.Load(); got != 1 {
		t.Fatalf("a POST must be attempted exactly once, got %d attempts", got)
	}
}

func TestResilientTransport_DoesNotRetrySuccess(t *testing.T) {
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return okResponse(), nil
	}}
	tr := newResilientTransport(stub, "core", testResilientCfg())
	resp, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, "http://core/v1/models", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := stub.calls.Load(); got != 1 {
		t.Fatalf("got %d attempts", got)
	}
}

// A client hanging up is not an upstream fault; counting it would let a
// burst of cancellations trip the circuit for everybody else.
func TestResilientTransport_ClientCancellationDoesNotTripBreaker(t *testing.T) {
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return nil, context.Canceled
	}}
	cfg := testResilientCfg()
	cfg.BreakerMinRequests = 1
	tr := newResilientTransport(stub, "core", cfg)

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://core/v1/messages", nil)
		if err := roundTripErr(tr, req); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	}
	if !admits(tr.breaker) {
		t.Fatal("client cancellations must not open the circuit")
	}
}

// admits asks whether the breaker would admit a request and discards any
// probe permit. Tests that must DECIDE a half-open trial call allow directly
// and keep the permit — that is the point of the permit.
func admits(b *circuitBreaker) bool {
	ok, _ := b.allow()
	return ok
}

func TestCircuitBreaker_OpensThenRecovers(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 4, openFor: 10 * time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now

	for i := 0; i < 4; i++ {
		if !admits(b) {
			t.Fatalf("breaker opened too early at %d", i)
		}
		b.record(false, noProbe)
	}
	if admits(b) {
		t.Fatal("breaker should be open after sustained failures")
	}

	// Still inside the open window.
	now = now.Add(5 * time.Second)
	if admits(b) {
		t.Fatal("breaker must stay open for the configured duration")
	}

	// Past the window: one probe is admitted, and a success closes it.
	now = now.Add(6 * time.Second)
	ok, permit := b.allow()
	if !ok {
		t.Fatal("breaker should admit a half-open probe")
	}
	b.record(true, permit)
	if !admits(b) {
		t.Fatal("a successful probe must close the breaker")
	}
}

func TestCircuitBreaker_FailedProbeReopens(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 2, openFor: time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	b.record(false, noProbe)
	b.record(false, noProbe)
	if admits(b) {
		t.Fatal("expected open")
	}
	now = now.Add(2 * time.Second)
	ok, permit := b.allow()
	if !ok {
		t.Fatal("expected half-open probe")
	}
	b.record(false, permit)
	if admits(b) {
		t.Fatal("a failed probe must re-open the breaker")
	}
}

func TestCircuitBreaker_SustainedFailureRatioOpens(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 4, openFor: 10 * time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	// 80% failures. Asserted explicitly so the ratio direction cannot
	// silently flip: a breaker wired to the success rate would stay closed
	// here and never protect anything.
	for i := 0; i < 50; i++ {
		b.record(i%5 == 0, noProbe)
	}
	if admits(b) {
		t.Fatal("80% failures must open the breaker")
	}
}

func TestCircuitBreaker_HealthyTrafficStaysClosed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 4, openFor: 10 * time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	for i := 0; i < 50; i++ {
		b.record(i%10 != 0, noProbe) // 10% failures
	}
	if !admits(b) {
		t.Fatal("a 10% error rate must not open a breaker configured at 50%")
	}
}

func TestClassifyUpstreamError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"breaker", errBreakerOpen, "breaker_open"},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", context.DeadlineExceeded, "timeout"},
		{"dns", &net.DNSError{Err: "no such host"}, "dns"},
		{"refused", errors.New("dial tcp: connection refused"), "connect_refused"},
		{"header", errors.New("timeout awaiting response headers"), "header_timeout"},
		{"reset", errors.New("read: connection reset by peer"), "connection_reset"},
		{"other", errors.New("something else"), "other"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyUpstreamError(c.err); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

// Every transport failure used to become a flat 502, which tells a client
// to give up on a condition that clears itself in seconds.
func TestUpstreamErrorStatus(t *testing.T) {
	cases := map[string]int{
		"breaker_open":     http.StatusServiceUnavailable,
		"connect_refused":  http.StatusServiceUnavailable,
		"dns":              http.StatusServiceUnavailable,
		"connection_reset": http.StatusServiceUnavailable,
		"timeout":          http.StatusGatewayTimeout,
		"header_timeout":   http.StatusGatewayTimeout,
		"other":            http.StatusBadGateway,
	}
	for reason, want := range cases {
		if got, _ := upstreamErrorStatus(reason); got != want {
			t.Fatalf("%s: got %d want %d", reason, got, want)
		}
	}
}

func TestConcurrencyLimiter_ShedsAtCapacity(t *testing.T) {
	l := newConcurrencyLimiter(Config{MaxInflight: 2})
	r1, ok := l.acquire(classControl)
	if !ok {
		t.Fatal("first acquire failed")
	}
	_, ok = l.acquire(classControl)
	if !ok {
		t.Fatal("second acquire failed")
	}
	if _, ok := l.acquire(classControl); ok {
		t.Fatal("third acquire should be shed")
	}
	r1()
	if _, ok := l.acquire(classControl); !ok {
		t.Fatal("a released slot must be reusable")
	}
}

// Inference holds connections for minutes; its own pool is what stops a
// burst of generations from starving the control plane.
func TestConcurrencyLimiter_InferenceSubPool(t *testing.T) {
	l := newConcurrencyLimiter(Config{MaxInflight: 10, MaxInflightInference: 1})
	if _, ok := l.acquire(classInference); !ok {
		t.Fatal("first inference acquire failed")
	}
	if _, ok := l.acquire(classInference); ok {
		t.Fatal("inference pool of 1 must shed the second")
	}
	if _, ok := l.acquire(classControl); !ok {
		t.Fatal("control traffic must still be admitted while inference is full")
	}
}

// A shed inference request must not leak a global slot.
func TestConcurrencyLimiter_ShedInferenceReleasesGlobalSlot(t *testing.T) {
	l := newConcurrencyLimiter(Config{MaxInflight: 2, MaxInflightInference: 1})
	release, _ := l.acquire(classInference)
	if _, ok := l.acquire(classInference); ok {
		t.Fatal("expected shed")
	}
	release()
	if got := l.inFlightGlobal.Load(); got != 0 {
		t.Fatalf("global in-flight leaked: %d", got)
	}
}

func TestLimitConcurrency_Returns503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(limitConcurrency(newConcurrencyLimiter(Config{MaxInflight: -1})))
	r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })

	// MaxInflight -1 behaves as "no limit"; assert the shed path directly.
	l := newConcurrencyLimiter(Config{MaxInflight: 1})
	if _, ok := l.acquire(classControl); !ok {
		t.Fatal("setup")
	}
	r2 := gin.New()
	r2.Use(limitConcurrency(l))
	r2.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
	w := httptest.NewRecorder()
	r2.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d want 503", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("shed response must carry Retry-After")
	}
}

// Half-open means ONE trial request. Admitting every concurrent caller
// throws the whole backlog at an upstream that just proved it was unwell.
func TestCircuitBreaker_HalfOpenAdmitsOneProbe(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 2, openFor: time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	b.record(false, noProbe)
	b.record(false, noProbe)
	if admits(b) {
		t.Fatal("expected open")
	}

	now = now.Add(2 * time.Second)
	ok, permit := b.allow()
	if !ok {
		t.Fatal("first caller past the open window should get the probe")
	}
	for i := 0; i < 5; i++ {
		if admits(b) {
			t.Fatal("a second concurrent caller must not also be admitted while a probe is in flight")
		}
	}
	b.record(true, permit)
	if !admits(b) {
		t.Fatal("a successful probe must close the breaker")
	}
}

// A failed probe re-opens and must not leave the probe slot taken, or the
// breaker can never retry.
func TestCircuitBreaker_FailedProbeReleasesSlot(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 2, openFor: time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	b.record(false, noProbe)
	b.record(false, noProbe)
	now = now.Add(2 * time.Second)
	ok, permit := b.allow()
	if !ok {
		t.Fatal("expected a probe")
	}
	b.record(false, permit) // probe failed -> re-open
	now = now.Add(2 * time.Second)
	if !admits(b) {
		t.Fatal("the breaker must be able to probe again after the next open window")
	}
}

// An oversized chunked body fails when the TRANSPORT reads it, so it has to
// be classified as 413 — not as a generic upstream fault, which reported the
// same request as 502 when chunked and 413 when it declared its length.
func TestClassifyUpstreamError_MaxBytes(t *testing.T) {
	err := fmt.Errorf("reading body: %w", &http.MaxBytesError{Limit: 1024})
	if got := classifyUpstreamError(err); got != "body_too_large" {
		t.Fatalf("got %q want body_too_large", got)
	}
	status, _ := upstreamErrorStatus("body_too_large")
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d want 413", status)
	}
}

// A cancelled probe holds the single half-open slot unless it is explicitly
// abandoned — and a held slot means the breaker never probes again, so every
// later request is refused by a circuit that can no longer recover.
func TestResilientTransport_CancelledProbeReleasesTheSlot(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cfg := testResilientCfg()
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return nil, context.Canceled
	}}
	tr := newResilientTransport(stub, "core", cfg)
	tr.breaker.now = func() time.Time { return now }
	tr.breaker.windowStart = now

	// Drive it open.
	tr.breaker.record(false, noProbe)
	tr.breaker.record(false, noProbe)
	tr.breaker.record(false, noProbe)
	tr.breaker.record(false, noProbe)
	if admits(tr.breaker) {
		t.Fatal("expected the breaker to be open")
	}

	// Past the window the probe is admitted, then the client hangs up.
	now = now.Add(cfg.BreakerOpenFor + time.Second)
	req := httptest.NewRequest(http.MethodPost, "http://core/v1/messages", nil)
	if err := roundTripErr(tr, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if !admits(tr.breaker) {
		t.Fatal("the cancelled probe left the half-open slot held; the breaker can never recover")
	}
}

func TestCircuitBreaker_AbandonIsInertWhenClosed(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 4, openFor: time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now
	b.abandon(noProbe)
	if !admits(b) {
		t.Fatal("abandon on a closed breaker must change nothing")
	}
}

// The gateway's OWN body ceiling must never move the breaker. Counting it
// hands any client a trivial denial of service: enough oversized bodies to
// meet the floor and ratio open the circuit, and every other tenant starts
// getting 503 — while each offending request is itself answered 413.
func TestResilientTransport_BodyLimitDoesNotTripBreaker(t *testing.T) {
	cfg := testResilientCfg()
	cfg.BreakerMinRequests = 2
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return nil, &http.MaxBytesError{Limit: 1024}
	}}
	tr := newResilientTransport(stub, "core", cfg)

	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", nil)
		if err := roundTripErr(tr, req); err == nil {
			t.Fatal("expected the body-limit error to surface")
		}
	}
	if !admits(tr.breaker) {
		t.Fatal("oversized request bodies must not open the circuit for everyone else")
	}
}

// ...and the same failure on the half-open probe must release the slot.
func TestResilientTransport_BodyLimitProbeReleasesSlot(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cfg := testResilientCfg()
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return nil, &http.MaxBytesError{Limit: 1024}
	}}
	tr := newResilientTransport(stub, "core", cfg)
	tr.breaker.now = func() time.Time { return now }
	tr.breaker.windowStart = now

	for i := 0; i < 4; i++ {
		tr.breaker.record(false, noProbe)
	}
	if admits(tr.breaker) {
		t.Fatal("expected open")
	}
	now = now.Add(cfg.BreakerOpenFor + time.Second)

	req := httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", nil)
	if err := roundTripErr(tr, req); err == nil {
		t.Fatal("expected an error")
	}
	if !admits(tr.breaker) {
		t.Fatal("a body-limit failure on the probe left the half-open slot held")
	}
}

func TestIsCallerFault(t *testing.T) {
	for _, reason := range []string{"canceled", "body_too_large"} {
		if !isCallerFault(reason) {
			t.Fatalf("%q is the caller's or the gateway's own doing, not the upstream's", reason)
		}
	}
	for _, reason := range []string{"connect_refused", "timeout", "dns", "other", "connection_reset"} {
		if isCallerFault(reason) {
			t.Fatalf("%q is upstream evidence and must reach the breaker", reason)
		}
	}
}

// Half-open admits ONE trial, and only that trial may decide it.
//
// A request admitted while the breaker was still closed — a streaming
// generation outlives an openFor window easily — can finish long after the
// circuit opened and a different request became the probe. Asking only
// whether the breaker is half-open NOW let that stale verdict close the
// circuit and release the whole backlog onto an upstream the real probe has
// not answered for yet, or re-open a circuit that was recovering.
func TestCircuitBreaker_StaleVerdictCannotDecideAnotherRequestsProbe(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := &circuitBreaker{
		service: "core", ratio: 0.5, minReqs: 2, openFor: time.Second,
		now: func() time.Time { return now },
	}
	b.windowStart = now

	// A long request admitted while the breaker was closed.
	ok, stale := b.allow()
	if !ok || stale != noProbe {
		t.Fatalf("a closed breaker admits without a probe permit, got ok=%v permit=%v", ok, stale)
	}

	// It is still in flight when the upstream fails and the circuit opens.
	b.record(false, noProbe)
	b.record(false, noProbe)
	if admits(b) {
		t.Fatal("expected open")
	}

	// The open window elapses and somebody else becomes the trial.
	now = now.Add(2 * time.Second)
	admitted, permit := b.allow()
	if !admitted || permit == noProbe {
		t.Fatal("expected the half-open trial to be granted a permit")
	}

	// Now the stale request finally finishes.
	b.record(true, stale)
	if admits(b) {
		t.Fatal("a stale success closed the circuit and released the backlog onto an upstream the probe has not answered for")
	}
	b.record(false, stale)
	if admitted, _ := b.allow(); admitted {
		t.Fatal("a stale failure re-opened a circuit that was still being probed")
	}

	// The trial's own verdict still decides it.
	b.record(true, permit)
	if !admits(b) {
		t.Fatal("the probe's own success must close the breaker")
	}
}

// A caller that hangs up before the upstream sends headers gets no body —
// there is no connection left to write to — but the status still has to be
// recorded. Returning silently left gin's writer at its default 200, so every
// abandoned generation was filed as successful traffic in the series an
// availability alert reads.
func TestProxyErrorHandlers_ClientCancellationIsNotRecordedAs200(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("core", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		(&coreProxy{}).errorHandler(c.Writer, c.Request, context.Canceled)
		if got := c.Writer.Status(); got != statusClientClosedRequest {
			t.Fatalf("status %d; an abandoned request must not be counted as served", got)
		}
	})

	t.Run("service", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/billing/ping", nil)
		upstreamErrorResponder("billing")(c.Writer, c.Request, context.Canceled)
		if got := c.Writer.Status(); got != statusClientClosedRequest {
			t.Fatalf("status %d; an abandoned request must not be counted as served", got)
		}
	})

	// A real upstream failure keeps its own status; 499 is not a catch-all.
	t.Run("upstream failure is unaffected", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/billing/ping", nil)
		upstreamErrorResponder("billing")(c.Writer, c.Request, errBreakerOpen)
		if got := c.Writer.Status(); got != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", got)
		}
	})
}

// A reachable upstream is not a healthy one. Seeing only TRANSPORT failures
// left a core answering 503 to everything with a permanently closed circuit —
// and a half-open probe that came back 503 counted as a success and released
// the whole backlog onto it.
func TestResilientTransport_UnhealthyStatusOpensTheBreaker(t *testing.T) {
	cfg := testResilientCfg()
	cfg.BreakerMinRequests = 4
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}}
	tr := newResilientTransport(stub, "core", cfg)

	for i := 0; i < 10; i++ {
		req := httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", nil)
		resp, err := tr.RoundTrip(req) //nolint:bodyclose // stub responses carry no body to close
		if err != nil {
			// Once the circuit opens the breaker refuses, which is the point.
			if errors.Is(err, errBreakerOpen) {
				break
			}
			t.Fatalf("request %d: %v", i+1, err)
		}
		// The response is never converted; the caller still sees the upstream.
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("request %d: status %d, want the upstream's own 503", i+1, resp.StatusCode)
		}
	}
	if admits(tr.breaker) {
		t.Fatal("an upstream answering 503 to everything must open the circuit")
	}
}

// A half-open probe that comes back 503 must RE-open, not close.
func TestResilientTransport_UnhealthyProbeDoesNotCloseTheBreaker(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cfg := testResilientCfg()
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}}
	tr := newResilientTransport(stub, "core", cfg)
	tr.breaker.now = func() time.Time { return now }
	tr.breaker.windowStart = now

	for i := 0; i < 4; i++ {
		tr.breaker.record(false, noProbe)
	}
	if admits(tr.breaker) {
		t.Fatal("expected open")
	}

	now = now.Add(cfg.BreakerOpenFor + time.Second)
	if err := roundTripErr(tr, httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", nil)); err != nil {
		t.Fatalf("the probe should reach the upstream: %v", err)
	}
	if admits(tr.breaker) {
		t.Fatal("a probe answered 503 closed the circuit and released the backlog onto an unhealthy upstream")
	}
}

// 500 is deliberately NOT a breaker failure: core returns it for application
// faults belonging to one endpoint or one malformed input, and a single buggy
// handler must not open the circuit for every other tenant — the same shape
// as the body-limit defect.
func TestResilientTransport_ApplicationErrorDoesNotOpenTheBreaker(t *testing.T) {
	cfg := testResilientCfg()
	cfg.BreakerMinRequests = 2
	stub := &stubRoundTripper{fn: func(_ *http.Request, _ int) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
	}}
	tr := newResilientTransport(stub, "core", cfg)

	for i := 0; i < 20; i++ {
		if err := roundTripErr(tr, httptest.NewRequest(http.MethodPost, "http://core/v1/chat/completions", nil)); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	if !admits(tr.breaker) {
		t.Fatal("one endpoint's 500s must not take the whole upstream out for every other tenant")
	}
}
