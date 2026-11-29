package server

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/rs/zerolog/log"
)

// trafficSettings is the hot-swappable half of Config: the rate-limit and
// admission-control knobs an operator can retune from the admin console while
// the gateway is serving.
//
// It is a separate type rather than a second Config because the boundary has
// to be explicit. Everything NOT in here is boot-time by decision, not by
// omission: the timeouts and pool sizes are copied into transports and
// breakers at construction, so a "hot" label on them would lie to the
// operator, and the authorization wall must not have a runtime knob at all.
// Adding a field here makes it changeable without a redeploy, which is a
// decision to take deliberately rather than a refactor to drift into.
type trafficSettings struct {
	Mode     rateLimitMode
	FailOpen bool
	// DisableRateLimitHeaders has no environment variable and no console row.
	// It rides along so this snapshot is a complete substitute for Config on
	// every path that used to read one — a field left behind would have to be
	// read from a value-copied Config beside a live snapshot, which is exactly
	// the split-brain this type exists to remove.
	DisableRateLimitHeaders bool

	AnonIPRPM         int
	AuthFailIPRPM     int
	KeyInferenceRPM   int
	KeyInferenceBurst int
	KeyManagementRPM  int
	SessionRPM        int
	OrgRPM            int
	BillingMutateRPM  int
	IngestKeyRPM      int

	MaxInflight          int
	MaxInflightInference int
}

// trafficSource is what the admission and limiting code reads instead of a
// Config value.
//
// Config satisfies it with a VALUE receiver, so every caller that already
// passed a cfg — production paths before the plane exists, and every test that
// builds a Config literal — keeps compiling and keeps its boot-time behaviour.
// *trafficPlane satisfies it by loading the published snapshot, so the same
// handler picks up an admin edit on its next request without being rebuilt.
type trafficSource interface {
	traffic() *trafficSettings
}

func (c Config) traffic() *trafficSettings {
	return &trafficSettings{
		Mode:                    c.RateLimitMode,
		FailOpen:                c.RateLimitFailOpen,
		DisableRateLimitHeaders: c.DisableRateLimitHeaders,
		AnonIPRPM:               c.RLAnonIPRPM,
		AuthFailIPRPM:           c.RLAuthFailIPRPM,
		KeyInferenceRPM:         c.RLKeyInferenceRPM,
		KeyInferenceBurst:       c.RLKeyInferenceBurst,
		KeyManagementRPM:        c.RLKeyManagementRPM,
		SessionRPM:              c.RLSessionRPM,
		OrgRPM:                  c.RLOrgRPM,
		BillingMutateRPM:        c.RLBillingMutateRPM,
		IngestKeyRPM:            c.RLIngestKeyRPM,
		MaxInflight:             c.MaxInflight,
		MaxInflightInference:    c.MaxInflightInference,
	}
}

// Runtime names as the platform-settings catalog spells them. The gateway's
// own environment variables are GATEWAY_*; core stores and delivers them under
// the TOKAMAK_GATEWAY_* runtime name, which is the only name that is unique
// across the four services sharing one settings table.
const (
	rtRateLimitMode        = "TOKAMAK_GATEWAY_RATELIMIT_MODE"
	rtRateLimitFailMode    = "TOKAMAK_GATEWAY_RATELIMIT_FAIL_MODE"
	rtAnonIPRPM            = "TOKAMAK_GATEWAY_RL_ANON_IP_RPM"
	rtAuthFailIPRPM        = "TOKAMAK_GATEWAY_RL_AUTHFAIL_IP_RPM"
	rtKeyInferenceRPM      = "TOKAMAK_GATEWAY_RL_KEY_INFERENCE_RPM"
	rtKeyInferenceBurst    = "TOKAMAK_GATEWAY_RL_KEY_INFERENCE_BURST"
	rtKeyManagementRPM     = "TOKAMAK_GATEWAY_RL_KEY_MANAGEMENT_RPM"
	rtSessionRPM           = "TOKAMAK_GATEWAY_RL_SESSION_RPM"
	rtOrgRPM               = "TOKAMAK_GATEWAY_RL_ORG_RPM"
	rtBillingMutationRPM   = "TOKAMAK_GATEWAY_RL_BILLING_MUTATION_RPM"
	rtIngestKeyRPM         = "TOKAMAK_GATEWAY_RL_INGEST_KEY_RPM"
	rtMaxInflight          = "TOKAMAK_GATEWAY_MAX_INFLIGHT"
	rtMaxInflightInference = "TOKAMAK_GATEWAY_MAX_INFLIGHT_INFERENCE"
)

// intField maps a delivered runtime name to the field it sets. Returning a
// pointer keeps the name list and the assignment in one place: a key added to
// one and forgotten in the other cannot compile.
func (t *trafficSettings) intField(name string) (*int, bool) {
	switch name {
	case rtAnonIPRPM:
		return &t.AnonIPRPM, true
	case rtAuthFailIPRPM:
		return &t.AuthFailIPRPM, true
	case rtKeyInferenceRPM:
		return &t.KeyInferenceRPM, true
	case rtKeyInferenceBurst:
		return &t.KeyInferenceBurst, true
	case rtKeyManagementRPM:
		return &t.KeyManagementRPM, true
	case rtSessionRPM:
		return &t.SessionRPM, true
	case rtOrgRPM:
		return &t.OrgRPM, true
	case rtBillingMutationRPM:
		return &t.BillingMutateRPM, true
	case rtIngestKeyRPM:
		return &t.IngestKeyRPM, true
	case rtMaxInflight:
		return &t.MaxInflight, true
	case rtMaxInflightInference:
		return &t.MaxInflightInference, true
	}
	return nil, false
}

