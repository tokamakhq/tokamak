package guardrail

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/sync/singleflight"
)

// PolicyTTL bounds how long a policy change takes to reach every replica.
const PolicyTTL = 30 * time.Second

// failureBackoff is how long a stale entry is served after a failed reload
// before the next attempt, so a database outage costs one load per backoff
// rather than one per request.
const failureBackoff = 5 * time.Second

// loadTimeout bounds one shared policy load. The load runs detached from the
// request that started it, so one caller giving up never fails the others.
const loadTimeout = 5 * time.Second

// Service owns guardrail policies, their per-request resolution and events.
type Service struct {
	repo        Repository
	features    FeatureSource
	cloakSecret []byte
	log         zerolog.Logger

	mu       sync.RWMutex
	orgs     map[uint]*orgEntry
	platform *platformEntry
	sf       singleflight.Group
	// failClosed remembers each organization's last known fail mode apart
	// from the policy cache, so invalidating a policy never turns a
	// fail-closed organization open while its reload is failing.
	failClosed map[uint]bool
	// coldFailures holds a failed first load (no entry to fall back on) for
	// failureBackoff, so an outage costs one load per backoff, not one per
	// request.
	coldFailures map[uint]coldFailure

	events  chan Event
	dropped atomic.Int64
	written atomic.Int64
	stop    chan struct{}
	done    chan struct{}
	started atomic.Bool

	resolveErrors atomic.Int64
	now           func() time.Time
}

type orgEntry struct {
	at       time.Time
	enabled  bool
	settings Settings
	policies map[string]*Compiled
	def      *Compiled
	bindings map[string]string
}

type coldFailure struct {
	at  time.Time
	err error
}

type platformEntry struct {
	at time.Time
	s  PlatformSettings
}

// NewService wires the service. cloakSecret empty disables cloak (rules that
// ask for it mask instead).
func NewService(repo Repository, features FeatureSource, cloakSecret []byte, log zerolog.Logger) *Service {
	return &Service{repo: repo, features: features, cloakSecret: cloakSecret, log: log,
		orgs: map[uint]*orgEntry{}, failClosed: map[uint]bool{}, coldFailures: map[uint]coldFailure{}, events: make(chan Event, 8192), now: time.Now}
}

// CloakAvailable reports whether stand-ins can be generated.
func (s *Service) CloakAvailable() bool { return s != nil && len(s.cloakSecret) > 0 }

func newPublicID(prefix string) string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// ── per-request resolution ─────────────────────────────────────────────────

// Resolve returns the runtime for one request, or nil when no policy applies.
// The key's explicit binding wins and never falls back: a key bound to a
// disabled policy is screened by nothing.
func (s *Service) Resolve(ctx context.Context, orgID uint, apiKeyID string) (*Runtime, error) {
	if s == nil || orgID == 0 {
		return nil, nil
	}
	plat := s.platformSettings(ctx)
	if plat.Enforcement == EnforcementOff {
		return nil, nil
	}
	entry, err := s.orgEntry(ctx, orgID)
	if err != nil {
		s.resolveErrors.Add(1)
		return nil, err
	}
	if !entry.enabled {
		return nil, nil
	}
	var pol *Compiled
	if apiKeyID != "" {
		if pub, bound := entry.bindings[apiKeyID]; bound {
			pol = entry.policies[pub]
			if pol == nil || !pol.Policy.Enabled {
				return nil, nil
			}
		}
	}
	if pol == nil {
		pol = entry.def
	}
	if pol == nil {
		return nil, nil
	}
	rt := &Runtime{OrgID: orgID, APIKeyID: apiKeyID, Policy: pol, Settings: entry.settings,
		FlagOnly: plat.Enforcement == EnforcementFlagOnly, sink: s.enqueue}
	if len(s.cloakSecret) > 0 {
		rt.Cloaker = NewCloaker(s.cloakSecret, orgID, entry.settings.CloakKeyVersion)
	}
	return rt, nil
}

