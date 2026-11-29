package server

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// rateLimitMode is the three-state rollout switch.
//
// "observe" exists because enforcement is the one change in this service
// that can refuse a request which used to succeed. Running observe in
// production emits the would-block metric for every dimension without
// touching a single response, so limits are sized against real tenant
// traffic before they bind.
type rateLimitMode string

const (
	rateLimitOff     rateLimitMode = "off"
	rateLimitObserve rateLimitMode = "observe"
	rateLimitEnforce rateLimitMode = "enforce"
)

func parseRateLimitMode(raw string) rateLimitMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "observe", "shadow", "dry-run":
		return rateLimitObserve
	case "enforce", "on", "true", "1":
		return rateLimitEnforce
	default:
		return rateLimitOff
	}
}

// rateRule is one limit: a sustained rate plus a burst allowance.
type rateRule struct {
	// Dimension names the bucket family for metrics and for the refusal
	// body. It is a bounded vocabulary, never a caller-supplied string.
	Dimension string
	RPM       int
	Burst     int
}

func (r rateRule) burst() float64 {
	if r.Burst > 0 {
		return float64(r.Burst)
	}
	return float64(r.RPM)
}

func (r rateRule) enabled() bool { return r.RPM > 0 }

// rateVerdict is the outcome of evaluating one rule.
type rateVerdict struct {
	Allowed    bool
	Rule       rateRule
	Remaining  int
	ResetAfter time.Duration
}

type rateBucket struct {
	tokens     float64
	lastRefill time.Time
	// capacity and refillPerSec are carried on the bucket so eviction can
	// prove a bucket is reclaimable. Eviction is only safe when the bucket
	// would have refilled to capacity anyway — then dropping it is
	// observably identical to keeping it, because the next request recreates
	// it in exactly the state it would have been in. Deleting a DEPLETED
	// bucket instead hands its key a fresh full burst, which is a limiter
	// that can be reset by going quiet.
	capacity     float64
	refillPerSec float64
}

// refilled reports whether the bucket would be back at capacity by now.
func (b *rateBucket) refilled(now time.Time) bool {
	if b.refillPerSec <= 0 {
		return true
	}
	elapsed := now.Sub(b.lastRefill).Seconds()
	return math.Min(b.capacity, b.tokens+elapsed*b.refillPerSec) >= b.capacity
}

// rateLimiter is a bounded token-bucket store.
//
// It is in-process, and that is a REAL limitation rather than a conservative
// one.
//
// Each replica owns an independent bucket map holding the FULL configured
// RPM and burst, so a load balancer spreading one principal across N pods
// admits roughly N x the configured rate. These settings are a PER-POD
// ceiling, not a tenant-wide one: divide by the replica count to get the
// effective tenant limit, or wire shared state before treating them as a
// guarantee.
//
// An earlier version of this comment asserted the opposite — that a per-pod
// limiter is "stricter than configured, never looser". That was wrong in the
// direction that matters: it would have led an operator to trust a ceiling
// that is too permissive by a factor of the replica count.
//
// The map is hard-bounded so key churn (one bucket per client IP) cannot
// grow it without limit.
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
	maxKeys int
	now     func() time.Time
	// failOpen decides what a SATURATED bucket map does. It is the one place
	// GATEWAY_RATELIMIT_FAIL_MODE applies today, and it has to apply
	// somewhere: a setting that is documented, plumbed through Config and
	// never read is indistinguishable from one that does not work.
	//
	// Atomic because the fail mode is admin-editable at runtime, and the only
	// reader is on the path this type exists to keep cheap.
	failOpen atomic.Bool

	stopOnce sync.Once
	stop     chan struct{}
}

const rateSweepInterval = 5 * time.Minute

func newRateLimiter(maxKeys int, failOpen bool) *rateLimiter {
	if maxKeys <= 0 {
		maxKeys = 200000
	}
	l := &rateLimiter{
		buckets: make(map[string]*rateBucket),
		maxKeys: maxKeys,
		now:     time.Now,
		stop:    make(chan struct{}),
	}
	l.failOpen.Store(failOpen)
	go l.sweepLoop(rateSweepInterval)
	return l
}

