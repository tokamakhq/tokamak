package server

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A Config literal must never mean "unlimited body, no timeout, no burst".
func TestNormalize_ZeroValueGetsSafeDefaults(t *testing.T) {
	cfg := Config{}.normalize()

	if cfg.ReadHeaderTimeout <= 0 {
		t.Fatal("ReadHeaderTimeout must default; it is the slow-loris guard")
	}
	if cfg.MaxBodyDefault <= 0 || cfg.MaxBodyInference <= 0 || cfg.MaxBodyIngest <= 0 {
		t.Fatal("body ceilings must default to a finite value")
	}
	if cfg.ScopePeekBytes <= 0 {
		t.Fatal("scope peek must be bounded")
	}
	if cfg.AuthTimeout <= 0 {
		t.Fatal("the auth hop must have a timeout")
	}
	if cfg.AuthMaxIdleConnsPerHost < 200 {
		t.Fatalf("auth pool must not fall back to the default transport's 2, got %d", cfg.AuthMaxIdleConnsPerHost)
	}
	if cfg.RateLimitMode.active() {
		t.Fatal("rate limiting must be off unless explicitly enabled")
	}
	if cfg.DisableSecurityHeaders || cfg.DisableBreaker || cfg.DisableRateLimitHeaders {
		t.Fatal("protections must be on in the zero value")
	}
	if len(cfg.ReadyzPeers) != 2 {
		t.Fatalf("readiness must default to core+auth, got %v", cfg.ReadyzPeers)
	}
	if cfg.PolicyUnmatched != unmatchedAuthenticated {
		t.Fatalf("unmatched policy default changed to %q", cfg.PolicyUnmatched)
	}
}

// WriteTimeout is a deadline on the whole response: any non-zero default
// would truncate SSE streams and long generations.
func TestNormalize_WriteTimeoutStaysZero(t *testing.T) {
	if got := (Config{}.normalize()).WriteTimeout; got != 0 {
		t.Fatalf("WriteTimeout defaulted to %v; it must stay 0 or SSE breaks", got)
	}
}

func TestNormalize_DoesNotOverrideExplicitValues(t *testing.T) {
	cfg := Config{
		ReadHeaderTimeout: time.Second,
		MaxBodyDefault:    1,
		AuthTimeout:       2 * time.Second,
		ReadyzPeers:       []string{"core"},
	}.normalize()

	if cfg.ReadHeaderTimeout != time.Second {
		t.Fatal("explicit ReadHeaderTimeout overridden")
	}
	if cfg.MaxBodyDefault != 1 {
		t.Fatal("explicit MaxBodyDefault overridden")
	}
	if cfg.AuthTimeout != 2*time.Second {
		t.Fatal("explicit AuthTimeout overridden")
	}
	if len(cfg.ReadyzPeers) != 1 {
		t.Fatal("explicit peer list overridden")
	}
}

func TestParseBytes(t *testing.T) {
	cases := map[string]int64{
		"1024":  1024,
		"1KiB":  1024,
		"10MiB": 10 << 20,
		"1GiB":  1 << 30,
		"1KB":   1000,
		"2MB":   2000000,
		"4M":    4 << 20,
		" 512 ": 512,
	}
	for in, want := range cases {
		got, err := parseBytes(in)
		if err != nil {
			t.Fatalf("parseBytes(%q): %v", in, err)
		}
		if got != want {
			t.Fatalf("parseBytes(%q) = %d want %d", in, got, want)
		}
	}
	if _, err := parseBytes("banana"); err == nil {
		t.Fatal("expected an error for a non-numeric value")
	}
}

func TestBoolEnvDefault(t *testing.T) {
	t.Setenv("GW_TEST_BOOL", "")
	if !boolEnvDefault("GW_TEST_BOOL", true) {
		t.Fatal("unset must fall back to the default, not to false")
	}
	t.Setenv("GW_TEST_BOOL", "false")
	if boolEnvDefault("GW_TEST_BOOL", true) {
		t.Fatal("explicit false must win over a true default")
	}
	t.Setenv("GW_TEST_BOOL", "on")
	if !boolEnvDefault("GW_TEST_BOOL", false) {
		t.Fatal("'on' should parse as true")
	}
}

