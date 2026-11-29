package server

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/serviceruntime"
)

// Config is the gateway's complete runtime configuration.
//
// Every field is populated from the environment by LoadConfig, and every
// field has a default that is safe for local development. The production
// values that differ are recorded in the generated configuration reference,
// docs/reference/generated-environment.md.
//
// The struct is deliberately flat rather than nested per-feature: the
// deployment surface is a flat set of environment variables, and a nested
// struct would invent a hierarchy that nothing on the wire has.
type Config struct {
	MCPPublicURL string
	HTTPPort     int
	MetricsPort  int
	CoreURL      string
	AuthURL      string
	// BillingURL is the cluster-private tokamak-billing base URL. Empty
	// (the default) means the /v1/billing/* proxy is NOT mounted at all —
	// presence of the env gates the mount, so a deployment without the
	// billing service never advertises a surface that would 502.
	BillingURL string
	// AllowedOrigins are the browser Origins for which the gateway echoes
	// the Origin and sets Access-Control-Allow-Credentials: true. Required
	// for the cookie-based auth calls (preview-login / refresh-token /
	// logout) which use fetch `credentials: "include"` — browsers reject a
	// wildcard "*" origin on credentialed requests.
	AllowedOrigins []string
	// CORSStrict drops the permissive wildcard fallback for origins that
	// are not on AllowedOrigins. False keeps the historical posture.
	CORSStrict bool

	// ── Listener (F1) ────────────────────────────────────────────────
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	// WriteTimeout is a wall-clock deadline on the WHOLE response, so any
	// non-zero value truncates SSE streams and long non-streaming
	// generations mid-flight. It stays 0 unless an operator knowingly
	// overrides it; slow bodies are bounded by size (MaxBody*) instead.
	WriteTimeout   time.Duration
	IdleTimeout    time.Duration
	MaxHeaderBytes int

	// ── Shutdown (F2) ────────────────────────────────────────────────
	// ShutdownDrainDelay is the pause between failing /readyz and closing
	// the listener, so the load balancer deregisters this instance before
	// it stops accepting. ShutdownGrace bounds in-flight completion and
	// should be at least ResponseHeaderTimeout.
	ShutdownDrainDelay time.Duration
	ShutdownGrace      time.Duration

	// ── Upstream transports ──────────────────────────────────────────
	ResponseHeaderTimeout  time.Duration
	UpstreamConnectTimeout time.Duration
	TimeoutInference       time.Duration
	TimeoutControl         time.Duration
	TimeoutBilling         time.Duration

	// ── Auth hop (F3) ────────────────────────────────────────────────
	AuthTimeout             time.Duration
	AuthMaxIdleConnsPerHost int
	AuthMaxConnsPerHost     int
	AuthIdleConnTimeout     time.Duration

	// ── Body limits (F4, F12) ────────────────────────────────────────
	MaxBodyDefault   int64
	MaxBodyInference int64
	MaxBodyUpload    int64
	MaxBodyIngest    int64
	ScopePeekBytes   int64

	// ── Readiness (F6) ───────────────────────────────────────────────
	ReadyzPeers       []string
	ReadyzPeerTimeout time.Duration

	// ── Rate limiting (F5, F12) ──────────────────────────────────────
	RateLimitMode     rateLimitMode
	RateLimitFailOpen bool
	// DisableRateLimitHeaders and the other Disable* flags are negative on
	// purpose. A bool's zero value is false, and normalize() cannot tell
	// "operator turned this off" from "struct literal never set it" — so a
	// positively-named SecurityHeaders/BreakerEnabled/RateLimitHeaders field
	// silently disables the protection for every caller that builds a Config
	// directly. Naming the flag for the OFF state makes the zero value the
	// protected one, which is the invariant this type is supposed to hold.
	DisableRateLimitHeaders bool
	RLAnonIPRPM             int
	RLKeyInferenceRPM       int
	RLKeyInferenceBurst     int
	RLKeyManagementRPM      int
	RLSessionRPM            int
	RLOrgRPM                int
	RLBillingMutateRPM      int
	RLIngestKeyRPM          int
	RLAuthFailIPRPM         int
	RateLimitMaxKeys        int

	// NotFoundLimitMode and RLKeyNotFoundRPM are the per-key budget for
	// inference requests answered 404 (a client looping on
	// a model Tokamak does not carry). Independent of RateLimitMode so it can
	// observe while the main limiter is off. Default observe at 120/min:
	// would-be refusals are counted on
	// tokamak_gateway_ratelimit_events_total{dimension="key_not_found"} and
	// nothing is refused. "enforce" answers the gateway's own 429 and is a
	// follow-up decision (it is not a dialect-shaped body). Boot-time only.
	NotFoundLimitMode rateLimitMode
	RLKeyNotFoundRPM  int

	// ── Concurrency (F5) ─────────────────────────────────────────────
	MaxInflight          int
	MaxInflightInference int

	// ── Runtime traffic config ───────────────────────────────────────
	// The rate-limit and admission settings above are the DEPLOYED
	// baseline. When RuntimeConfigEnabled is set, the gateway also polls
	// core for the subset an operator has overridden in the admin console
	// and applies them without a restart; see runtime_config_poller.go.
	// Clearing an override in the console reverts that setting to the
	// deployed value, which is why the baseline still has to be right.
	RuntimeConfigEnabled      bool
	RuntimeConfigPollInterval time.Duration

	// ── Resilience (F8) ──────────────────────────────────────────────
	RetryMax           int
	RetryBackoffBase   time.Duration
	DisableBreaker     bool
	BreakerErrorRatio  float64
	BreakerMinRequests int
	BreakerOpenFor     time.Duration

	// ── Edge security (F10, F13) ─────────────────────────────────────
	TrustedProxies         []string
	DisableSecurityHeaders bool
	HSTSMaxAge             int
	IPAllow                []string
	IPDeny                 []string

	// ── Policy (F14) ─────────────────────────────────────────────────
	// PolicyUnmatched decides what happens to a path no route policy
	// matches. "authenticated" is the historical fail-open behaviour;
	// "warn" logs and counts it; "deny" refuses with 404.
	PolicyUnmatched unmatchedMode

	// ── Delegation keys (F9) ─────────────────────────────────────────
	RequirePersistentKey bool

	// Issues collects configuration values that could not be parsed.
	//
	// It exists because this service's most persistent defect was a setting
	// whose typo silently disabled the protection it named — several separate
	// instances. Warning is not enough for the ones that gate
	// security: an operator who writes GATEWAY_REQUIRE_PERSISTENT_KEY=ture
	// means to turn it ON, and a parser that answers "false" hands them the
	// opposite of what they asked for, in production, quietly. NewRouter
	// refuses to build while this is non-empty.
	Issues []string
}

