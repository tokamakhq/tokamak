// Package trafficlimit bounds live inference work independently of API key
// issuance and financial budgets. All replica coordination is a repository port.
package trafficlimit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

type Limit struct {
	Concurrent int64 `json:"concurrent"`
	RPM        int64 `json:"rpm"`
	TPM        int64 `json:"tpm"`
}
type Policy struct {
	Organization Limit `json:"organization"`
	User         Limit `json:"user"`
	Team         Limit `json:"team"`
	Key          Limit `json:"key"`
	Provider     Limit `json:"provider"`
	Account      Limit `json:"account"`
	// Overrides use canonical scope keys, e.g. organization:42 or provider:lab.
	Overrides map[string]Limit `json:"overrides"`
	// Enforce carries the per-refusal kill switches. It is part of the policy
	// rather than a setting of its own because it answers the same question the
	// limits answer — what may be refused — and so it has to be visible, saved
	// and audited in the same place.
	Enforce Enforcement `json:"enforce"`
}

// Enforcement turns off individual refusals that Acquire would otherwise
// return. All three default to ENFORCED.
//
// The fields are named as DISABLES, and that is deliberate rather than
// awkward. These are safety controls, so the failure that must be impossible
// is the one where enforcement comes off by accident: a Policy{} literal in a
// new call site, a truncated request body, a field the JSON did not carry.
// Every one of those produces the zero value, and with this spelling the zero
// value is "enforce everything". An "Enabled bool" spelling would make each of
// those the opposite — admission control silently off, with nothing failing
// and nothing to notice.
//
// Turning a check off stops the REFUSAL, never the ACCOUNTING. Leases, windows
// and cooldown rows are still written while a switch is off, so re-enabling one
// applies immediately against true current state instead of resuming from a
// blind spot.
type Enforcement struct {
	// Cooldown refusals come from an upstream 429 that parked the scope. This
	// is the switch that ends an outage the router is inflicting on itself —
	// the stale-Retry-After case — without waiting for the cooldown to expire.
	DisableCooldown bool `json:"disable_cooldown"`
	// Concurrency and rate refusals come from our OWN limits. Both are also
	// expressible by setting the relevant limits to zero; these switches exist
	// so an operator can suspend enforcement in one action, and restore it in
	// one action, without editing — and having to remember — every scope.
	DisableConcurrency bool `json:"disable_concurrency"`
	DisableRate        bool `json:"disable_rate"`
}

// Upper bounds on an editable limit.
//
// These are SANITY bounds, not policy: they exist because the limits became
// runtime-editable, and a mistyped extra zero in an admin form would otherwise
// lift admission control org-wide the moment it was saved. They are set far
// above any plausible real configuration — the intent is to reject an obvious
// slip, never to argue with an operator about capacity. A deployment that
// genuinely outgrows them should raise them here, in review, which is the same
// conversation this setting used to require for every change.
//
// MaxOverrides bounds the per-scope override map so one edit cannot make the
// stored value unbounded; adminconfig applies its own length cap on top.
const (
	MaxConcurrent = 1_000_000
	MaxRPM        = 10_000_000
	MaxTPM        = 1_000_000_000_000
	MaxOverrides  = 500
)

// The window a single upstream refusal may park a scope for. Cooldown clamps
// to these, so they are the range that actually has an effect — anything the
// caller passes outside it is silently brought back inside.
//
// Exported because INFERENCE_COOLDOWN_MAX is now editable from the admin
// console, and the form must offer the range the service HONOURS. Before this
// was named, the page could have offered hours against a hard 15-minute clamp
// two packages away and reported a saved value that changed nothing.
//
// MinCooldown is not zero: a refusal always parks the scope for at least a
// moment, because a cooldown of no duration is indistinguishable from not
// recording the refusal at all.
const (
	MinCooldown = time.Second
	MaxCooldown = 15 * time.Minute
)

// DefaultPolicy is the policy an empty setting means: the conservative limits
// the service shipped with. Named rather than inlined because it is now three
// things at once — the parse baseline, the "reset to default" target the admin
// page offers, and the fallback when no live source is wired.
//
// A ZERO IN ANY DIMENSION MEANS UNLIMITED, NOT BLOCKED: Acquire only enforces
// a dimension when its limit is above zero. That is why TPM is 0 throughout
// here — token-rate limiting is off by default, not set to reject everything.
func DefaultPolicy() Policy {
	return Policy{
		Organization: Limit{32, 600, 0},
		User:         Limit{8, 120, 0},
		Team:         Limit{16, 300, 0},
		Key:          Limit{4, 60, 0},
		Provider:     Limit{16, 600, 0},
		Account:      Limit{4, 60, 0},
	}
}