func TestDurationEnv_InvalidFallsBackWithoutFailing(t *testing.T) {
	t.Setenv("GW_TEST_DUR", "not-a-duration")
	if got := durationEnv("GW_TEST_DUR", 7*time.Second); got != 7*time.Second {
		t.Fatalf("got %v; a typo in one knob must not take the listener down", got)
	}
	t.Setenv("GW_TEST_DUR", "90s")
	if got := durationEnv("GW_TEST_DUR", time.Second); got != 90*time.Second {
		t.Fatalf("got %v", got)
	}
}

func TestLoadConfig_Defaults(t *testing.T) {
	t.Setenv("CORS_ALLOWED_ORIGINS", "")
	t.Setenv("GATEWAY_RATELIMIT_MODE", "")
	cfg := LoadConfig()

	if cfg.HTTPPort != 8080 || cfg.MetricsPort != 9092 {
		t.Fatalf("ports changed: %d/%d", cfg.HTTPPort, cfg.MetricsPort)
	}
	if cfg.BillingURL != "" {
		t.Fatal("billing must stay unmounted unless TOKAMAK_BILLING_URL is set")
	}
	if cfg.RateLimitMode != rateLimitOff {
		t.Fatalf("rate limiting must default off, got %q", cfg.RateLimitMode)
	}
	if cfg.ResponseHeaderTimeout != 5*time.Minute {
		t.Fatalf("inference first-byte ceiling changed: %v", cfg.ResponseHeaderTimeout)
	}
}

func TestLoadConfig_ReadsNewKnobs(t *testing.T) {
	t.Setenv("GATEWAY_RATELIMIT_MODE", "enforce")
	t.Setenv("GATEWAY_MAX_BODY_INFERENCE", "8MiB")
	t.Setenv("GATEWAY_READ_HEADER_TIMEOUT", "3s")
	t.Setenv("GATEWAY_TRUSTED_PROXIES", "10.0.0.0/8, 192.168.0.0/16")
	t.Setenv("GATEWAY_POLICY_UNMATCHED", "deny")
	t.Setenv("GATEWAY_READYZ_PEERS", "core")

	cfg := LoadConfig()
	if cfg.RateLimitMode != rateLimitEnforce {
		t.Fatalf("mode: %q", cfg.RateLimitMode)
	}
	if cfg.MaxBodyInference != 8<<20 {
		t.Fatalf("body: %d", cfg.MaxBodyInference)
	}
	if cfg.ReadHeaderTimeout != 3*time.Second {
		t.Fatalf("timeout: %v", cfg.ReadHeaderTimeout)
	}
	if len(cfg.TrustedProxies) != 2 {
		t.Fatalf("proxies: %v", cfg.TrustedProxies)
	}
	if cfg.PolicyUnmatched != unmatchedDeny {
		t.Fatalf("unmatched: %q", cfg.PolicyUnmatched)
	}
	if len(cfg.ReadyzPeers) != 1 || cfg.ReadyzPeers[0] != "core" {
		t.Fatalf("peers: %v", cfg.ReadyzPeers)
	}
}

// Splitting one global first-byte timeout into per-class ones must not turn
// the variable operators already tune into a no-op.
func TestLoadConfig_LegacyResponseHeaderTimeoutDrivesInference(t *testing.T) {
	t.Setenv("GATEWAY_RESPONSE_HEADER_TIMEOUT", "90s")
	t.Setenv("GATEWAY_TIMEOUT_INFERENCE", "")

	cfg := LoadConfig()
	if cfg.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("legacy var not read: %v", cfg.ResponseHeaderTimeout)
	}
	if cfg.TimeoutInference != 90*time.Second {
		t.Fatalf("inference ceiling ignored the legacy variable: %v", cfg.TimeoutInference)
	}
	if got := cfg.normalize().upstreamTimeout(classInference); got != 90*time.Second {
		t.Fatalf("transport would use %v", got)
	}
}