// Internal tuning that is deliberately NOT an environment variable.
//
// Every knob is a liability: a value that can be set wrong, a row in the
// generated deployment contract, and — as this service learned repeatedly in
// review — another place a protection can be switched off by accident. These
// are implementation details with no deployment decision behind them, so they
// are constants and that failure mode goes away with them.
//
// Two would be actively dangerous as settings. ReadTimeout and WriteTimeout
// are wall-clock deadlines on the whole request and the whole RESPONSE: any
// non-zero WriteTimeout silently truncates SSE streams and long generations
// mid-flight, which is a data-loss bug an operator has no reason to expect
// from something named like a timeout. Slow bodies are bounded by SIZE
// instead (MaxBody*), which is the dimension that actually separates abuse
// from a large legitimate upload.
const (
	defaultReadHeaderTimeout = 10 * time.Second
	// minRuntimeConfigPollInterval floors how often the gateway asks core
	// for admin overrides. Settings changes are rare and operator-driven;
	// polling faster than this is load without freshness worth having.
	minRuntimeConfigPollInterval = 5 * time.Second
	// ReadTimeout is a BACKSTOP, not the primary control.
	//
	// Per-class deadlines in limitRequestBody are the precise instrument, but
	// they only reach requests that get that far: CORS answers every OPTIONS
	// before the body middleware runs, and health probes skip it by design.
	// With no server-level deadline, net/http drains those unread bodies
	// after the handler returns, so a client could drip one indefinitely and
	// hold a goroutine and a connection without passing any admission gate.
	// Set to the most generous class ceiling so it never truncates a
	// legitimate large upload; the per-class deadlines tighten it from there.
	//
	// WriteTimeout stays zero: it bounds the whole RESPONSE, so any value
	// truncates SSE and long generations. The asymmetry is the point — read
	// deadlines govern the request, write deadlines govern the stream.
	defaultReadTimeout     = 10 * time.Minute
	defaultWriteTimeout    = 0
	defaultIdleTimeout     = 120 * time.Second
	defaultMaxHeaderBytes  = 64 << 10
	defaultAuthTimeout     = 3 * time.Second
	defaultAuthIdleConns   = 200
	defaultAuthMaxConns    = 400
	defaultAuthIdleTimeout = 90 * time.Second
	defaultScopePeekBytes  = 1 << 20
	defaultPeerTimeout     = 2 * time.Second
	defaultRateLimitKeys   = 200000
	defaultConnectTimeout  = 2 * time.Second
	defaultRetryBackoff    = 50 * time.Millisecond
	defaultBreakerMinReqs  = 20
	defaultBreakerOpenFor  = 10 * time.Second
	defaultDrainDelay      = 5 * time.Second
)