// setFailOpen retunes the saturation behaviour. Buckets already in the map are
// untouched — the fail mode only decides what happens to a key the map has no
// room to admit, so there is nothing about existing state for it to invalidate.
func (l *rateLimiter) setFailOpen(v bool) {
	if l == nil {
		return
	}
	l.failOpen.Store(v)
}

func (l *rateLimiter) close() {
	l.stopOnce.Do(func() { close(l.stop) })
}

func (l *rateLimiter) sweepLoop(interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
			l.sweep(interval)
		}
	}
}

// sweep evicts buckets that are idle AND fully refilled. Dropping such a
// bucket is observably identical to keeping it: the next request for that
// key lazily recreates it in the same full state.
func (l *rateLimiter) sweep(idle time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for key, b := range l.buckets {
		if now.Sub(b.lastRefill) < idle {
			continue
		}
		if !b.refilled(now) {
			continue
		}
		delete(l.buckets, key)
	}
}

// peek reports whether the key currently has a token, without consuming
// one. Used by the auth-failure gate, which must charge a token per
// FAILURE while still refusing every request once the bucket is empty.
func (l *rateLimiter) peek(key string, rule rateRule) rateVerdict {
	return l.evaluate(key, rule, false)
}

// peekExisting is peek for a key that may never have been charged: a key with
// no bucket is allowed WITHOUT creating one, so a gate checked on every
// request but charged only on failures does not put every caller in the map.
func (l *rateLimiter) peekExisting(key string, rule rateRule) rateVerdict {
	l.mu.Lock()
	_, ok := l.buckets[key]
	l.mu.Unlock()
	if !ok {
		return rateVerdict{Allowed: true, Rule: rule}
	}
	return l.evaluate(key, rule, false)
}

// consume takes a token when one is available.
func (l *rateLimiter) consume(key string, rule rateRule) rateVerdict {
	return l.evaluate(key, rule, true)
}

// refund returns one token taken by a prior consume, never exceeding the
// bucket's capacity. It creates nothing: a bucket that has already been
// swept is fully refilled by definition, so there is nothing to give back.
func (l *rateLimiter) refund(key string, rule rateRule) {
	if !rule.enabled() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		return
	}
	b.tokens = math.Min(b.capacity, b.tokens+1)
}

func (l *rateLimiter) evaluate(key string, rule rateRule, take bool) rateVerdict {
	if !rule.enabled() {
		return rateVerdict{Allowed: true, Rule: rule}
	}
	capacity := rule.burst()
	refillPerSec := float64(rule.RPM) / 60.0

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		// Bounded map: when full, reclaim before inserting. If nothing is
		// reclaimable the outcome follows the configured fail mode. The
		// default is OPEN — a limiter that started refusing traffic because
		// its own map was full would turn a memory bound into an outage —
		// but a deployment that would rather shed than admit unaccounted
		// traffic can say so, and the metric fires either way.
		if len(l.buckets) >= l.maxKeys && !l.evictOneLocked(now) {
			metricRateLimitSaturated.Inc()
			if l.failOpen.Load() {
				return rateVerdict{Allowed: true, Rule: rule}
			}
			return rateVerdict{Allowed: false, Rule: rule, ResetAfter: time.Second}
		}
		b = &rateBucket{tokens: capacity, lastRefill: now, capacity: capacity, refillPerSec: refillPerSec}
		l.buckets[key] = b
	}
	// A key can be reached by more than one rule over its lifetime (a rule's
	// RPM is reconfigured, or a burst is tuned); keep the bucket's own copy
	// current so eviction reasons about the live shape.
	b.capacity, b.refillPerSec = capacity, refillPerSec

	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed > 0 {
		b.tokens = math.Min(capacity, b.tokens+elapsed*refillPerSec)
		b.lastRefill = now
	}

	if b.tokens < 1 {
		deficit := 1 - b.tokens
		reset := time.Duration(deficit/refillPerSec*float64(time.Second)) + time.Second
		return rateVerdict{Allowed: false, Rule: rule, Remaining: 0, ResetAfter: reset}
	}
	if take {
		b.tokens--
	}
	return rateVerdict{
		Allowed:    true,
		Rule:       rule,
		Remaining:  int(b.tokens),
		ResetAfter: time.Duration((capacity - b.tokens) / refillPerSec * float64(time.Second)),
	}
}