// set applies one delivered value, or reports why it could not.
//
// Every parse failure is an ERROR here, never a silent fallback. The
// environment readers in config.go fall back on a typo because the alternative
// is refusing to boot; this path has a better answer available — keep the
// value the gateway is already running — and the operator who typed it is
// looking at a console that can show them the row was rejected.
func (t *trafficSettings) set(name, raw string) error {
	v := strings.TrimSpace(raw)
	switch name {
	case rtRateLimitMode:
		mode := parseRateLimitMode(v)
		// parseRateLimitMode answers "off" for anything it does not
		// recognize. That is the right answer for an environment variable at
		// boot and the wrong one here: quietly switching enforcement OFF is
		// the opposite of what an operator editing this row can possibly
		// intend, so an unrecognized value keeps the running mode instead.
		if mode == rateLimitOff && !strings.EqualFold(v, "off") {
			return fmt.Errorf("not a rate limit mode: %q", v)
		}
		t.Mode = mode
		return nil
	case rtRateLimitFailMode:
		switch strings.ToLower(v) {
		case "open":
			t.FailOpen = true
		case "closed":
			t.FailOpen = false
		default:
			return fmt.Errorf("not a fail mode: %q", v)
		}
		return nil
	}
	target, ok := t.intField(name)
	if !ok {
		return fmt.Errorf("not a gateway traffic setting")
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fmt.Errorf("not a whole number: %q", v)
	}
	// Negative is rejected rather than clamped for the reason intEnv gives:
	// every consumer treats "> 0" as enabled, so a negative limit does not
	// produce a strange ceiling, it produces NO ceiling.
	if n < 0 {
		return fmt.Errorf("negative limit: %d", n)
	}
	*target = n
	return nil
}

// sanitize applies the same floors normalize() applies at boot, so a delivered
// snapshot can never express a configuration the environment could not.
//
// The in-flight ceilings are the ones that matter. acquire() reads a zero
// limit as UNBOUNDED, which is why normalize() has always rewritten a zero to
// the default; letting a delivered zero through would turn one console edit
// into "remove the admission ceiling", on a service whose whole job is to
// still be up when something upstream is not. The RPM rules keep zero as
// "this dimension is off", which is what their rows say and what rateRule
// already means by it.
func (t *trafficSettings) sanitize() {
	if t.Mode == "" {
		t.Mode = rateLimitOff
	}
	if t.MaxInflight <= 0 {
		t.MaxInflight = 2000
	}
	if t.MaxInflightInference <= 0 {
		t.MaxInflightInference = 500
	}
}

// trafficPlane publishes one immutable trafficSettings snapshot and swaps it
// whole.
//
// Readers never block and never observe a half-applied change: a request that
// starts under one snapshot finishes under it, even if an edit lands
// mid-flight. That matters most where a single request consults several
// dimensions — the refusal a caller is shown has to name a limit that was
// actually in force for them.
type trafficPlane struct {
	// base is the DEPLOYED configuration: what the environment says, after
	// normalize(). Every apply rebuilds from here rather than from the last
	// published snapshot, which is what makes a reset in the console mean
	// "go back to the deployment" instead of "keep whatever was set last".
	base    trafficSettings
	current atomic.Pointer[trafficSettings]

	// The two limiters hold state that cannot live in an immutable snapshot —
	// a bucket map and a pair of in-flight counters — so the plane pokes their
	// mutable knobs on each apply instead.
	limiter     *rateLimiter
	concurrency *concurrencyLimiter
}

func newTrafficPlane(cfg Config, limiter *rateLimiter, concurrency *concurrencyLimiter) *trafficPlane {
	base := *cfg.traffic()
	base.sanitize()
	p := &trafficPlane{base: base, limiter: limiter, concurrency: concurrency}
	published := base
	p.current.Store(&published)
	return p
}

func (p *trafficPlane) traffic() *trafficSettings { return p.current.Load() }

// apply replaces the published snapshot with the deployed baseline plus the
// delivered overrides.
//
// It is a TOTAL replacement rather than a merge with what was published last.
// An override that disappears from the delivered set has been reset in the
// console, and reset has to mean the gateway goes back to its own environment;
// merging would make a reset unobservable until the process restarted, which
// is the redeploy this whole path exists to avoid.
//
// A value that will not parse is dropped on its own, loudly, and the rest of
// the snapshot still applies. One bad row must not cost the operator every
// other change they made in the same edit — and must not cost them the
// baseline either, which is why a rejected key keeps the deployed value rather
// than zeroing the field.
func (p *trafficPlane) apply(overrides map[string]string) {
	next := p.base
	rejected := 0
	for name, raw := range overrides {
		if err := next.set(name, raw); err != nil {
			rejected++
			log.Warn().Str("setting", name).Str("value", raw).Err(err).
				Msg("runtime traffic config: keeping the deployed value for this setting")
		}
	}
	next.sanitize()
	p.current.Store(&next)
	if p.limiter != nil {
		p.limiter.setFailOpen(next.FailOpen)
	}
	if p.concurrency != nil {
		p.concurrency.setLimits(next.MaxInflight, next.MaxInflightInference)
	}
	log.Info().
		Int("overrides", len(overrides)).
		Int("rejected", rejected).
		Str("ratelimit_mode", string(next.Mode)).
		Msg("runtime traffic config: applied")
}