func LoadConfig() Config {
	var issues []string
	allowedOrigins := splitAndTrimCSV(serviceruntime.Env("CORS_ALLOWED_ORIGINS", ""))
	if len(allowedOrigins) == 0 {
		// Local-dev defaults: web on :3001, docs on :3000. Prod sets
		// CORS_ALLOWED_ORIGINS explicitly.
		allowedOrigins = []string{
			"http://localhost:3001", "http://127.0.0.1:3001",
			"http://localhost:3000", "http://127.0.0.1:3000",
		}
	}
	return Config{
		MCPPublicURL:   strings.TrimRight(serviceruntime.Env("TOKAMAK_MCP_PUBLIC_URL", ""), "/"),
		HTTPPort:       serviceruntime.IntEnv("HTTP_PORT", 8080),
		MetricsPort:    serviceruntime.IntEnv("METRICS_PORT", 9092),
		CoreURL:        serviceruntime.Env("TOKAMAK_CORE_URL", "http://tokamak-core:8090"),
		AuthURL:        serviceruntime.Env("TOKAMAK_AUTH_URL", "http://tokamak-auth:8092"),
		BillingURL:     serviceruntime.Env("TOKAMAK_BILLING_URL", ""),
		AllowedOrigins: allowedOrigins,
		CORSStrict:     strictBoolEnv("GATEWAY_CORS_STRICT", false, &issues),

		ReadHeaderTimeout: durationEnv("GATEWAY_READ_HEADER_TIMEOUT", defaultReadHeaderTimeout),
		ShutdownGrace:     durationEnv("GATEWAY_SHUTDOWN_GRACE", 300*time.Second),

		ResponseHeaderTimeout: responseHeaderTimeout(),
		// The inference ceiling DEFAULTS to the older, documented
		// GATEWAY_RESPONSE_HEADER_TIMEOUT rather than to a fresh literal.
		// Splitting one global first-byte timeout into per-class ones must not
		// quietly turn the variable operators already tune into a no-op: an
		// operator who set it to 90s would have kept getting 5m with no way to
		// tell the setting had stopped working.
		TimeoutInference: durationEnv("GATEWAY_TIMEOUT_INFERENCE", responseHeaderTimeout()),
		TimeoutControl:   durationEnv("GATEWAY_TIMEOUT_CONTROL", 30*time.Second),

		AuthTimeout: durationEnv("GATEWAY_AUTH_TIMEOUT", defaultAuthTimeout),

		MaxBodyDefault:   bytesEnv("GATEWAY_MAX_BODY_DEFAULT", 10<<20),
		MaxBodyInference: bytesEnv("GATEWAY_MAX_BODY_INFERENCE", 32<<20),
		MaxBodyUpload:    bytesEnv("GATEWAY_MAX_BODY_UPLOAD", 256<<20),
		MaxBodyIngest:    bytesEnv("GATEWAY_MAX_BODY_INGEST", 4<<20),

		ReadyzPeers: readyzPeers(),

		RateLimitMode:       parseRateLimitMode(checkedEnumEnv("GATEWAY_RATELIMIT_MODE", "off", []string{"off", "observe", "enforce"}, &issues)),
		RateLimitFailOpen:   !strings.EqualFold(checkedEnumEnv("GATEWAY_RATELIMIT_FAIL_MODE", "open", []string{"open", "closed"}, &issues), "closed"),
		RLAnonIPRPM:         intEnv("GATEWAY_RL_ANON_IP_RPM", 60),
		RLKeyInferenceRPM:   intEnv("GATEWAY_RL_KEY_INFERENCE_RPM", 600),
		RLKeyInferenceBurst: intEnv("GATEWAY_RL_KEY_INFERENCE_BURST", 60),
		RLKeyManagementRPM:  intEnv("GATEWAY_RL_KEY_MANAGEMENT_RPM", 120),
		RLSessionRPM:        intEnv("GATEWAY_RL_SESSION_RPM", 600),
		RLOrgRPM:            intEnv("GATEWAY_RL_ORG_RPM", 3000),
		RLBillingMutateRPM:  intEnv("GATEWAY_RL_BILLING_MUTATION_RPM", 20),
		RLIngestKeyRPM:      intEnv("GATEWAY_RL_INGEST_KEY_RPM", 1200),
		RLAuthFailIPRPM:     intEnv("GATEWAY_RL_AUTHFAIL_IP_RPM", 20),

		NotFoundLimitMode: parseRateLimitMode(checkedEnumEnv("GATEWAY_NOTFOUND_LIMIT_MODE", "observe", []string{"off", "observe", "enforce"}, &issues)),
		RLKeyNotFoundRPM:  intEnv("GATEWAY_RL_KEY_NOTFOUND_RPM", 120),

		MaxInflight:          intEnv("GATEWAY_MAX_INFLIGHT", 2000),
		MaxInflightInference: intEnv("GATEWAY_MAX_INFLIGHT_INFERENCE", 500),

		RuntimeConfigEnabled:      boolEnvDefault("GATEWAY_RUNTIME_CONFIG_ENABLED", true),
		RuntimeConfigPollInterval: durationEnv("GATEWAY_RUNTIME_CONFIG_POLL_INTERVAL", 30*time.Second),

		RetryMax:          intEnv("GATEWAY_RETRY_MAX", 2),
		DisableBreaker:    !boolEnvDefault("GATEWAY_BREAKER_ENABLED", true),
		BreakerErrorRatio: floatEnv("GATEWAY_BREAKER_ERROR_RATIO", 0.5),

		TrustedProxies:         splitAndTrimCSV(serviceruntime.Env("GATEWAY_TRUSTED_PROXIES", "")),
		DisableSecurityHeaders: !boolEnvDefault("GATEWAY_SECURITY_HEADERS", true),
		HSTSMaxAge:             intEnv("GATEWAY_HSTS_MAX_AGE", 0),
		IPAllow:                splitAndTrimCSV(serviceruntime.Env("GATEWAY_IP_ALLOW", "")),
		IPDeny:                 splitAndTrimCSV(serviceruntime.Env("GATEWAY_IP_DENY", "")),

		PolicyUnmatched: parseUnmatchedMode(checkedEnumEnv("GATEWAY_POLICY_UNMATCHED", "authenticated", []string{"authenticated", "warn", "deny"}, &issues)),

		RequirePersistentKey: strictBoolEnv("GATEWAY_REQUIRE_PERSISTENT_KEY", false, &issues),
		Issues:               issues,
	}
}