func ParsePolicy(raw string) (Policy, error) {
	p := DefaultPolicy()
	if strings.TrimSpace(raw) != "" {
		d := json.NewDecoder(strings.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&p); err != nil {
			return p, err
		}
		var extra any
		if err := d.Decode(&extra); err != io.EOF {
			return p, fmt.Errorf("traffic policy must be one JSON object")
		}
	}
	for _, l := range append([]Limit{p.Organization, p.User, p.Team, p.Key, p.Provider, p.Account}, values(p.Overrides)...) {
		if l.Concurrent < 0 || l.RPM < 0 || l.TPM < 0 {
			return p, fmt.Errorf("traffic limits cannot be negative")
		}
		if l.Concurrent > MaxConcurrent {
			return p, fmt.Errorf("concurrent limit %d exceeds the maximum of %d", l.Concurrent, MaxConcurrent)
		}
		if l.RPM > MaxRPM {
			return p, fmt.Errorf("rpm limit %d exceeds the maximum of %d", l.RPM, MaxRPM)
		}
		if l.TPM > MaxTPM {
			return p, fmt.Errorf("tpm limit %d exceeds the maximum of %d", l.TPM, MaxTPM)
		}
	}
	for key := range p.Overrides {
		if len(key) > 256 || !strings.Contains(key, ":") {
			return p, fmt.Errorf("invalid traffic override key")
		}
	}
	if len(p.Overrides) > MaxOverrides {
		return p, fmt.Errorf("at most %d traffic overrides are allowed", MaxOverrides)
	}
	return p, nil
}
func values(m map[string]Limit) []Limit {
	out := make([]Limit, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

type Bucket struct {
	Key   string
	Limit Limit
	// Enforcement travels with the bucket because the refusals are decided in
	// the repository, inside the admission transaction, where the policy is not
	// otherwise in scope.
	Enforcement Enforcement
}

// CountsTokens reports whether this bucket's window should be counting tokens.
// It ignores the rate switch on purpose: the switch suppresses REFUSALS, not
// accounting, so a TPM limit that exists keeps its window truthful while
// enforcement is off and re-enabling resumes against real numbers.
func (b Bucket) CountsTokens() bool { return b.Limit.TPM > 0 }

// EnforcesTokenBound reports whether an unbounded request may be REFUSED for
// this bucket.
//
// Both the admission path and the guard middleware ask this, and they must ask
// it the same way: the middleware refuses a non-JSON body before Acquire is
// ever reached, so a second copy of the rule there would keep returning a
// refusal the operator had switched off.
func (b Bucket) EnforcesTokenBound() bool {
	return !b.Enforcement.DisableRate && b.Limit.TPM > 0
}

type Refusal struct {
	Code       string
	RetryAfter int
}

func (r *Refusal) Error() string { return r.Code }

var ErrUnavailable = errors.New("traffic capacity unavailable")
var ErrUnbounded = errors.New("an explicit token bound is required by the traffic policy")

const LeaseTTL = 90 * time.Second

type Repository interface {
	Acquire(context.Context, string, []Bucket, int64, time.Duration) error
	Renew(context.Context, string, time.Duration) error
	Release(context.Context, string) error
	Cooldown(context.Context, []string, time.Duration) error
}
type Service struct {
	repo Repository
	// policy is READ PER BUCKET, never captured once. The limits are an
	// admin-editable runtime setting, and a value copy taken at construction
	// would keep serving the boot policy for the life of the process — an
	// operator would change the numbers, see them saved, and watch nothing
	// happen. The provider is what makes the "hot" label true.
	policy func() Policy
	newID  func() string
}

// New fixes the policy for the lifetime of the service. Tests and any caller
// that genuinely has one want this; production uses NewLive.
func New(repo Repository, policy Policy, newID func() string) *Service {
	return NewLive(repo, func() Policy { return policy }, newID)
}

// NewLive reads the policy from source on every admission decision, so an
// admin edit applies to the next request without a restart.
func NewLive(repo Repository, source func() Policy, newID func() string) *Service {
	if source == nil {
		source = func() Policy { return DefaultPolicy() }
	}
	return &Service{repo: repo, policy: source, newID: newID}
}
func (s *Service) Bucket(kind, id string) Bucket {
	key := kind + ":" + id
	policy := s.policy()
	var l Limit
	switch kind {
	case "organization":
		l = policy.Organization
	case "user":
		l = policy.User
	case "team":
		l = policy.Team
	case "key":
		l = policy.Key
	case "provider":
		l = policy.Provider
	case "account":
		l = policy.Account
	}
	if override, ok := policy.Overrides[key]; ok {
		l = override
	}
	// Keyed, not positional: an unkeyed literal here would silently pick up any
	// field added to Bucket in the wrong slot.
	return Bucket{Key: key, Limit: l, Enforcement: policy.Enforce}
}
func (s *Service) Acquire(ctx context.Context, buckets []Bucket, tokens int64) (*Lease, error) {
	if s == nil {
		return nil, nil
	}
	for _, b := range buckets {
		// ErrUnbounded exists only to serve the TPM check: a request with no
		// token bound cannot be counted against a token limit. With rate
		// enforcement off there is no such check, so refusing here would be a
		// refusal the operator believes they switched off.
		if b.EnforcesTokenBound() && tokens < 0 {
			return nil, ErrUnbounded
		}
	}
	if tokens < 0 {
		tokens = 0
	}
	if tokens > 1_000_000_000 {
		return nil, ErrUnbounded
	}
	id := s.newID()
	dbctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := s.repo.Acquire(dbctx, id, buckets, tokens, LeaseTTL); err != nil {
		var r *Refusal
		if errors.As(err, &r) {
			return nil, r
		}
		return nil, ErrUnavailable
	}
	return &Lease{service: s, id: id}, nil
}

// ClampCooldown is the duration Cooldown actually stores for d: brought back
// inside [MinCooldown, MaxCooldown]. Exported so a caller can report the
// cooldown that was written rather than the one it asked for.
func ClampCooldown(d time.Duration) time.Duration {
	if d < MinCooldown {
		return MinCooldown
	}
	if d > MaxCooldown {
		return MaxCooldown
	}
	return d
}

// RefusalCode is the machine-readable code a capacity error is reported with:
// the refusal's own code (upstream_cooldown, concurrency_limit, rate_limit),
// traffic_token_bound_required for an unbounded request that a TPM window
// must refuse, and traffic_capacity_unavailable for anything else — the
// capacity store could not answer. It is the code trafficguard.WriteError
// puts on the wire, named here so the metrics that count refusals agree with
// the body the caller received.
func RefusalCode(err error) string {
	if errors.Is(err, ErrUnbounded) {
		return "traffic_token_bound_required"
	}
	var refusal *Refusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	return "traffic_capacity_unavailable"
}

func (s *Service) Cooldown(ctx context.Context, buckets []Bucket, d time.Duration) error {
	if s == nil {
		return nil
	}
	d = ClampCooldown(d)
	keys := make([]string, len(buckets))
	for i, b := range buckets {
		keys[i] = b.Key
	}
	dbctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.repo.Cooldown(dbctx, keys, d)
}

type Lease struct {
	service *Service
	id      string
	once    sync.Once
	stop    chan struct{}
	done    chan struct{}
}
type failureSignals struct{}

// DetachedContext preserves lease-loss cancellation while allowing usage capture
// to outlive client disconnect. Ordinary context.WithoutCancel would drop both.
func DetachedContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	detached, cancel := context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-ctx.Done():
		case <-detached.Done():
			return
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-detached.Done():
		}
	}()
	signals, _ := ctx.Value(failureSignals{}).([]<-chan struct{})
	for _, signal := range signals {
		go func(ch <-chan struct{}) {
			select {
			case <-ch:
				cancel()
			case <-detached.Done():
			}
		}(signal)
	}
	return detached, cancel
}

// KeepAlive returns a cancelable request context. Renewal is independent of a
// disconnected client; capacity stays reserved while terminal usage is drained.
// On lost coordination, cancel the upstream before the lease can expire.
func (l *Lease) KeepAlive(ctx context.Context) (context.Context, context.CancelFunc) {
	failed := make(chan struct{})
	signals, _ := ctx.Value(failureSignals{}).([]<-chan struct{})
	signals = append(append([]<-chan struct{}(nil), signals...), failed)
	ctx = context.WithValue(ctx, failureSignals{}, signals)
	ctx, cancel := context.WithCancel(ctx)
	if l == nil {
		return ctx, cancel
	}
	l.stop = make(chan struct{})
	l.done = make(chan struct{})
	go func() { //nolint:gosec // G118: renewals must outlive the request context so a cancel cannot starve the lease
		defer close(l.done)
		tick := time.NewTicker(20 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-tick.C:
				dbctx, done := context.WithTimeout(context.Background(), 3*time.Second)
				err := l.service.repo.Renew(dbctx, l.id, LeaseTTL)
				done()
				if err != nil {
					close(failed)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.stop != nil {
			close(l.stop)
			<-l.done
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = l.service.repo.Release(ctx, l.id)
	})
}