// evictOneLocked drops a single fully-refilled bucket. Caller holds the lock.
func (l *rateLimiter) evictOneLocked(now time.Time) bool {
	scanned := 0
	for key, b := range l.buckets {
		if now.Sub(b.lastRefill) > rateSweepInterval && b.refilled(now) {
			delete(l.buckets, key)
			return true
		}
		if scanned++; scanned >= 64 {
			break
		}
	}
	return false
}

// ── enforcement points ───────────────────────────────────────────────────
//
// Limiting happens in TWO places, and the split is the point.
//
// The edge pass runs before identity resolution, so an abusive anonymous
// source is refused without costing an auth round-trip — the dependency
// most in need of protection is the one a pre-auth limiter protects.
//
// The principal pass runs after the identity is known, because the
// dimensions that matter for a paying tenant (per key, per organization)
// cannot be derived from an IP address. It shares its insertion point with
// enforceKeyClass so that both credential-shaped refusals happen before any
// upstream hit and before the RBAC round-trip.

// authFailBurstFloor is the brute-force gate's capacity when the configured
// rate is lower.
//
// Reserving a token per unverified credential (below) bounds concurrent
// guesses as well as their rate — but capacity and rate are the same number
// in a token bucket, so a 20/min gate would also have capped ONE source at 20
// simultaneous in-flight requests. A NAT is one source: a customer's office,
// or a burst of inference keys sharing an egress IP, would have hit a
// brute-force ceiling while every credential in flight was valid, and below
// the 60-burst the inference key rule itself grants.
//
// A floor on capacity separates the two properties. Sustained rate stays
// exactly what the operator configured; what the floor buys is headroom for
// concurrency, and what it costs is that a guesser may burst this many
// attempts before the sustained rate binds. Against the alternative — an
// unbounded burst, limited only by the 2000-request global ceiling — that is
// the trade this whole reservation exists to make.
const authFailBurstFloor = 64

func authFailBurst(rpm int) int {
	if rpm > authFailBurstFloor {
		return rpm
	}
	return authFailBurstFloor
}

