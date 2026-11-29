package server

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// The per-key 404 budget.
//
// In October 2026 one authenticated client looped on POST /v1/chat/completions
// naming a model Tokamak does not carry, ~4.4 requests a second and 98.7% of
// inference traffic. Every one of those requests cost an auth identity call, a
// delegation mint and a core round trip before its 404. The main per-key rule
// cannot tell that loop from a busy, healthy client; a budget charged only by
// 404 answers can.
//
// Shape: like the brute-force gate, the bucket is charged AFTER the response,
// and only when core answered 404, and checked (without charging) BEFORE the
// request is forwarded. A key that stays under RLKeyNotFoundRPM 404s a minute
// is never affected; one that keeps asking for something that is not there
// drains its bucket.
//
// It ships observe-only (GATEWAY_NOTFOUND_LIMIT_MODE=observe): the would-be
// refusals are counted on tokamak_gateway_ratelimit_events_total with
// dimension "key_not_found" and outcome "would_block", and every response is
// unchanged. "enforce" refuses with the gateway's rate-limit 429. That body
// is not in the route's own error dialect, which on the frozen inference
// routes needs its own review before anyone turns it on.
//
// Scope: API-key principals on inference-class POST routes only. Sessions are
// governed by a person at a keyboard, and every other route class has its own
// meaning for 404 (a lookup of a missing resource is an ordinary answer).

const notFoundDimension = "key_not_found"

// notFoundBudget is one request's view of its key's 404 bucket.
type notFoundBudget struct {
	limiter *rateLimiter
	key     string
	rule    rateRule
}

// checkNotFoundBudget peeks the caller's 404 bucket. It reports false when the
// request was refused (enforce mode only); the budget it returns is settled
// once the response is known. A nil budget means the request is not governed.
func checkNotFoundBudget(c *gin.Context, cfg Config, limiter *rateLimiter, identity identityResponse, resolved bool, class routeClass) (*notFoundBudget, bool) {
	if !resolved || limiter == nil || cfg.NotFoundLimitMode == rateLimitOff || cfg.NotFoundLimitMode == "" ||
		cfg.RLKeyNotFoundRPM <= 0 || class != classInference || c.Request.Method != http.MethodPost {
		return nil, true
	}
	keyID := identity.apiKeyID()
	if keyID == "" {
		return nil, true
	}
	b := &notFoundBudget{
		limiter: limiter,
		key:     "notfound:" + keyID,
		rule:    rateRule{Dimension: notFoundDimension, RPM: cfg.RLKeyNotFoundRPM},
	}
	if v := limiter.peekExisting(b.key, b.rule); !v.Allowed {
		if refuse(c, &trafficSettings{Mode: cfg.NotFoundLimitMode, DisableRateLimitHeaders: cfg.DisableRateLimitHeaders}, v) {
			return nil, false
		}
	}
	return b, true
}

// settle charges the bucket when the forwarded request was answered 404.
func (b *notFoundBudget) settle(status int) {
	if b == nil || status != http.StatusNotFound {
		return
	}
	b.limiter.consume(b.key, b.rule)
}
