package server

import (
	"net/http"
	"sync/atomic"

	"github.com/gin-gonic/gin"
)

// concurrencyLimiter bounds requests in flight.
//
// It is not a second rate limiter. A request-rate limit governs how often a
// caller may ask; this governs how many answers can be in progress at once,
// and the two diverge precisely where this service is most exposed: an
// inference proxy holds a connection open for minutes, so a rate well under
// any sane RPM limit still accumulates unbounded concurrent goroutines,
// sockets and buffers. Kong gets this from nginx worker limits; Go's
// net/http will happily accept until the process dies.
//
// Inference has its own smaller pool nested inside the global one, so a
// burst of long generations cannot starve the control plane of the
// capacity it needs to answer a health check or a billing read.
//
// The two ceilings are atomic rather than plain ints because an operator can
// retune them from the admin console while the gateway is serving; see
// trafficPlane.
type concurrencyLimiter struct {
	global    atomic.Int64
	inference atomic.Int64

	inFlightGlobal    atomic.Int64
	inFlightInference atomic.Int64
}

func newConcurrencyLimiter(cfg Config) *concurrencyLimiter {
	l := &concurrencyLimiter{}
	l.setLimits(cfg.MaxInflight, cfg.MaxInflightInference)
	return l
}

// setLimits retunes both pools. It never touches the in-flight counters: the
// requests already admitted under the old ceiling keep their slots and release
// them normally, so a tightened limit takes effect by admitting fewer new
// requests rather than by abandoning accounting for the current ones.
func (l *concurrencyLimiter) setLimits(global, inference int) {
	if l == nil {
		return
	}
	l.global.Store(int64(global))
	l.inference.Store(int64(inference))
}

// acquire reserves a slot, returning a release func and whether admission
// succeeded. The release func is always safe to call.
func (l *concurrencyLimiter) acquire(class routeClass) (func(), bool) {
	if l == nil {
		return func() {}, true
	}
	// Both ceilings are read ONCE, here, and the release closures are built
	// from what was read rather than from a second look.
	//
	// A limit can change while a request is in flight. A release that re-tested
	// `l.global > 0` would then decline to decrement a counter its own acquire
	// had incremented — every request straddling a change to an unbounded
	// ceiling would leak a slot, and the pool would drift shut with no traffic
	// to explain it. Deciding at acquire time makes each release exactly undo
	// its acquire, whatever the settings did in between.
	global := l.global.Load()
	inference := l.inference.Load()

	if global > 0 {
		if l.inFlightGlobal.Add(1) > global {
			l.inFlightGlobal.Add(-1)
			return func() {}, false
		}
	}
	releaseGlobal := func() {}
	if global > 0 {
		releaseGlobal = func() { l.inFlightGlobal.Add(-1) }
	}

	if class == classInference && inference > 0 {
		if l.inFlightInference.Add(1) > inference {
			l.inFlightInference.Add(-1)
			releaseGlobal()
			return func() {}, false
		}
		return func() {
			l.inFlightInference.Add(-1)
			releaseGlobal()
		}, true
	}
	return releaseGlobal, true
}

// limitConcurrency sheds with 503 rather than queueing. A queued request on
// an overloaded gateway is a request whose caller has already given up.
func limitConcurrency(limiter *concurrencyLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Health probes and JWKS must never be shed: refusing them converts
		// load shedding into pod death and cluster-wide verification failure
		// respectively. See isConcurrencyExempt.
		if isConcurrencyExempt(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		class := classForContext(c)
		release, ok := limiter.acquire(class)
		if !ok {
			metricShed.WithLabelValues(string(class)).Inc()
			c.Header("Retry-After", "1")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": "server is at capacity, retry shortly",
				"code":  "capacity_exceeded",
			})
			return
		}
		defer release()
		c.Next()
	}
}