// FailClosed reports whether the organization refuses requests it could not
// screen. It reads the last fail mode this replica loaded or saved, which
// survives cache invalidation; an organization never loaded since the process
// started (and whose settings cannot be read now) is treated as open.
func (s *Service) FailClosed(orgID uint) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.failClosed[orgID]
}

// detached keeps the request's values but not its cancellation, bounded by
// loadTimeout, for loads shared through singleflight.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
}

func (s *Service) platformSettings(ctx context.Context) PlatformSettings {
	s.mu.RLock()
	p := s.platform
	s.mu.RUnlock()
	if p != nil && s.now().Sub(p.at) < PolicyTTL {
		return p.s
	}
	v, _, _ := s.sf.Do("platform", func() (any, error) {
		lctx, cancel := detached(ctx)
		defer cancel()
		ps, err := s.repo.GetPlatform(lctx)
		at := s.now()
		switch {
		case err != nil && p != nil:
			// Keep the last known value; retry after the backoff.
			ps, at = &p.s, at.Add(failureBackoff-PolicyTTL)
		case err != nil:
			ps, at = &PlatformSettings{Enforcement: EnforcementEnforce}, at.Add(failureBackoff-PolicyTTL)
		case ps == nil:
			// No row until a platform admin saves one: the default is cached
			// like a stored value, not re-read on every request.
			ps = &PlatformSettings{Enforcement: EnforcementEnforce}
		}
		s.mu.Lock()
		s.platform = &platformEntry{at: at, s: *ps}
		s.mu.Unlock()
		return *ps, nil
	})
	return v.(PlatformSettings)
}