// readyzPeers returns the peers whose reachability gates /readyz.
//
// Billing is deliberately absent from the default: the gateway mounts its
// routes only when TOKAMAK_BILLING_URL is set, and a billing outage must
// degrade ONE route family rather than removing the instance from the load
// balancer and taking the whole public API with it.
func readyzPeers() []string {
	peers := splitAndTrimCSV(serviceruntime.Env("GATEWAY_READYZ_PEERS", ""))
	if len(peers) == 0 {
		return []string{"core", "auth"}
	}
	return peers
}

// splitAndTrimCSV splits a comma-separated env value into trimmed,
// non-empty entries.
func splitAndTrimCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// durationEnv reads a Go duration (e.g. "90s", "5m"). An unparseable or
// negative value logs and falls back rather than failing boot: a typo in
// one tuning knob must not take the public listener down.
func durationEnv(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(serviceruntime.Env(name, ""))
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Warn().Str("var", name).Str("value", raw).Dur("using", fallback).Msg("invalid duration; using default")
		return fallback
	}
	return d
}

// bytesEnv reads a byte size: a plain integer, or a value suffixed with
// KB/MB/GB (decimal) or KiB/MiB/GiB (binary).
func bytesEnv(name string, fallback int64) int64 {
	raw := strings.TrimSpace(serviceruntime.Env(name, ""))
	if raw == "" {
		return fallback
	}
	n, err := parseBytes(raw)
	if err != nil || n < 0 {
		log.Warn().Str("var", name).Str("value", raw).Int64("using", fallback).Msg("invalid byte size; using default")
		return fallback
	}
	return n
}

