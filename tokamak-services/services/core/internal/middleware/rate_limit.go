package middlewares

import (
	"net"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// rateSweepInterval is how often idle, fully-refilled buckets are evicted. It
// also doubles as the idle threshold: a bucket untouched for at least this long
// and refilled to the burst limit is dropped, since the map is otherwise
// unbounded and grows one entry per distinct key (principal or IP) forever.
const rateSweepInterval = 5 * time.Minute

// simple token bucket per key (principal or IP).
type rateBucket struct {
	tokens     float64
	lastRefill time.Time
}

// rateLimiter is a per-key token-bucket limiter. Buckets are created lazily on
// first use and reclaimed by sweep once idle, so the backing map cannot grow
// without bound under key churn (e.g. random client IPs).
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
	limit   float64 // burst / bucket capacity
	rate    float64 // tokens refilled per second
}

func newRateLimiter(limitPerMinute float64) *rateLimiter {
	return &rateLimiter{
		buckets: make(map[string]*rateBucket),
		limit:   limitPerMinute,
		rate:    limitPerMinute / 60.0,
	}
}

// allow refills the bucket for key and consumes one token, reporting whether
// the request is permitted.
func (rl *rateLimiter) allow(key string, now time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	bucket, ok := rl.buckets[key]
	if !ok {
		bucket = &rateBucket{tokens: rl.limit, lastRefill: now}
		rl.buckets[key] = bucket
	}

	// Refill tokens
	elapsed := now.Sub(bucket.lastRefill).Seconds()
	bucket.tokens = min(rl.limit, bucket.tokens+elapsed*rl.rate)
	bucket.lastRefill = now

	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens -= 1
	return true
}

// sweep evicts buckets that have been idle for at least idle AND have refilled
// to the burst limit. Dropping such a bucket is observably identical to keeping
// it: the next request for that key lazily recreates it in the same full state.
func (rl *rateLimiter) sweep(now time.Time, idle time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	for key, bucket := range rl.buckets {
		age := now.Sub(bucket.lastRefill)
		if age < idle {
			continue
		}
		if min(rl.limit, bucket.tokens+age.Seconds()*rl.rate) >= rl.limit {
			delete(rl.buckets, key)
		}
	}
}

// startSweeper runs sweep on a ticker for the lifetime of the process. One
// goroutine per limiter — limiters are constructed once at route wire-up
// (RegisterRouter), never per request, so the goroutine count is bounded by the
// number of rate-limited route groups.
func (rl *rateLimiter) startSweeper(interval time.Duration) {
	ticker := time.NewTicker(interval)
	go func() {
		for range ticker.C {
			rl.sweep(time.Now(), interval)
		}
	}()
}

// RateLimitMiddleware limits requests per key within a rolling window. The key
// is the caller's principal id when authenticated, otherwise the client IP.
func RateLimitMiddleware(limitPerMinute float64) gin.HandlerFunc {
	rl := newRateLimiter(limitPerMinute)
	rl.startSweeper(rateSweepInterval)

	return func(c *gin.Context) {
		if !rl.allow(rateKey(c), time.Now()) {
			c.Header("Retry-After", "60")
			c.AbortWithStatusJSON(429, gin.H{
				"error":   "rate_limited",
				"message": "Too many requests",
			})
			return
		}
		c.Next()
	}
}

func min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

func rateKey(c *gin.Context) string {
	if principal, ok := PrincipalFromContext(c); ok && principal.ID != "" {
		return "pid:" + principal.ID
	}
	ip := clientIP(c.ClientIP())
	if ip != "" {
		return "ip:" + ip
	}
	return "anonymous"
}

// Normalize IPv6-mapped IPv4 etc.
func clientIP(raw string) string {
	if raw == "" {
		return ""
	}
	if ip := net.ParseIP(raw); ip != nil {
		return ip.String()
	}
	return raw
}