// edgeRateLimit is the pre-identity pass: IP-keyed limits for anonymous
// traffic plus the credential brute-force gate.
func edgeRateLimit(src trafficSource, limiter *rateLimiter) gin.HandlerFunc {
	return func(c *gin.Context) {
		// The rules are built per request, not once at closure time. Their RPMs
		// are admin-editable now, and a rule captured when the router was built
		// would have pinned this middleware to the values the process booted
		// with — the one path where an operator's edit would silently not
		// apply, on the two dimensions that face unauthenticated traffic.
		t := src.traffic()
		authFail := rateRule{Dimension: "authfail_ip", RPM: t.AuthFailIPRPM, Burst: authFailBurst(t.AuthFailIPRPM)}
		anon := rateRule{Dimension: "anon_ip", RPM: t.AnonIPRPM}
		if !t.Mode.active() || isHealthProbe(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}
		ip := callerIP(c)
		if ip == "" {
			c.Next()
			return
		}

		// The brute-force gate RESERVES a token for every request that carries
		// a credential, and refunds it the moment the credential proves good.
		//
		// Checking without charging — the obvious shape, and the one this
		// started as — bounds the RATE of failed attempts but not their
		// CONCURRENCY. Tokens were only taken after a 401 had been written,
		// so every request in a parallel burst read the same full bucket
		// before any of them had been answered: an attacker could put as many
		// guesses in flight as the global in-flight ceiling allows (2000 by
		// default) against a limit of 20 per minute, and each one cost Auth a
		// full identity lookup. Reserving first makes the bucket bound
		// in-flight guesses as well as their rate.
		//
		// The refund is what keeps the original property — a caller with
		// valid credentials is never throttled here no matter how much
		// traffic it sends — and it happens at markCredentialAccepted, which
		// runs as soon as Auth answers rather than when the response
		// finishes. That distinction is load-bearing: an inference stream
		// holds its connection open for minutes, and holding the token for
		// that long would let one tenant's own concurrency exhaust a gate
		// meant for guessers.
		hold := &credentialHold{limiter: limiter, key: "authfail:" + ip, rule: authFail}
		c.Set(credentialHoldKey, hold)
		// Settlement is DEFERRED, not written after c.Next(), because this
		// middleware has several early returns and the handlers below it can
		// panic. A reservation abandoned on one of those paths is never given
		// back: a credential-bearing request that met an exhausted anonymous
		// bucket was refused 429 *and* kept its brute-force token, so
		// repeating a refusal that validated no credential at all drained the
		// gate and eventually locked out the valid traffic behind that NAT.
		defer settleCredentialHold(c, limiter, hold, authFail)
		switch {
		case hasCallerCredential(c.Request) && !isOTLPIngestPath(c.Request.Method, c.Request.URL.Path):
			// OTLP ingest is excluded deliberately. Its X-API-Key is validated
			// by CORE, which answers 200 even on a bad key so exporters do not
			// retry-storm, so an ingest request can never be a credential
			// rejection and can never charge this bucket. Reserving for one
			// would only let a burst of telemetry throttle real logins.
			v := limiter.consume(hold.key, authFail)
			if !v.Allowed {
				if refuse(c, t, v) {
					return
				}
			} else {
				hold.held = true
			}
		default:
			// Nothing to guess with, but an IP that has already burned its
			// brute-force budget stays refused.
			if v := limiter.peek(hold.key, authFail); !v.Allowed {
				if refuse(c, t, v) {
					return
				}
			}
		}

		// Anonymous traffic only: an authenticated caller is governed by the
		// principal dimensions, which are fairer (one tenant behind one NAT
		// must not throttle another) and enforceable per key.
		// The IP bucket covers anonymous traffic AND anything the principal
		// pass will never charge.
		//
		// Keying the exemption on hasCallerCredential alone was a hole: the
		// header is UNVERIFIED here, since identity resolution has not run
		// yet, so `Authorization: junk` bought an exemption. On a public
		// route that is the whole story — wrapServiceProxy returns before
		// identity resolution, so the principal pass never runs and
		// POST /v1/billing/webhooks/stripe with a junk header was charged to
		// no limiter at all.
		if !hasCallerCredential(c.Request) || !principalPassCharges(c.Request.Method, c.Request.URL.Path) {
			if v := limiter.consume("anon:"+ip, anon); !v.Allowed {
				if refuse(c, t, v) {
					return
				}
			}
		}

		c.Next()
	}
}

// settleCredentialHold decides who pays for the request that is ending.
//
// Only a credential the upstream actually REJECTED keeps its token. Charging
// every 401 made an auth outage self-amplifying: identity failures that are
// our problem rather than the caller's were mapped to 401, so a few minutes
// of auth being down burned the shared bucket for an entire NAT and kept
// answering 429 after auth recovered. The refusal has to name a bad
// credential, not a bad day — and a refusal this middleware wrote itself, or
// a panic below it, names nothing at all.
func settleCredentialHold(c *gin.Context, limiter *rateLimiter, hold *credentialHold, rule rateRule) {
	if credentialWasRejected(c) || authProxyRejectedCredential(c) {
		// A rejection with no reservation behind it is an anonymous request
		// to a private route: refused before Auth was ever called, and
		// charged here as it always was.
		if !hold.held {
			limiter.consume(hold.key, rule)
		}
		hold.held = false
		return
	}
	hold.release()
}

// credentialHold is the brute-force token reserved for one request at the
// edge. Every handler for a request runs on one goroutine, so it needs no
// lock of its own; the limiter it refunds to has one.
type credentialHold struct {
	limiter *rateLimiter
	key     string
	rule    rateRule
	held    bool
}

// release gives the reserved token back. Safe to call more than once and on
// a request that never reserved one.
func (h *credentialHold) release() {
	if h == nil || !h.held {
		return
	}
	h.held = false
	h.limiter.refund(h.key, h.rule)
}

// credentialHoldKey carries the reservation for the duration of a request.
const credentialHoldKey = "tokamak.credential_hold" //nolint:gosec // G101: a context key name, not a credential