func parseBytes(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	upper := strings.ToUpper(s)
	multipliers := []struct {
		suffix string
		mult   int64
	}{
		{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30},
		{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000},
		{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30},
	}
	for _, m := range multipliers {
		if strings.HasSuffix(upper, m.suffix) {
			num := strings.TrimSpace(upper[:len(upper)-len(m.suffix)])
			v, err := strconv.ParseInt(num, 10, 64)
			if err != nil {
				return 0, err
			}
			return v * m.mult, nil
		}
	}
	v, err := strconv.ParseInt(upper, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse bytes %q: %w", raw, err)
	}
	return v, nil
}

func floatEnv(name string, fallback float64) float64 {
	raw := strings.TrimSpace(serviceruntime.Env(name, ""))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	// ParseFloat accepts "NaN" and "Inf". NaN is the dangerous one: every
	// comparison against it is false, so it passes a `<= 0` guard, passes a
	// `> 1` clamp, and then makes the breaker's `ratio >= threshold` test
	// never fire — a breaker silently disabled by a value that looked valid.
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		log.Warn().Str("var", name).Str("value", raw).Float64("using", fallback).Msg("invalid ratio; using default")
		return fallback
	}
	return v
}

// strictBool parses a boolean that gates security posture. An unrecognized
// value is recorded as a configuration ERROR rather than silently answering
// "false", because for these settings false is the permissive answer and a
// typo would hand the operator the opposite of their intent.
// checkedEnum reads a documented enum and records an issue for any value
// outside it.
//
// The same trap as the booleans, one level up: each of these enums has a
// PERMISSIVE member as its default, so `GATEWAY_RATELIMIT_MODE=enfore`
// silently selected "off" and any fail-mode typo silently selected "open".
// The generated catalog types them as free-form strings, so nothing
// downstream catches it either.
func checkedEnumEnv(name, fallback string, allowed []string, issues *[]string) string {
	raw := strings.TrimSpace(serviceruntime.Env(name, ""))
	if raw == "" {
		return fallback
	}
	for _, a := range allowed {
		if strings.EqualFold(raw, a) {
			return raw
		}
	}
	*issues = append(*issues, fmt.Sprintf("%s: %q is not one of %s", name, raw, strings.Join(allowed, ", ")))
	return fallback
}

func strictBoolEnv(name string, fallback bool, issues *[]string) bool {
	raw := strings.ToLower(strings.TrimSpace(serviceruntime.Env(name, "")))
	switch raw {
	case "":
		return fallback
	case "1", "t", "true", "yes", "y", "on":
		return true
	case "0", "f", "false", "no", "n", "off":
		return false
	default:
		*issues = append(*issues, fmt.Sprintf("%s: %q is not a boolean", name, raw))
		return fallback
	}
}

// intEnv is serviceruntime.IntEnv that says so when it falls back. A silent
// fallback on a malformed limit is how a tuning mistake becomes invisible.
//
// A NEGATIVE value falls back too, and that is the more dangerous case of the
// two. Every consumer of these settings treats "> 0" as enabled — the rate
// rules, the retry count, the in-flight ceilings — so Atoi's happy acceptance
// of GATEWAY_RL_ANON_IP_RPM=-60 did not produce a strange limit, it produced
// NO limit, on a service that started and looked configured. Zero keeps its
// documented "disabled" meaning; nothing below it means anything at all.
func intEnv(name string, fallback int) int {
	raw := strings.TrimSpace(serviceruntime.Env(name, ""))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		log.Warn().Str("var", name).Str("value", raw).Int("using", fallback).
			Msg("invalid integer; using the default")
		return fallback
	}
	if v < 0 {
		log.Warn().Str("var", name).Str("value", raw).Int("using", fallback).
			Msg("negative limit; using the default")
		return fallback
	}
	return v
}