func (s *Service) orgEntry(ctx context.Context, orgID uint) (*orgEntry, error) {
	s.mu.RLock()
	e := s.orgs[orgID]
	cold, coldOK := s.coldFailures[orgID]
	s.mu.RUnlock()
	if e != nil && s.now().Sub(e.at) < PolicyTTL {
		return e, nil
	}
	if e == nil && coldOK && s.now().Sub(cold.at) < failureBackoff {
		return nil, cold.err
	}
	v, err, _ := s.sf.Do(fmt.Sprintf("org:%d", orgID), func() (any, error) {
		lctx, cancel := detached(ctx)
		defer cancel()
		fresh, err := s.loadOrg(lctx, orgID)
		if err != nil {
			if e != nil {
				// Keep serving the last known policy, and retry after the
				// backoff rather than on every request.
				kept := *e
				kept.at = s.now().Add(failureBackoff - PolicyTTL)
				s.mu.Lock()
				if s.orgs[orgID] == e {
					s.orgs[orgID] = &kept
				}
				s.mu.Unlock()
				return &kept, nil
			}
			s.mu.Lock()
			s.coldFailures[orgID] = coldFailure{at: s.now(), err: err}
			s.mu.Unlock()
			return nil, err
		}
		s.mu.Lock()
		delete(s.coldFailures, orgID)
		s.orgs[orgID] = fresh
		if fresh.enabled {
			s.failClosed[orgID] = fresh.settings.FailMode == FailClosed
		}
		s.mu.Unlock()
		return fresh, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*orgEntry), nil
}

func (s *Service) loadOrg(ctx context.Context, orgID uint) (*orgEntry, error) {
	e := &orgEntry{at: s.now(), policies: map[string]*Compiled{}, bindings: map[string]string{}, settings: DefaultSettings()}
	enabled, err := s.features.FeatureEnabled(ctx, orgID, FeatureKey)
	if err != nil {
		return nil, err
	}
	e.enabled = enabled
	if !enabled {
		return e, nil
	}
	if st, err := s.repo.GetSettings(ctx, orgID); err != nil {
		return nil, err
	} else if st != nil {
		e.settings = *st
	}
	pols, err := s.repo.ListPolicies(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range pols {
		p := pols[i]
		c, err := Compile(&p)
		if err != nil {
			s.log.Warn().Err(err).Uint("org", orgID).Str("policy", p.PublicID).Msg("[guardrail] stored policy does not compile; skipped")
			continue
		}
		e.policies[p.PublicID] = c
		if p.IsDefault && p.Enabled {
			e.def = c
		}
	}
	binds, err := s.repo.ListBindings(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for _, b := range binds {
		e.bindings[b.APIKeyID] = b.PolicyID
	}
	return e, nil
}

// Invalidate marks an organization's cached policy stale (after a write). The
// next request reloads it; the stale entry stays as the fallback if that
// reload fails, exactly as an expired entry does.
func (s *Service) Invalidate(orgID uint) {
	s.mu.Lock()
	if e := s.orgs[orgID]; e != nil {
		stale := *e
		stale.at = time.Time{}
		s.orgs[orgID] = &stale
	}
	s.mu.Unlock()
}

func (s *Service) invalidatePlatform() {
	s.mu.Lock()
	if s.platform != nil {
		stale := *s.platform
		stale.at = time.Time{}
		s.platform = &stale
	}
	for id, e := range s.orgs {
		stale := *e
		stale.at = time.Time{}
		s.orgs[id] = &stale
	}
	s.mu.Unlock()
}

// ── events ─────────────────────────────────────────────────────────────────

func (s *Service) enqueue(ev Event) {
	if ev.PublicID == "" {
		ev.PublicID = newPublicID("gre_")
	}
	select {
	case s.events <- ev:
	default:
		s.dropped.Add(1)
	}
}

// Dropped is the number of events lost to a full buffer (counted, never blocking).
func (s *Service) Dropped() int64 { return s.dropped.Load() }

// ResolveErrors counts policy lookups that failed.
func (s *Service) ResolveErrors() int64 { return s.resolveErrors.Load() }

// Start runs the event writer and the retention sweep.
func (s *Service) Start() {
	if s == nil || !s.started.CompareAndSwap(false, true) {
		return
	}
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	go s.run()
}

// Stop drains the buffer and stops.
func (s *Service) Stop() {
	if s == nil || !s.started.Load() {
		return
	}
	close(s.stop)
	<-s.done
}

func (s *Service) run() {
	defer close(s.done)
	flush := time.NewTicker(time.Second)
	purge := time.NewTicker(time.Hour)
	defer flush.Stop()
	defer purge.Stop()
	batch := make([]Event, 0, 256)
	write := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.repo.InsertEvents(ctx, batch); err != nil {
			s.log.Warn().Err(err).Int("events", len(batch)).Msg("[guardrail] event batch write failed; dropped")
			s.dropped.Add(int64(len(batch)))
		} else {
			s.written.Add(int64(len(batch)))
		}
		cancel()
		batch = batch[:0]
	}
	for {
		select {
		case ev := <-s.events:
			batch = append(batch, ev)
			if len(batch) >= 256 {
				write()
			}
		case <-flush.C:
			write()
		case <-purge.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if n, err := s.repo.PurgeEvents(ctx, s.now()); err != nil {
				s.log.Warn().Err(err).Msg("[guardrail] retention sweep failed")
			} else if n > 0 {
				s.log.Info().Int64("deleted", n).Msg("[guardrail] retention sweep")
			}
			cancel()
		case <-s.stop:
			for {
				select {
				case ev := <-s.events:
					batch = append(batch, ev)
				default:
					write()
					return
				}
			}
		}
	}
}

// FlushForTest writes buffered events synchronously (tests and the sandbox).
func (s *Service) FlushForTest(ctx context.Context) error {
	var batch []Event
	for {
		select {
		case ev := <-s.events:
			batch = append(batch, ev)
		default:
			if len(batch) == 0 {
				return nil
			}
			return s.repo.InsertEvents(ctx, batch)
		}
	}
}

// ── policy management ──────────────────────────────────────────────────────

// List returns the organization's policies.
func (s *Service) List(ctx context.Context, orgID uint) ([]Policy, error) {
	return s.repo.ListPolicies(ctx, orgID)
}

// Get returns one policy.
func (s *Service) Get(ctx context.Context, orgID uint, id string) (*Policy, error) {
	return s.repo.GetPolicy(ctx, orgID, id)
}

// Create validates and stores a new policy at version 1.
func (s *Service) Create(ctx context.Context, orgID uint, p Policy, by string) (*Policy, error) {
	if err := p.Normalize(); err != nil {
		return nil, err
	}
	if _, err := Compile(&p); err != nil {
		return nil, err
	}
	p.OrganizationID = orgID
	p.PublicID = newPublicID("grd_")
	p.Version = 1
	p.CreatedBy, p.UpdatedBy = by, by
	if err := s.repo.CreatePolicy(ctx, &p); err != nil {
		return nil, err
	}
	s.Invalidate(orgID)
	return &p, nil
}

// Update replaces a policy's content when expectVersion is current.
func (s *Service) Update(ctx context.Context, orgID uint, id string, p Policy, expectVersion int, by, note string) (*Policy, error) {
	cur, err := s.repo.GetPolicy(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	if expectVersion == 0 {
		expectVersion = cur.Version
	}
	if err := p.Normalize(); err != nil {
		return nil, err
	}
	if _, err := Compile(&p); err != nil {
		return nil, err
	}
	p.ID, p.PublicID, p.OrganizationID = cur.ID, cur.PublicID, orgID
	p.Version = expectVersion + 1
	p.UpdatedBy = by
	p.CreatedBy, p.CreatedAt = cur.CreatedBy, cur.CreatedAt
	if err := s.repo.UpdatePolicy(ctx, &p, expectVersion, note); err != nil {
		return nil, err
	}
	s.Invalidate(orgID)
	return s.repo.GetPolicy(ctx, orgID, id)
}

// Delete removes a policy (its bindings go with it).
func (s *Service) Delete(ctx context.Context, orgID uint, id string) error {
	if err := s.repo.DeletePolicy(ctx, orgID, id); err != nil {
		return err
	}
	s.Invalidate(orgID)
	return nil
}

// SetDefault makes a policy the organization default (demoting the previous).
func (s *Service) SetDefault(ctx context.Context, orgID uint, id, by string) error {
	if err := s.repo.SetDefault(ctx, orgID, id, by); err != nil {
		return err
	}
	s.Invalidate(orgID)
	return nil
}

// History lists a policy's versions, newest first.
func (s *Service) History(ctx context.Context, orgID uint, id string) ([]PolicyVersion, error) {
	return s.repo.History(ctx, orgID, id)
}

// Revert writes an old version's content as a new version.
func (s *Service) Revert(ctx context.Context, orgID uint, id string, version int, by string) (*Policy, error) {
	hist, err := s.repo.History(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	cur, err := s.repo.GetPolicy(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	for _, v := range hist {
		if v.Version == version {
			p := Policy{Name: v.Name, Description: cur.Description, Enabled: v.Enabled, IsDefault: cur.IsDefault, Rules: v.Rules,
				AllowUnscreenedVoice: v.AllowUnscreenedVoice}
			return s.Update(ctx, orgID, id, p, cur.Version, by, fmt.Sprintf("revert to v%d", version))
		}
	}
	return nil, ErrNotFound
}

// ── bindings and settings ──────────────────────────────────────────────────

// Bindings lists key → policy bindings.
func (s *Service) Bindings(ctx context.Context, orgID uint) ([]Binding, error) {
	return s.repo.ListBindings(ctx, orgID)
}

// Bind gives an API key its own policy.
func (s *Service) Bind(ctx context.Context, orgID uint, apiKeyID, keyName, policyID, by string) error {
	apiKeyID = strings.TrimSpace(apiKeyID)
	if apiKeyID == "" || len(apiKeyID) > 64 {
		return invalid("api key id is required")
	}
	if len(keyName) > 200 {
		keyName = keyName[:200]
	}
	if _, err := s.repo.GetPolicy(ctx, orgID, policyID); err != nil {
		return err
	}
	if err := s.repo.Bind(ctx, orgID, apiKeyID, keyName, policyID, by); err != nil {
		return err
	}
	s.Invalidate(orgID)
	return nil
}

// Unbind returns a key to the organization default.
func (s *Service) Unbind(ctx context.Context, orgID uint, apiKeyID string) error {
	if err := s.repo.Unbind(ctx, orgID, apiKeyID); err != nil {
		return err
	}
	s.Invalidate(orgID)
	return nil
}

// Settings returns the organization's settings (defaults when unset).
func (s *Service) Settings(ctx context.Context, orgID uint) (Settings, error) {
	st, err := s.repo.GetSettings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	if st == nil {
		return DefaultSettings(), nil
	}
	return *st, nil
}

// SaveSettings validates and stores settings; the cloak key version is kept.
func (s *Service) SaveSettings(ctx context.Context, orgID uint, in Settings, by string) (Settings, error) {
	cur, err := s.Settings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	in.CloakKeyVersion, in.CloakKeyRotatedAt = cur.CloakKeyVersion, cur.CloakKeyRotatedAt
	if err := in.Normalize(); err != nil {
		return Settings{}, err
	}
	in.UpdatedBy = by
	in.UpdatedAt = s.now().UTC()
	if err := s.repo.SaveSettings(ctx, orgID, in); err != nil {
		return Settings{}, err
	}
	s.mu.Lock()
	s.failClosed[orgID] = in.FailMode == FailClosed
	s.mu.Unlock()
	s.Invalidate(orgID)
	return in, nil
}

// RotateCloakKey moves the organization to a new stand-in key.
func (s *Service) RotateCloakKey(ctx context.Context, orgID uint, by string) (Settings, error) {
	cur, err := s.Settings(ctx, orgID)
	if err != nil {
		return Settings{}, err
	}
	cur.CloakKeyVersion++
	cur.CloakKeyRotatedAt = s.now().UTC()
	cur.UpdatedBy = by
	cur.UpdatedAt = cur.CloakKeyRotatedAt
	if err := s.repo.SaveSettings(ctx, orgID, cur); err != nil {
		return Settings{}, err
	}
	s.Invalidate(orgID)
	return cur, nil
}

// Platform returns the platform-wide switch.
func (s *Service) Platform(ctx context.Context) (PlatformSettings, error) {
	ps, err := s.repo.GetPlatform(ctx)
	if err != nil {
		return PlatformSettings{}, err
	}
	if ps == nil {
		return PlatformSettings{Enforcement: EnforcementEnforce}, nil
	}
	return *ps, nil
}

// SavePlatform sets the platform-wide switch.
func (s *Service) SavePlatform(ctx context.Context, enforcement, by string) (PlatformSettings, error) {
	switch enforcement {
	case EnforcementEnforce, EnforcementFlagOnly, EnforcementOff:
	default:
		return PlatformSettings{}, invalid("enforcement must be enforce, flag_only or off")
	}
	ps := PlatformSettings{Enforcement: enforcement, UpdatedBy: by, UpdatedAt: s.now().UTC()}
	if err := s.repo.SavePlatform(ctx, ps); err != nil {
		return PlatformSettings{}, err
	}
	s.invalidatePlatform()
	return ps, nil
}

// ── events, stats, summaries ───────────────────────────────────────────────

// Events lists matches, newest first.
func (s *Service) Events(ctx context.Context, orgID uint, f EventFilter) ([]Event, error) {
	if f.Days <= 0 || f.Days > 365 {
		f.Days = 7
	}
	if f.Limit <= 0 || f.Limit > maxEventsPageSize {
		f.Limit = 50
	}
	return s.repo.ListEvents(ctx, orgID, f)
}

// Stats summarizes the organization's events.
func (s *Service) Stats(ctx context.Context, orgID uint, days int) (*Stats, error) {
	if days <= 0 || days > 365 {
		days = 7
	}
	return s.repo.Stats(ctx, orgID, days)
}

// MarkFalsePositive marks or unmarks an event.
func (s *Service) MarkFalsePositive(ctx context.Context, orgID uint, id, by string, mark bool) error {
	return s.repo.MarkFalsePositive(ctx, orgID, id, by, mark)
}

// OrgSummaries is the platform overview (counts only).
func (s *Service) OrgSummaries(ctx context.Context, days int) ([]OrgSummary, error) {
	out, err := s.repo.OrgSummaries(ctx, days)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if enabled, ferr := s.features.FeatureEnabled(ctx, out[i].OrganizationID, FeatureKey); ferr == nil {
			out[i].FeatureEnabled = enabled
		}
	}
	return out, nil
}

// OrgSummary is one organization's platform summary.
func (s *Service) OrgSummary(ctx context.Context, orgID uint, days int) (OrgSummary, error) {
	all, err := s.repo.OrgSummaries(ctx, days)
	if err != nil {
		return OrgSummary{}, err
	}
	out := OrgSummary{OrganizationID: orgID, ByAction: map[string]int64{}, FailMode: FailOpen}
	for _, o := range all {
		if o.OrganizationID == orgID {
			out = o
		}
	}
	out.FeatureEnabled, _ = s.features.FeatureEnabled(ctx, orgID, FeatureKey)
	return out, nil
}

// ── sandbox ────────────────────────────────────────────────────────────────

// TestResult is what the sandbox shows. Values are returned because the admin
// pasted them; nothing is recorded, forwarded or charged.
type TestResult struct {
	Action    Action      `json:"action"`
	Matches   []TestMatch `json:"matches"`
	Output    string      `json:"output"`
	Refusal   string      `json:"refusal,omitempty"`
	Truncated bool        `json:"truncated"`
	ElapsedUS int64       `json:"elapsed_us"`
}

// TestMatch is a match with its value (sandbox only).
type TestMatch struct {
	Match
	Value       string `json:"value"`
	Replacement string `json:"replacement,omitempty"`
}

// Test runs a policy over sample input without any side effect.
func (s *Service) Test(ctx context.Context, orgID uint, p Policy, format string, input string) (*TestResult, error) {
	if err := p.Normalize(); err != nil {
		return nil, err
	}
	c, err := Compile(&p)
	if err != nil {
		return nil, err
	}
	if len(input) > 1<<20 {
		return nil, invalid("sample input must be at most 1 MiB")
	}
	st, _ := s.Settings(ctx, orgID)
	var cloaker *Cloaker
	if len(s.cloakSecret) > 0 {
		cloaker = NewCloaker(s.cloakSecret, orgID, st.CloakKeyVersion)
	}
	opt := EvalOptions{Stage: StageInput, Cloaker: cloaker, MaxScanBytes: st.MaxScanBytes}
	started := time.Now()
	var spans []Span
	var rawBody []byte
	dialect := DialectChat
	switch format {
	case "", "text":
		spans = []Span{{Path: "text", Text: input, Trust: TrustUser, Latest: true}}
	case "chat", "messages", "responses":
		dialect = Dialect(format)
		root, perr := parseJSON([]byte(input))
		if perr != nil || root.kind != 'o' {
			return nil, invalid("sample must be a JSON request body for %s", format)
		}
		rawBody = []byte(input)
		spans = extractRequest(root)
	default:
		return nil, invalid("format must be text, chat, messages or responses")
	}
	d := c.Evaluate(spans, opt)
	res := &TestResult{Action: d.Action, Truncated: d.Truncated, Matches: []TestMatch{}}
	if res.Action == "" {
		res.Action = "none"
	}
	for _, m := range d.Matches {
		res.Matches = append(res.Matches, TestMatch{Match: m, Value: m.value, Replacement: m.replacement})
	}
	switch {
	case d.Block != nil:
		_, body := RefusalBody(dialect, p.Name, d.Block, StageInput)
		res.Refusal = string(body)
		res.Output = ""
	case rawBody != nil:
		res.Output = string(d.applyToJSON(rawBody))
	default:
		res.Output = d.RewrittenText(0)
	}
	res.ElapsedUS = time.Since(started).Microseconds()
	return res, nil
}

// MarshalRules is a helper for repositories storing rules as JSON.
func MarshalRules(rules []Rule) ([]byte, error) {
	if rules == nil {
		rules = []Rule{}
	}
	return json.Marshal(rules)
}
