// Package guardrailtest provides an in-memory guardrail.Repository for tests.
package guardrailtest

import (
	"context"
	"sort"
	"sync"
	"time"

	"tokamak/core/internal/domain/guardrail"
)

// Repo is an in-memory repository; it is safe for concurrent use.
type Repo struct {
	mu       sync.Mutex
	nextID   int64
	policies map[string]*guardrail.Policy
	versions map[string][]guardrail.PolicyVersion
	binds    map[uint]map[string]guardrail.Binding
	settings map[uint]guardrail.Settings
	platform *guardrail.PlatformSettings
	Events   []guardrail.Event
}

// New returns an empty repository.
func New() *Repo {
	return &Repo{policies: map[string]*guardrail.Policy{}, versions: map[string][]guardrail.PolicyVersion{},
		binds: map[uint]map[string]guardrail.Binding{}, settings: map[uint]guardrail.Settings{}}
}

// Features is a feature source answering from a fixed set.
type Features map[uint]bool

// FeatureEnabled implements guardrail.FeatureSource.
func (f Features) FeatureEnabled(_ context.Context, orgID uint, _ string) (bool, error) {
	return f[orgID], nil
}

func clone(p *guardrail.Policy) *guardrail.Policy {
	c := *p
	c.Rules = append([]guardrail.Rule(nil), p.Rules...)
	return &c
}

func (r *Repo) ListPolicies(_ context.Context, orgID uint) ([]guardrail.Policy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []guardrail.Policy
	for _, p := range r.policies {
		if p.OrganizationID == orgID {
			out = append(out, *clone(p))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (r *Repo) GetPolicy(_ context.Context, orgID uint, id string) (*guardrail.Policy, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.policies[id]
	if !ok || p.OrganizationID != orgID {
		return nil, guardrail.ErrNotFound
	}
	return clone(p), nil
}

func (r *Repo) demote(orgID uint, keep string) {
	for id, p := range r.policies {
		if p.OrganizationID == orgID && id != keep {
			p.IsDefault = false
		}
	}
}

func (r *Repo) CreatePolicy(_ context.Context, p *guardrail.Policy) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, q := range r.policies {
		if q.OrganizationID == p.OrganizationID && q.Name == p.Name {
			return guardrail.ErrInvalid
		}
	}
	r.nextID++
	p.ID = r.nextID
	p.CreatedAt, p.UpdatedAt = time.Now(), time.Now()
	if p.IsDefault {
		r.demote(p.OrganizationID, p.PublicID)
	}
	r.policies[p.PublicID] = clone(p)
	r.versions[p.PublicID] = []guardrail.PolicyVersion{{Version: 1, Name: p.Name, Enabled: p.Enabled, Rules: p.Rules,
		AllowUnscreenedVoice: p.AllowUnscreenedVoice, ChangedBy: p.CreatedBy}}
	return nil
}

func (r *Repo) UpdatePolicy(_ context.Context, p *guardrail.Policy, expect int, note string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, ok := r.policies[p.PublicID]
	if !ok || cur.OrganizationID != p.OrganizationID || cur.Version != expect {
		return guardrail.ErrConflict
	}
	if p.IsDefault {
		r.demote(p.OrganizationID, p.PublicID)
	}
	r.policies[p.PublicID] = clone(p)
	r.versions[p.PublicID] = append([]guardrail.PolicyVersion{{Version: p.Version, Name: p.Name, Enabled: p.Enabled,
		Rules: p.Rules, AllowUnscreenedVoice: p.AllowUnscreenedVoice, ChangedBy: p.UpdatedBy, ChangeNote: note}}, r.versions[p.PublicID]...)
	return nil
}

func (r *Repo) DeletePolicy(_ context.Context, orgID uint, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.policies[id]
	if !ok || p.OrganizationID != orgID {
		return guardrail.ErrNotFound
	}
	delete(r.policies, id)
	for k, b := range r.binds[orgID] {
		if b.PolicyID == id {
			delete(r.binds[orgID], k)
		}
	}
	return nil
}

func (r *Repo) SetDefault(_ context.Context, orgID uint, id, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.policies[id]
	if !ok || p.OrganizationID != orgID {
		return guardrail.ErrNotFound
	}
	r.demote(orgID, id)
	p.IsDefault = true
	return nil
}

func (r *Repo) History(_ context.Context, orgID uint, id string) ([]guardrail.PolicyVersion, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.policies[id]; !ok || p.OrganizationID != orgID {
		return nil, guardrail.ErrNotFound
	}
	return append([]guardrail.PolicyVersion(nil), r.versions[id]...), nil
}

func (r *Repo) ListBindings(_ context.Context, orgID uint) ([]guardrail.Binding, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []guardrail.Binding
	for _, b := range r.binds[orgID] {
		out = append(out, b)
	}
	return out, nil
}

func (r *Repo) Bind(_ context.Context, orgID uint, key, name, id, by string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.policies[id]
	if !ok || p.OrganizationID != orgID {
		return guardrail.ErrNotFound
	}
	if r.binds[orgID] == nil {
		r.binds[orgID] = map[string]guardrail.Binding{}
	}
	r.binds[orgID][key] = guardrail.Binding{APIKeyID: key, KeyName: name, PolicyID: id, PolicyName: p.Name, BoundBy: by, BoundAt: time.Now()}
	return nil
}

func (r *Repo) Unbind(_ context.Context, orgID uint, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.binds[orgID], key)
	return nil
}

func (r *Repo) GetSettings(_ context.Context, orgID uint) (*guardrail.Settings, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.settings[orgID]
	if !ok {
		return nil, nil
	}
	return &s, nil
}

func (r *Repo) SaveSettings(_ context.Context, orgID uint, s guardrail.Settings) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings[orgID] = s
	return nil
}

func (r *Repo) GetPlatform(context.Context) (*guardrail.PlatformSettings, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.platform == nil {
		return nil, nil
	}
	p := *r.platform
	return &p, nil
}

func (r *Repo) SavePlatform(_ context.Context, s guardrail.PlatformSettings) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.platform = &s
	return nil
}

func (r *Repo) InsertEvents(_ context.Context, evs []guardrail.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Events = append(r.Events, evs...)
	return nil
}

func (r *Repo) ListEvents(_ context.Context, orgID uint, f guardrail.EventFilter) ([]guardrail.Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []guardrail.Event
	for i := len(r.Events) - 1; i >= 0; i-- {
		if e := r.Events[i]; e.OrganizationID == orgID && (f.Action == "" || e.Action == f.Action) {
			out = append(out, e)
		}
	}
	return out, nil
}

func (r *Repo) Stats(_ context.Context, orgID uint, days int) (*guardrail.Stats, error) {
	st := &guardrail.Stats{Days: days, ByAction: map[string]int64{}, ByStage: map[string]int64{}, PerPolicy: map[string]int64{}}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.Events {
		if e.OrganizationID == orgID {
			st.Total++
			st.ByAction[e.Action]++
			st.ByStage[e.Stage]++
		}
	}
	return st, nil
}

func (r *Repo) MarkFalsePositive(context.Context, uint, string, string, bool) error { return nil }

func (r *Repo) PurgeEvents(context.Context, time.Time) (int64, error) { return 0, nil }

func (r *Repo) OrgSummaries(context.Context, int) ([]guardrail.OrgSummary, error) { return nil, nil }

var _ guardrail.Repository = (*Repo)(nil)