// boolEnvDefault is serviceruntime.BoolEnv with a true-by-default variant:
// BoolEnv treats "unset" and "false" identically, which cannot express a
// setting that is on unless explicitly turned off.
func boolEnvDefault(name string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(serviceruntime.Env(name, "")))
	if raw == "" {
		return fallback
	}
	switch raw {
	case "1", "t", "true", "yes", "y", "on":
		return true
	case "0", "f", "false", "no", "n", "off":
		return false
	default:
		// An unrecognized value is a typo, and reading it as "false" is the
		// worst available answer: every caller here negates the result into a
		// Disable* flag, so `GATEWAY_BREAKER_ENABLED=tru` silently turned the
		// circuit breaker off while the service started normally. Falling back
		// to the DEFAULT keeps the protective value — the same reasoning that
		// made these flags negative in the first place.
		log.Warn().Str("var", name).Str("value", raw).Bool("using", fallback).
			Msg("unrecognized boolean value; using the default")
		return fallback
	}
}

// responseHeaderTimeout returns the core-proxy first-byte timeout —
// GATEWAY_RESPONSE_HEADER_TIMEOUT (Go duration, e.g. "90s", "5m"),
// defaulting to 5m to accommodate non-streaming LLM generations.
func responseHeaderTimeout() time.Duration {
	d := durationEnv("GATEWAY_RESPONSE_HEADER_TIMEOUT", 5*time.Minute)
	if d <= 0 {
		return 5 * time.Minute
	}
	return d
}

