package guardrail_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/guardrail/guardrailtest"
)

func newSvc(t *testing.T) (*guardrail.Service, *guardrailtest.Repo) {
	t.Helper()
	repo := guardrailtest.New()
	return guardrail.NewService(repo, guardrailtest.Features{1: true}, []byte("secret"), zerolog.Nop()), repo
}

func piiRule(a guardrail.Action) guardrail.Rule {
	return guardrail.Rule{ID: "pii", Type: guardrail.RulePII, Stage: guardrail.StageBoth, Action: a, Enabled: true, Entities: []string{"email"}}
}

func TestResolveDefaultBindingAndNoFallback(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	def, err := svc.Create(ctx, 1, guardrail.Policy{Name: "default", Enabled: true, IsDefault: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}, "a")
	if err != nil {
		t.Fatal(err)
	}
	strict, err := svc.Create(ctx, 1, guardrail.Policy{Name: "strict", Enabled: false, Rules: []guardrail.Rule{piiRule(guardrail.ActionBlock)}}, "a")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := svc.Resolve(ctx, 1, "key-free")
	if err != nil || rt == nil || rt.Policy.Policy.PublicID != def.PublicID {
		t.Fatalf("unbound key gets the default: %v %+v", err, rt)
	}
	if err := svc.Bind(ctx, 1, "key-ci", "ci", strict.PublicID, "a"); err != nil {
		t.Fatal(err)
	}
	if rt, _ := svc.Resolve(ctx, 1, "key-ci"); rt != nil {
		t.Fatal("a key bound to a disabled policy must get no policy, never the default")
	}
	if rt, _ := svc.Resolve(ctx, 2, "key"); rt != nil {
		t.Fatal("feature off → nothing")
	}
	if _, err := svc.SavePlatform(ctx, guardrail.EnforcementOff, "ops"); err != nil {
		t.Fatal(err)
	}
	if rt, _ := svc.Resolve(ctx, 1, "key-free"); rt != nil {
		t.Fatal("platform off → nothing")
	}
	if _, err := svc.SavePlatform(ctx, guardrail.EnforcementFlagOnly, "ops"); err != nil {
		t.Fatal(err)
	}
	if rt, _ := svc.Resolve(ctx, 1, "key-free"); rt == nil || !rt.FlagOnly {
		t.Fatal("platform flag_only reaches the runtime")
	}
}

func TestUpdateConflictHistoryRevert(t *testing.T) {
	ctx := context.Background()
	svc, _ := newSvc(t)
	p, _ := svc.Create(ctx, 1, guardrail.Policy{Name: "p", Enabled: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionFlag)}}, "a")
	upd := guardrail.Policy{Name: "p", Enabled: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}
	if _, err := svc.Update(ctx, 1, p.PublicID, upd, 1, "b", "tighten"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ctx, 1, p.PublicID, upd, 1, "c", "stale"); !errors.Is(err, guardrail.ErrConflict) {
		t.Fatalf("stale write must conflict, got %v", err)
	}
	got, err := svc.Revert(ctx, 1, p.PublicID, 1, "d")
	if err != nil || got.Version != 3 || got.Rules[0].Action != guardrail.ActionFlag {
		t.Fatalf("revert writes v1's rules as v3: %v %+v", err, got)
	}
	hist, _ := svc.History(ctx, 1, p.PublicID)
	if len(hist) != 3 || !strings.Contains(hist[0].ChangeNote, "revert") {
		t.Fatalf("history: %+v", hist)
	}
	if _, err := svc.Create(ctx, 1, guardrail.Policy{Name: "bad", Rules: []guardrail.Rule{{Type: guardrail.RuleRegex, Patterns: []string{"(?<=x)"}}}}, "a"); err == nil {
		t.Fatal("non-RE2 pattern must be refused on save")
	}
}

