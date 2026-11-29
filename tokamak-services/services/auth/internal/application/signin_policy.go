package application

import (
	"context"
	"sync"
	"time"
)

// SignInSwitches is one value per Tokamak-served sign-in switch.
type SignInSwitches struct {
	Password   bool `json:"password"`
	EmailCode  bool `json:"email_code"`
	SelfSignup bool `json:"self_signup"`
}

// Get reads a switch by its stored name.
func (s SignInSwitches) Get(key string) bool {
	switch key {
	case "password":
		return s.Password
	case "email_code":
		return s.EmailCode
	case "self_signup":
		return s.SelfSignup
	}
	return false
}

// SignInOverrideSource lists the platform-admin overrides.
type SignInOverrideSource interface {
	ListSignInOverrides(ctx context.Context) (map[string]bool, error)
}

// SignInSwitchReader answers "is this method on right now". Both sign-in
// services consult it on every request, so a console change takes effect
// without a restart.
type SignInSwitchReader interface {
	Effective(ctx context.Context) SignInSwitches
}

// SignInPolicy combines three inputs into what is live:
//
//	capable   what this deployment CAN serve: Keycloak, SMTP and signing
//	          secrets are configured. Env-owned, fixed at boot. A method that
//	          is not capable can never be switched on from the console.
//	defaults  the env switches (PASSWORD_LOGIN_ENABLED and friends).
//	overrides what a platform admin set in the console; absent means "use the
//	          default", so removing an override is a reset to env.
//
//	effective = capable AND (override, else default)
//
// Overrides are read through a short cache. A database error serves the last
// known overrides instead of flipping methods on or off, and a policy that
// has never read them uses the env defaults.
type SignInPolicy struct {
	source   SignInOverrideSource
	defaults SignInSwitches
	capable  SignInSwitches
	reasons  map[string]string
	ttl      time.Duration
	now      func() time.Time

	mu        sync.Mutex
	overrides map[string]bool
	fetched   time.Time
	loaded    bool
}

// NewSignInPolicy builds the policy. ttl <= 0 means 5 seconds.
func NewSignInPolicy(source SignInOverrideSource, defaults, capable SignInSwitches, ttl time.Duration) *SignInPolicy {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	return &SignInPolicy{source: source, defaults: defaults, capable: capable, ttl: ttl, now: time.Now}
}

// SetReasons records, for each switch that is not capable, what the
// deployment is missing. The console shows it next to the disabled toggle.
func (p *SignInPolicy) SetReasons(reasons map[string]string) {
	if p != nil {
		p.reasons = reasons
	}
}

// SignInState is the full picture the console shows.
type SignInState struct {
	Effective SignInSwitches  `json:"effective"`
	Capable   SignInSwitches  `json:"capable"`
	Defaults  SignInSwitches  `json:"defaults"`
	Overrides map[string]bool `json:"overrides"`
	// NotConfigured explains each switch that cannot be turned on here.
	NotConfigured map[string]string `json:"not_configured"`
}

// State returns the live state, with the current overrides.
func (p *SignInPolicy) State(ctx context.Context) SignInState {
	overrides := p.currentOverrides(ctx)
	return SignInState{
		Effective: p.resolve(overrides),
		Capable:   p.capable,
		Defaults:  p.defaults,
		Overrides: overrides,
		NotConfigured: func() map[string]string {
			out := map[string]string{}
			for _, key := range []string{"password", "email_code", "self_signup"} {
				if !p.capable.Get(key) && p.reasons[key] != "" {
					out[key] = p.reasons[key]
				}
			}
			return out
		}(),
	}
}

// Effective implements SignInSwitchReader.
func (p *SignInPolicy) Effective(ctx context.Context) SignInSwitches {
	if p == nil {
		return SignInSwitches{}
	}
	return p.resolve(p.currentOverrides(ctx))
}

// Capable reports what the deployment can serve at all.
func (p *SignInPolicy) Capable() SignInSwitches {
	if p == nil {
		return SignInSwitches{}
	}
	return p.capable
}

// Invalidate drops the cache so the next read sees a write immediately.
func (p *SignInPolicy) Invalidate() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.fetched = time.Time{}
	p.mu.Unlock()
}

func (p *SignInPolicy) resolve(overrides map[string]bool) SignInSwitches {
	pick := func(key string, def, capable bool) bool {
		if !capable {
			return false
		}
		if v, ok := overrides[key]; ok {
			return v
		}
		return def
	}
	return SignInSwitches{
		Password:   pick("password", p.defaults.Password, p.capable.Password),
		EmailCode:  pick("email_code", p.defaults.EmailCode, p.capable.EmailCode),
		SelfSignup: pick("self_signup", p.defaults.SelfSignup, p.capable.SelfSignup),
	}
}

func (p *SignInPolicy) currentOverrides(ctx context.Context) map[string]bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded && p.now().Sub(p.fetched) < p.ttl {
		return copyOverrides(p.overrides)
	}
	if p.source != nil {
		if fresh, err := p.source.ListSignInOverrides(ctx); err == nil {
			p.overrides, p.loaded, p.fetched = fresh, true, p.now()
			return copyOverrides(fresh)
		}
	}
	// Keep serving what was last known; retry on the next call.
	return copyOverrides(p.overrides)
}

func copyOverrides(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