// normalize fills zero-valued fields with the same defaults LoadConfig
// applies.
//
// It exists because Config is a plain struct that tests and future callers
// construct as a literal, and a zero value there would otherwise mean
// "unlimited body", "no upstream timeout" or "no burst" — silently
// disabling exactly the protections this type carries. Normalising at
// router construction makes the safe value the default in every path, not
// just the environment-loading one.
func (c Config) normalize() Config {
	if c.ReadHeaderTimeout <= 0 {
		c.ReadHeaderTimeout = defaultReadHeaderTimeout
	}
	// These no longer come from the environment, so normalize is where they
	// are applied — including to a Config literal built by a test.
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = defaultReadTimeout
	}
	c.WriteTimeout = defaultWriteTimeout
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = defaultIdleTimeout
	}
	if c.MaxHeaderBytes <= 0 {
		c.MaxHeaderBytes = defaultMaxHeaderBytes
	}
	if c.ShutdownDrainDelay <= 0 {
		c.ShutdownDrainDelay = defaultDrainDelay
	}
	if c.ShutdownGrace <= 0 {
		c.ShutdownGrace = 300 * time.Second
	}
	if c.ResponseHeaderTimeout <= 0 {
		c.ResponseHeaderTimeout = 5 * time.Minute
	}
	if c.UpstreamConnectTimeout <= 0 {
		c.UpstreamConnectTimeout = defaultConnectTimeout
	}
	// Follows ResponseHeaderTimeout (normalized just above) so the legacy
	// variable keeps driving the inference ceiling.
	if c.TimeoutInference <= 0 {
		c.TimeoutInference = c.ResponseHeaderTimeout
	}
	if c.TimeoutControl <= 0 {
		c.TimeoutControl = 30 * time.Second
	}
	// Billing shares the control-plane ceiling. Both are same-cluster
	// request/response latencies with the same shape; a second knob that is
	// always set to the same value is a knob that only exists to be set
	// wrong.
	if c.TimeoutBilling <= 0 {
		c.TimeoutBilling = c.TimeoutControl
	}
	if c.AuthTimeout <= 0 {
		c.AuthTimeout = defaultAuthTimeout
	}
	if c.AuthMaxIdleConnsPerHost <= 0 {
		c.AuthMaxIdleConnsPerHost = defaultAuthIdleConns
	}
	if c.AuthMaxConnsPerHost <= 0 {
		c.AuthMaxConnsPerHost = defaultAuthMaxConns
	}
	if c.AuthIdleConnTimeout <= 0 {
		c.AuthIdleConnTimeout = defaultAuthIdleTimeout
	}
	if c.MaxBodyDefault <= 0 {
		c.MaxBodyDefault = 10 << 20
	}
	if c.MaxBodyInference <= 0 {
		c.MaxBodyInference = 32 << 20
	}
	if c.MaxBodyUpload <= 0 {
		c.MaxBodyUpload = 256 << 20
	}
	if c.MaxBodyIngest <= 0 {
		c.MaxBodyIngest = 4 << 20
	}
	if c.ScopePeekBytes <= 0 {
		c.ScopePeekBytes = defaultScopePeekBytes
	}
	// The peek must never exceed the smallest body ceiling, or the peek read
	// trips MaxBytesReader before it finishes and the scope resolver has to
	// recover from an error it should never have provoked.
	for _, ceiling := range []int64{c.MaxBodyDefault, c.MaxBodyInference, c.MaxBodyUpload, c.MaxBodyIngest} {
		if ceiling > 0 && ceiling < c.ScopePeekBytes {
			c.ScopePeekBytes = ceiling
		}
	}
	if len(c.ReadyzPeers) == 0 {
		c.ReadyzPeers = []string{"core", "auth"}
	}
	if c.ReadyzPeerTimeout <= 0 {
		c.ReadyzPeerTimeout = defaultPeerTimeout
	}
	if c.NotFoundLimitMode == "" {
		c.NotFoundLimitMode = rateLimitOff
	}
	if c.RateLimitMode == "" {
		c.RateLimitMode = rateLimitOff
	}
	if c.RateLimitMaxKeys <= 0 {
		c.RateLimitMaxKeys = defaultRateLimitKeys
	}
	// acquire() treats a zero ceiling as unlimited, so a Config literal that
	// omits these disables both pools — the same zero-value trap the Disable*
	// flags exist to avoid.
	if c.MaxInflight <= 0 {
		c.MaxInflight = 2000
	}
	if c.MaxInflightInference <= 0 {
		c.MaxInflightInference = 500
	}
	// A very short interval turns a console the operators open once a week
	// into steady load on core's settings table, and buys nothing: the
	// delivery is eventually-consistent by design and the console says so.
	// Floor rather than reject — an over-eager interval is a tuning mistake,
	// not a reason to refuse to start.
	if c.RuntimeConfigPollInterval < minRuntimeConfigPollInterval {
		if c.RuntimeConfigPollInterval > 0 {
			log.Warn().
				Dur("configured", c.RuntimeConfigPollInterval).
				Dur("using", minRuntimeConfigPollInterval).
				Msg("GATEWAY_RUNTIME_CONFIG_POLL_INTERVAL below the floor; using the floor")
		}
		c.RuntimeConfigPollInterval = minRuntimeConfigPollInterval
	}
	// failures/total can never exceed 1, so a ratio above it is not a
	// stricter setting — it is a breaker that can never open, silently. Clamp
	// rather than reject: this is a tuning knob, and taking the public
	// listener down over it would be a worse answer than running with the
	// strictest value the arithmetic admits.
	if math.IsNaN(c.BreakerErrorRatio) || math.IsInf(c.BreakerErrorRatio, 0) || c.BreakerErrorRatio <= 0 {
		c.BreakerErrorRatio = 0.5
	}
	if c.BreakerErrorRatio > 1 {
		log.Warn().
			Float64("configured", c.BreakerErrorRatio).
			Msg("GATEWAY_BREAKER_ERROR_RATIO above 1 can never trip; clamping to 1")
		c.BreakerErrorRatio = 1
	}
	if c.BreakerMinRequests <= 0 {
		c.BreakerMinRequests = defaultBreakerMinReqs
	}
	if c.BreakerOpenFor <= 0 {
		c.BreakerOpenFor = defaultBreakerOpenFor
	}
	if c.RetryBackoffBase <= 0 {
		c.RetryBackoffBase = defaultRetryBackoff
	}
	if c.PolicyUnmatched == "" {
		c.PolicyUnmatched = unmatchedAuthenticated
	}
	return c
}

// active reports whether the limiter should run at all. The zero value of
// rateLimitMode is the empty string, which must mean "off" — comparing
// against rateLimitOff alone would leave a Config literal with limiting
// silently half-enabled.
func (m rateLimitMode) active() bool {
	return m == rateLimitObserve || m == rateLimitEnforce
}