func TestLoadConfig_ExplicitInferenceTimeoutWins(t *testing.T) {
	t.Setenv("GATEWAY_RESPONSE_HEADER_TIMEOUT", "90s")
	t.Setenv("GATEWAY_TIMEOUT_INFERENCE", "4m")
	if got := LoadConfig().TimeoutInference; got != 4*time.Minute {
		t.Fatalf("got %v want 4m", got)
	}
}

// acquire() reads a zero ceiling as unlimited, so normalize must fill them.
func TestNormalize_ConcurrencyCeilingsDefault(t *testing.T) {
	cfg := Config{}.normalize()
	if cfg.MaxInflight <= 0 || cfg.MaxInflightInference <= 0 {
		t.Fatalf("concurrency ceilings left unlimited: %d/%d", cfg.MaxInflight, cfg.MaxInflightInference)
	}
	l := newConcurrencyLimiter(cfg)
	if l.global.Load() <= 0 || l.inference.Load() <= 0 {
		t.Fatal("limiter built from a normalized Config must be bounded")
	}
}

// serve() reads ShutdownGrace and MaxHeaderBytes straight out of Config, so
// an explicit zero there disables the listener protections entirely. Run
// normalizes once up front; this pins that the normalized values are usable
// and that normalizing twice changes nothing.
func TestNormalize_IsIdempotentAndProtectsListenerFields(t *testing.T) {
	raw := Config{ShutdownGrace: 0, MaxHeaderBytes: 0, ReadHeaderTimeout: 0}
	once := raw.normalize()
	twice := once.normalize()

	if once.ShutdownGrace <= 0 {
		t.Fatal("a zero grace window would force-close in-flight requests immediately")
	}
	if once.MaxHeaderBytes <= 0 {
		t.Fatal("a zero header limit disables the header-bomb ceiling")
	}
	if once.ReadHeaderTimeout <= 0 {
		t.Fatal("a zero header timeout disables the slow-loris guard")
	}
	if !reflect.DeepEqual(once, twice) {
		t.Fatal("normalize must be idempotent; Run and NewRouter both call it")
	}
}

// failures/total can never exceed 1, so a ratio above it is not stricter —
// it is a breaker that can never open.
func TestNormalize_ClampsBreakerRatioAboveOne(t *testing.T) {
	if got := (Config{BreakerErrorRatio: 2}.normalize()).BreakerErrorRatio; got != 1 {
		t.Fatalf("got %v want 1", got)
	}
	if got := (Config{BreakerErrorRatio: 0.25}.normalize()).BreakerErrorRatio; got != 0.25 {
		t.Fatalf("a valid ratio must survive, got %v", got)
	}
	if got := (Config{}.normalize()).BreakerErrorRatio; got != 0.5 {
		t.Fatalf("default changed: %v", got)
	}
}

// Every comparison against NaN is false, so it slips past a `<= 0` guard and
// a `> 1` clamp, then makes the breaker's ratio test never fire — a breaker
// silently disabled by a value that parsed cleanly.
func TestFloatEnv_RejectsNonFinite(t *testing.T) {
	for _, raw := range []string{"NaN", "nan", "Inf", "+Inf", "-Inf"} {
		t.Setenv("GW_TEST_RATIO", raw)
		if got := floatEnv("GW_TEST_RATIO", 0.5); got != 0.5 {
			t.Fatalf("floatEnv(%q) = %v; must fall back", raw, got)
		}
	}
	t.Setenv("GW_TEST_RATIO", "0.25")
	if got := floatEnv("GW_TEST_RATIO", 0.5); got != 0.25 {
		t.Fatalf("a valid ratio must survive, got %v", got)
	}
}

func TestNormalize_RejectsNaNBreakerRatio(t *testing.T) {
	cfg := Config{BreakerErrorRatio: math.NaN()}.normalize()
	if math.IsNaN(cfg.BreakerErrorRatio) {
		t.Fatal("a NaN ratio reached the breaker; its comparison would never trip")
	}
	if cfg.BreakerErrorRatio != 0.5 {
		t.Fatalf("got %v want the 0.5 default", cfg.BreakerErrorRatio)
	}
}