func TestSandboxHasNoSideEffects(t *testing.T) {
	ctx := context.Background()
	svc, repo := newSvc(t)
	res, err := svc.Test(ctx, 1, guardrail.Policy{Name: "t", Enabled: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionCloak)}},
		"messages", `{"model":"m","messages":[{"role":"user","content":"write to jane@acme.com"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != guardrail.ActionCloak || !strings.Contains(res.Output, "@example.com") || res.Matches[0].Value != "jane@acme.com" {
		t.Fatalf("sandbox: %+v", res)
	}
	if err := svc.FlushForTest(ctx); err != nil || len(repo.Events) != 0 {
		t.Fatalf("sandbox must not record events: %v %d", err, len(repo.Events))
	}
}

func TestRuntimeRecordsEventsWithoutValues(t *testing.T) {
	ctx := context.Background()
	svc, repo := newSvc(t)
	if _, err := svc.Create(ctx, 1, guardrail.Policy{Name: "d", Enabled: true, IsDefault: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}, "a"); err != nil {
		t.Fatal(err)
	}
	rt, _ := svc.Resolve(ctx, 1, "")
	res := rt.Input([]byte(`{"model":"m","messages":[{"role":"user","content":"jane@acme.com"}]}`), "/chat/completions", guardrail.EventMeta{Route: "/v1/chat/completions"})
	if res.Header != "masked" {
		t.Fatalf("header %s", res.Header)
	}
	if err := svc.FlushForTest(ctx); err != nil {
		t.Fatal(err)
	}
	if len(repo.Events) != 1 || repo.Events[0].Sample != "" || repo.Events[0].Action != "mask" || repo.Events[0].Route != "/v1/chat/completions" {
		t.Fatalf("event: %+v", repo.Events)
	}
	if _, err := svc.SaveSettings(ctx, 1, guardrail.Settings{LogMatchedContent: true}, "a"); err != nil {
		t.Fatal(err)
	}
	rt, _ = svc.Resolve(ctx, 1, "")
	rt.Input([]byte(`{"model":"m","messages":[{"role":"user","content":"jane@acme.com"}]}`), "/chat/completions", guardrail.EventMeta{})
	_ = svc.FlushForTest(ctx)
	if repo.Events[1].Sample != "jane@acme.com" {
		t.Fatalf("opt-in sample: %+v", repo.Events[1])
	}
}

// flakyRepo fails policy reads while down is set, and can hold a read until
// released.
type flakyRepo struct {
	*guardrailtest.Repo
	down atomic.Bool
	hold chan struct{}
}

func (r *flakyRepo) ListPolicies(ctx context.Context, orgID uint) ([]guardrail.Policy, error) {
	if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.down.Load() {
		return nil, errors.New("database unavailable")
	}
	return r.Repo.ListPolicies(ctx, orgID)
}

// A write invalidates the cache, and a reload that then fails must neither
// turn a fail-closed organization open nor drop its last known policy.
func TestFailClosedSurvivesInvalidationAndAFailedReload(t *testing.T) {
	ctx := context.Background()
	repo := &flakyRepo{Repo: guardrailtest.New()}
	svc := guardrail.NewService(repo, guardrailtest.Features{1: true}, []byte("secret"), zerolog.Nop())
	if _, err := svc.Create(ctx, 1, guardrail.Policy{Name: "d", Enabled: true, IsDefault: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}, "a"); err != nil {
		t.Fatal(err)
	}
	st := guardrail.DefaultSettings()
	st.FailMode = guardrail.FailClosed
	if _, err := svc.SaveSettings(ctx, 1, st, "a"); err != nil {
		t.Fatal(err)
	}
	if !svc.FailClosed(1) {
		t.Fatal("saved fail mode applies at once")
	}
	if rt, err := svc.Resolve(ctx, 1, ""); err != nil || rt == nil {
		t.Fatalf("warm load: %v", err)
	}
	repo.down.Store(true)
	svc.Invalidate(1)
	rt, err := svc.Resolve(ctx, 1, "")
	if err != nil || rt == nil {
		t.Fatalf("a failed reload keeps serving the last known policy: %v", err)
	}
	if !svc.FailClosed(1) {
		t.Fatal("invalidation must not turn a fail-closed organization open")
	}
}

// The shared load is detached from the request that started it: that caller
// going away does not fail the others waiting on the same load.
func TestSharedLoadIgnoresTheFirstCallersCancellation(t *testing.T) {
	repo := &flakyRepo{Repo: guardrailtest.New(), hold: make(chan struct{})}
	svc := guardrail.NewService(repo, guardrailtest.Features{1: true}, []byte("secret"), zerolog.Nop())
	if err := repo.CreatePolicy(context.Background(), &guardrail.Policy{PublicID: "grd_1", OrganizationID: 1, Name: "d",
		Enabled: true, IsDefault: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}); err != nil {
		t.Fatal(err)
	}
	first, cancel := context.WithCancel(context.Background())
	errFirst := make(chan error, 1)
	go func() { _, err := svc.Resolve(first, 1, ""); errFirst <- err }()
	type res struct {
		rt  *guardrail.Runtime
		err error
	}
	second := make(chan res, 1)
	go func() { rt, err := svc.Resolve(context.Background(), 1, ""); second <- res{rt, err} }()
	cancel()
	close(repo.hold)
	if r := <-second; r.err != nil || r.rt == nil {
		t.Fatalf("waiter failed with the first caller's cancellation: %v", r.err)
	}
	<-errFirst
}

// countingRepo counts platform and policy reads.
type countingRepo struct {
	*flakyRepo
	platformReads atomic.Int64
	policyReads   atomic.Int64
}

func (r *countingRepo) GetPlatform(ctx context.Context) (*guardrail.PlatformSettings, error) {
	r.platformReads.Add(1)
	return r.flakyRepo.GetPlatform(ctx)
}

func (r *countingRepo) ListPolicies(ctx context.Context, orgID uint) ([]guardrail.Policy, error) {
	r.policyReads.Add(1)
	return r.flakyRepo.ListPolicies(ctx, orgID)
}

// With no platform row (the state until an admin saves one), the default is
// cached, and a failing policy reload is retried after a backoff: neither
// costs a database read per request.
func TestNoReadPerRequestWithoutPlatformRowOrDuringAnOutage(t *testing.T) {
	ctx := context.Background()
	repo := &countingRepo{flakyRepo: &flakyRepo{Repo: guardrailtest.New()}}
	svc := guardrail.NewService(repo, guardrailtest.Features{1: true}, []byte("secret"), zerolog.Nop())
	if _, err := svc.Create(ctx, 1, guardrail.Policy{Name: "d", Enabled: true, IsDefault: true, Rules: []guardrail.Rule{piiRule(guardrail.ActionMask)}}, "a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if rt, err := svc.Resolve(ctx, 1, ""); err != nil || rt == nil {
			t.Fatal(err)
		}
	}
	if n := repo.platformReads.Load(); n != 1 {
		t.Fatalf("platform default re-read %d times; want 1", n)
	}
	repo.down.Store(true)
	svc.Invalidate(1)
	before := repo.policyReads.Load()
	for i := 0; i < 20; i++ {
		if rt, err := svc.Resolve(ctx, 1, ""); err != nil || rt == nil {
			t.Fatalf("stale policy keeps serving: %v", err)
		}
	}
	if n := repo.policyReads.Load() - before; n != 1 {
		t.Fatalf("a failing reload was retried %d times in a row; want 1 per backoff", n)
	}
}

// A first load that fails (no entry to fall back on) is not retried on every
// request either.
func TestColdLoadFailureIsBackedOff(t *testing.T) {
	repo := &countingRepo{flakyRepo: &flakyRepo{Repo: guardrailtest.New()}}
	repo.down.Store(true)
	svc := guardrail.NewService(repo, guardrailtest.Features{1: true}, []byte("secret"), zerolog.Nop())
	for i := 0; i < 20; i++ {
		if _, err := svc.Resolve(context.Background(), 1, ""); err == nil {
			t.Fatal("a failed first load is reported")
		}
	}
	if n := repo.policyReads.Load(); n != 1 {
		t.Fatalf("cold load retried %d times in a row; want 1 per backoff", n)
	}
}