// markCredentialAccepted reports that Auth verified the caller's credential,
// returning the brute-force token immediately instead of at the end of the
// response. See the reservation comment in edgeRateLimit for why the timing
// matters.
func markCredentialAccepted(c *gin.Context) {
	v, ok := c.Get(credentialHoldKey)
	if !ok {
		return
	}
	if hold, ok := v.(*credentialHold); ok {
		hold.release()
	}
}

// credentialRejectedKey marks a 401 that names a BAD CREDENTIAL, as opposed
// to one produced by a dependency failure. Only the former may charge the
// brute-force bucket.
const credentialRejectedKey = "tokamak.credential_rejected" //nolint:gosec // G101: a context key name, not a credential

func markCredentialRejected(c *gin.Context) { c.Set(credentialRejectedKey, true) }

func credentialWasRejected(c *gin.Context) bool {
	v, ok := c.Get(credentialRejectedKey)
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// authProxyRejectedCredential attributes a 401 that AUTH itself wrote.
//
// The /api/auth and /v1/me/* mounts are served by a plain proxy with no
// identity resolution, so nothing on that path ever calls
// markCredentialRejected — which left the most direct credential-checking
// endpoints in the system as the ones the brute-force gate did not cover. A
// guesser pointed at /api/auth/identity got the anonymous IP rule at best,
// and nothing at all when that rule is disabled.
//
// Reading the status is a safe attribution HERE and nowhere else: on these
// routes the 401 is auth's own answer about the credential, and auth reports
// its own dependency failures as 5xx. On the forwarding paths a 401 can also
// mean "the gateway could not reach auth", which is why those paths carry an
// explicit marker instead — charging a caller for our outage is what made an
// auth incident self-amplifying the first time.
func authProxyRejectedCredential(c *gin.Context) bool {
	return c.Writer.Status() == http.StatusUnauthorized &&
		isDirectProxyPath(c.Request.URL.Path)
}

// isDirectProxyPath reports whether a path is served by one of the plain
// proxy mounts, which run no identity resolution of their own.
func isDirectProxyPath(path string) bool {
	for _, prefix := range directProxyPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// principalPassCharges reports whether the principal pass will actually
// charge this request, which is the only thing that justifies exempting it
// from the IP bucket at the edge.
//
// The credential is unverified at this point, so "has a header" can never be
// the whole test — `Authorization: junk` on /api/auth/preview-login, which
// ignores that header entirely, was free unmetered traffic against the one
// dependency every other request depends on.
//
// Which routes reach the principal pass is a fact about the MOUNT, not about
// the route's visibility, and the two proxy families differ:
//
//   - The auth mounts are a plain serviceProxy with no forwarder, so
//     principalRateLimit is never invoked for any of them.
//   - wrapServiceProxy returns early on a Public route, before identity
//     resolution — so a public billing route is edge-metered only.
//   - coreProxy.handler does NOT return early: it resolves whatever
//     credential a public request carries and runs the principal pass. Saying
//     otherwise charged those requests TWICE, once to the shared anonymous IP
//     bucket and again to the caller's key and organization — so a client
//     that attaches its API key globally burned inference quota polling
//     /v1/version, and was throttled by strangers behind the same NAT while
//     doing it.
//
// An anonymous request to any of these is charged the IP bucket regardless:
// the exemption needs a credential AND a pass that will charge it.
func principalPassCharges(method, path string) bool {
	if isDirectProxyPath(path) {
		return false
	}
	if isPublicCorePath(method, path) {
		return !isServiceProxyPath(path)
	}
	return true
}

// serviceProxyPrefixes are the mounts served through wrapServiceProxy, which
// returns early on a Public route and resolves no identity. Mirrors
// NewRouter; a prefix that is not mounted falls through to the core proxy,
// which is the conservative direction — that route keeps both passes rather
// than neither.
var serviceProxyPrefixes = []string{"/v1/billing"}

func isServiceProxyPath(path string) bool {
	for _, prefix := range serviceProxyPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

// directProxyPrefixes are the mounts served without a forwarder, mirroring
// NewRouter's authProxy mounts.
var directProxyPrefixes = []string{
	"/api/auth",
	"/auth",
	"/v1/me/identity",
	"/v1/me/organizations",
	"/v1/me/active-organization",
}

// principalRateLimit is the post-identity pass. It returns true when the
// request may proceed and false when a refusal has already been written.
func principalRateLimit(c *gin.Context, src trafficSource, limiter *rateLimiter, identity identityResponse, resolved bool) bool {
	t := src.traffic()
	if !t.Mode.active() || limiter == nil || !resolved {
		return true
	}
	class := classForContext(c)

	for _, candidate := range principalRules(t, identity, class, c.Request.Method) {
		if !candidate.rule.enabled() {
			continue
		}
		if v := limiter.consume(candidate.key, candidate.rule); !v.Allowed {
			if refuse(c, t, v) {
				return false
			}
			// Observe mode: keep evaluating so every breached dimension is
			// counted, not just the first.
			continue
		}
	}
	return true
}

// strictestKeyRPM is the tighter of the two API-key class limits, used when
// the class or the key id cannot be established.
func strictestKeyRPM(t *trafficSettings) int {
	if t.KeyManagementRPM > 0 && (t.KeyInferenceRPM <= 0 || t.KeyManagementRPM < t.KeyInferenceRPM) {
		return t.KeyManagementRPM
	}
	return t.KeyInferenceRPM
}

type rateCandidate struct {
	key  string
	rule rateRule
}

// principalRules builds the ordered dimension list for a resolved caller.
//
// Ordering is narrowest-first so the refusal a caller sees names the limit
// they actually hit: their own key before their organization's shared
// ceiling.
func principalRules(t *trafficSettings, identity identityResponse, class routeClass, method string) []rateCandidate {
	out := make([]rateCandidate, 0, 4)

	// An API-key principal is ALWAYS governed by a key rule, even when auth
	// omitted the key id.
	//
	// Falling through to the session branch in that case was a privilege
	// inversion: a management key, whose whole point is a tighter ceiling,
	// would land on the looser session limit — and if the principal id were
	// empty too it would get no credential bucket at all. Auth omits the id
	// only during a rolling upgrade, which is exactly when the gateway should
	// be conservative rather than permissive, so an unidentified key is keyed
	// on the principal and charged the STRICTEST class rule.
	if principalType(identity.AuthMethod) == pkgdelegation.PrincipalAPIKey {
		keyID := identity.apiKeyID()
		class := identity.keyClass()

		rule := rateRule{Dimension: "key_inference", RPM: t.KeyInferenceRPM, Burst: t.KeyInferenceBurst}
		switch {
		case class == contract.KeyClassManagement:
			rule = rateRule{Dimension: "key_management", RPM: t.KeyManagementRPM}
		case keyID == "" || class == contract.KeyClassUnset:
			// Unknown id or unknown class: take the tighter of the two class
			// limits rather than guessing in the caller's favour.
			rule = rateRule{Dimension: "key_unidentified", RPM: strictestKeyRPM(t)}
		}

		bucket := "key:" + keyID
		if keyID == "" {
			bucket = "key-unidentified:" + identity.ID
		}
		out = append(out, rateCandidate{key: bucket, rule: rule})
	} else if subject := identity.ID; subject != "" {
		out = append(out, rateCandidate{
			key:  "session:" + subject,
			rule: rateRule{Dimension: "session", RPM: t.SessionRPM},
		})
	}

	// Billing mutations get their own tight bucket on top of whatever
	// credential rule already applied: the cost of an abusive deposit loop
	// is not measured in CPU.
	if class == classBilling && !isReadMethod(method) {
		subject := identity.billingSubjectID()
		if subject == "" {
			subject = strconv.FormatInt(identity.organizationID(), 10)
		}
		out = append(out, rateCandidate{
			key:  "billing:" + subject,
			rule: rateRule{Dimension: "billing_mutation", RPM: t.BillingMutateRPM},
		})
	}

	if orgID := identity.organizationID(); orgID != 0 {
		out = append(out, rateCandidate{
			key:  "org:" + strconv.FormatInt(orgID, 10),
			rule: rateRule{Dimension: "org", RPM: t.OrgRPM},
		})
	}
	return out
}

// ingestRateLimit governs the OTLP bypass, which never reaches the
// principal pass because it never resolves an identity (F12). It keys on
// the runner's own API key header — the only stable identifier available
// on that path — and falls back to the client IP when none is present.
func ingestRateLimit(c *gin.Context, src trafficSource, limiter *rateLimiter) bool {
	t := src.traffic()
	if !t.Mode.active() || limiter == nil {
		return true
	}
	// The IP dimension is charged FIRST and unconditionally.
	//
	// The runner key here is unverified — core validates it, and answers 200
	// on failure so exporters do not retry-storm — so bucketing on the key
	// alone let an unauthenticated caller mint a fresh full burst by sending
	// a fresh random X-API-Key on every request, and churn the bucket map
	// until its fail-open path admitted everything. A dimension the caller
	// cannot rotate has to carry the floor.
	// Both dimensions are evaluated unless enforcement actually stops the
	// request. `return !refuse(...)` on the IP breach alone looked equivalent
	// and was not: in OBSERVE mode refuse returns false, so the early return
	// reported success and skipped the key check — omitting every ingest_key
	// would_block exactly when both dimensions were breached, which is the
	// case the rollout metrics exist to size.
	if ip := callerIP(c); ip != "" {
		ipRule := rateRule{Dimension: "ingest_ip", RPM: t.IngestKeyRPM}
		if v := limiter.consume("ingest-ip:"+ip, ipRule); !v.Allowed {
			if refuse(c, t, v) {
				return false
			}
		}
	}
	key := strings.TrimSpace(c.Request.Header.Get("X-API-Key"))
	if key == "" {
		return true
	}
	rule := rateRule{Dimension: "ingest_key", RPM: t.IngestKeyRPM}
	if v := limiter.consume("ingest:"+hashCredential(key), rule); !v.Allowed {
		if refuse(c, t, v) {
			return false
		}
	}
	return true
}

// refuse writes the 429 and reports whether the request was actually
// stopped. In observe mode it records the verdict and returns false, so the
// caller continues as if the limit did not exist.
func refuse(c *gin.Context, t *trafficSettings, v rateVerdict) bool {
	if t.Mode != rateLimitEnforce {
		metricRateLimitEvents.WithLabelValues(v.Rule.Dimension, "would_block").Inc()
		return false
	}
	metricRateLimitEvents.WithLabelValues(v.Rule.Dimension, "block").Inc()

	if !t.DisableRateLimitHeaders {
		writeRateLimitHeaders(c, v)
	}
	// Retry-After is integer seconds (RFC 9110 §10.2.3); round up so a
	// sub-second reset never renders as "0" and invites an instant retry.
	retry := int(math.Ceil(v.ResetAfter.Seconds()))
	if retry < 1 {
		retry = 1
	}
	c.Header("Retry-After", strconv.Itoa(retry))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
		"error":     "rate limit exceeded",
		"code":      "rate_limited",
		"dimension": v.Rule.Dimension,
	})
	log.Warn().
		Str("path", c.Request.URL.Path).
		Str("dimension", v.Rule.Dimension).
		Int("limit_rpm", v.Rule.RPM).
		Msg("gateway refused request: rate limit exceeded")
	return true
}

// writeRateLimitHeaders emits the RateLimit-* family.
//
// Deliberately NOT X-RateLimit-*: core already publishes that family for
// usage BUDGETS (cost and token ceilings, in usagelimitguard), and a caller
// that cannot tell "you are going too fast" from "you have spent your
// month's credits" cannot act correctly on either.
func writeRateLimitHeaders(c *gin.Context, v rateVerdict) {
	c.Header("RateLimit-Limit", strconv.Itoa(v.Rule.RPM))
	c.Header("RateLimit-Remaining", strconv.Itoa(v.Remaining))
	c.Header("RateLimit-Reset", strconv.FormatInt(int64(math.Ceil(v.ResetAfter.Seconds())), 10))
	c.Header("RateLimit-Policy", fmt.Sprintf("%d;w=60", v.Rule.RPM))
}