func TestLoadConfig_NaNRatioFallsBack(t *testing.T) {
	t.Setenv("GATEWAY_BREAKER_ERROR_RATIO", "NaN")
	if got := LoadConfig().BreakerErrorRatio; math.IsNaN(got) || got != 0.5 {
		t.Fatalf("got %v want 0.5", got)
	}
}

// The eighth instance of one defect class: a typo that reads as "false"
// hands the operator the opposite of their intent. For settings where false
// is the permissive answer, that must be an error, not a default.
func TestStrictBool_UnrecognizedValueIsAConfigError(t *testing.T) {
	t.Setenv("GATEWAY_REQUIRE_PERSISTENT_KEY", "ture")
	cfg := LoadConfig()
	if len(cfg.Issues) == 0 {
		t.Fatal("a malformed security boolean must be recorded as a config error")
	}
	if !strings.Contains(strings.Join(cfg.Issues, ";"), "GATEWAY_REQUIRE_PERSISTENT_KEY") {
		t.Fatalf("the issue should name the variable: %v", cfg.Issues)
	}
}

func TestStrictBool_ValidValuesParse(t *testing.T) {
	for raw, want := range map[string]bool{
		"true": true, "on": true, "1": true, "YES": true,
		"false": false, "off": false, "0": false, "no": false,
	} {
		t.Setenv("GATEWAY_CORS_STRICT", raw)
		cfg := LoadConfig()
		if len(cfg.Issues) != 0 {
			t.Fatalf("%q should parse cleanly, got %v", raw, cfg.Issues)
		}
		if cfg.CORSStrict != want {
			t.Fatalf("%q parsed as %v want %v", raw, cfg.CORSStrict, want)
		}
	}
}

func TestNewRouter_RefusesUnparseableConfig(t *testing.T) {
	_, err := NewRouter(Config{
		CoreURL: "http://core:8090", AuthURL: "http://auth:8092",
		Issues: []string{"GATEWAY_CORS_STRICT: \"ture\" is not a boolean"},
	}, testMinter(t), testJWKS(t))
	if err == nil {
		t.Fatal("NewRouter must refuse to build on an unparseable setting")
	}
}

// A typo in a Disable* source must keep the PROTECTION on, never turn it off.
func TestBoolEnvDefault_TypoKeepsTheProtectiveValue(t *testing.T) {
	t.Setenv("GATEWAY_BREAKER_ENABLED", "tru")
	if cfg := LoadConfig(); cfg.DisableBreaker {
		t.Fatal("a typo in GATEWAY_BREAKER_ENABLED silently disabled the circuit breaker")
	}
	t.Setenv("GATEWAY_SECURITY_HEADERS", "yep")
	if cfg := LoadConfig(); cfg.DisableSecurityHeaders {
		t.Fatal("a typo in GATEWAY_SECURITY_HEADERS silently dropped the security headers")
	}
	// An explicit, well-formed "false" must still disable.
	t.Setenv("GATEWAY_BREAKER_ENABLED", "false")
	if cfg := LoadConfig(); !cfg.DisableBreaker {
		t.Fatal("an explicit false must still turn the breaker off")
	}
}

// Each enum has a PERMISSIVE member as its default, so a typo used to
// silently select it: GATEWAY_RATELIMIT_MODE=enfore became "off".
func TestCheckedEnum_TypoIsAConfigError(t *testing.T) {
	for _, c := range []struct{ name, bad string }{
		{"GATEWAY_RATELIMIT_MODE", "enfore"},
		{"GATEWAY_RATELIMIT_FAIL_MODE", "clsoed"},
		{"GATEWAY_POLICY_UNMATCHED", "dney"},
	} {
		t.Setenv(c.name, c.bad)
		cfg := LoadConfig()
		if len(cfg.Issues) == 0 {
			t.Fatalf("%s=%s must be recorded as a config error, not silently permissive", c.name, c.bad)
		}
		t.Setenv(c.name, "")
	}
}

func TestCheckedEnum_ValidValuesParse(t *testing.T) {
	t.Setenv("GATEWAY_RATELIMIT_MODE", "enforce")
	t.Setenv("GATEWAY_RATELIMIT_FAIL_MODE", "closed")
	t.Setenv("GATEWAY_POLICY_UNMATCHED", "deny")
	cfg := LoadConfig()
	if len(cfg.Issues) != 0 {
		t.Fatalf("valid enums must parse cleanly: %v", cfg.Issues)
	}
	if cfg.RateLimitMode != rateLimitEnforce || cfg.RateLimitFailOpen || cfg.PolicyUnmatched != unmatchedDeny {
		t.Fatalf("enum values did not reach Config: %+v", cfg.RateLimitMode)
	}
}

// Splitting the global first-byte timeout must not defeat the legacy
// variable in the deployment that actually sets it.
func TestLoadConfig_ComposeStyleLegacyTimeoutStillWins(t *testing.T) {
	t.Setenv("GATEWAY_RESPONSE_HEADER_TIMEOUT", "10m")
	t.Setenv("GATEWAY_TIMEOUT_INFERENCE", "")
	if got := LoadConfig().TimeoutInference; got != 10*time.Minute {
		t.Fatalf("got %v want 10m — an operator's tuned timeout must survive", got)
	}
}

// Per-class body deadlines only reach requests that get to the body
// middleware. CORS answers every OPTIONS first and health probes skip it, so
// a server-level backstop is what stops a slow drip holding a goroutine.
func TestNormalize_ReadTimeoutIsABackstop(t *testing.T) {
	cfg := Config{}.normalize()
	if cfg.ReadTimeout <= 0 {
		t.Fatal("a zero ReadTimeout leaves OPTIONS and health paths with no deadline at all")
	}
	if cfg.ReadTimeout < cfg.TimeoutInference {
		t.Fatalf("backstop %v is tighter than the inference ceiling %v; it would truncate legitimate uploads",
			cfg.ReadTimeout, cfg.TimeoutInference)
	}
	if cfg.WriteTimeout != 0 {
		t.Fatalf("WriteTimeout became %v; it bounds the RESPONSE and truncates streams", cfg.WriteTimeout)
	}
}

// Atoi accepts a negative number happily, and every consumer of these
// settings treats "> 0" as enabled — the rate rules, the retry count, the
// in-flight ceilings. So GATEWAY_RL_ANON_IP_RPM=-60 did not produce a strange
// limit, it produced NO limit, on a service that started and looked
// configured. Zero keeps its documented "disabled" meaning; below it means
// nothing at all.
func TestIntEnv_NegativeLimitFallsBackToTheDefault(t *testing.T) {
	t.Setenv("GATEWAY_RL_ANON_IP_RPM", "-60")
	t.Setenv("GATEWAY_RETRY_MAX", "-1")
	t.Setenv("GATEWAY_MAX_INFLIGHT", "-1")

	cfg := LoadConfig()

	if cfg.RLAnonIPRPM <= 0 {
		t.Fatalf("RLAnonIPRPM is %d; a negative value silently disabled the anonymous limit", cfg.RLAnonIPRPM)
	}
	if cfg.RetryMax <= 0 {
		t.Fatalf("RetryMax is %d; a negative value silently disabled retries", cfg.RetryMax)
	}
	if cfg.MaxInflight <= 0 {
		t.Fatalf("MaxInflight is %d; a negative value silently removed the in-flight ceiling", cfg.MaxInflight)
	}
}

// Zero still means what it documents: off.
func TestIntEnv_ZeroStillDisables(t *testing.T) {
	t.Setenv("GATEWAY_RL_ANON_IP_RPM", "0")
	t.Setenv("GATEWAY_RETRY_MAX", "0")

	cfg := LoadConfig()

	if cfg.RLAnonIPRPM != 0 {
		t.Fatalf("RLAnonIPRPM is %d; an explicit 0 must disable the rule", cfg.RLAnonIPRPM)
	}
	if cfg.RetryMax != 0 {
		t.Fatalf("RetryMax is %d; an explicit 0 must disable retries", cfg.RetryMax)
	}
}
