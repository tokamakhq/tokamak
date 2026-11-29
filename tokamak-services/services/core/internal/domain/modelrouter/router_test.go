package modelrouter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/accesspolicy"
	domainmodel "tokamak/core/internal/domain/model"
)

// ── fakes ───────────────────────────────────────────────────────────────────

type memRepo struct {
	byOrg map[uint]*Policy
	def   *Policy
	mu    sync.Mutex // concurrent Routes read the repo (classify tests)
	gets  int
}

func (m *memRepo) Get(_ context.Context, org *uint) (*Policy, error) {
	m.mu.Lock()
	m.gets++
	m.mu.Unlock()
	if org == nil {
		return m.def, nil
	}
	return m.byOrg[*org], nil
}

func (m *memRepo) List(context.Context) ([]*Policy, error) { return nil, nil }

func (m *memRepo) Upsert(_ context.Context, p *Policy) (*Policy, error) {
	p.Version++
	if p.OrganizationID == nil {
		m.def = p
	} else {
		if m.byOrg == nil {
			m.byOrg = map[uint]*Policy{}
		}
		m.byOrg[*p.OrganizationID] = p
	}
	return p, nil
}

func (m *memRepo) Delete(_ context.Context, org uint) (bool, error) {
	_, ok := m.byOrg[org]
	delete(m.byOrg, org)
	return ok, nil
}

type fakeClassifier struct {
	answer *Classification
	err    error
	calls  []ClassifyRequest
}

func (f *fakeClassifier) Classify(_ context.Context, req ClassifyRequest) (*Classification, error) {
	f.calls = append(f.calls, req)
	if f.err != nil {
		return nil, f.err
	}
	a := *f.answer
	return &a, nil
}

type fakeResolver struct {
	models    map[string]*domainmodel.ProviderModel
	kinds     map[string]domainmodel.ProviderKind
	providers map[string]uint
}

func (f *fakeResolver) SelectProviderModelForModelPublicID(ctx context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, ok := f.models[id]
	if !ok {
		return nil, nil, platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound, "model not found", nil, "")
	}
	kind := f.kinds[id]
	if kind == "" {
		kind = domainmodel.ProviderOpenAI
	}
	return pm, &domainmodel.Provider{ID: f.providers[id], PublicID: "prov_" + id, Kind: kind}, nil
}

func (f *fakeResolver) ProviderKind(_ context.Context, id string) (domainmodel.ProviderKind, bool, error) {
	if _, ok := f.models[id]; !ok {
		return "", false, nil
	}
	if k := f.kinds[id]; k != "" {
		return k, true, nil
	}
	return domainmodel.ProviderOpenAI, true, nil
}

type fakeAccess struct {
	set accesspolicy.Set
	err error
}

func (f fakeAccess) Load(context.Context, Subject) (accesspolicy.Set, error) { return f.set, f.err }

func resolverWith(ids ...string) *fakeResolver {
	r := &fakeResolver{models: map[string]*domainmodel.ProviderModel{}, kinds: map[string]domainmodel.ProviderKind{}, providers: map[string]uint{}}
	for _, id := range ids {
		r.models[id] = &domainmodel.ProviderModel{ModelPublicID: id}
	}
	return r
}

func chatBody(ask string) []byte {
	return []byte(`{"model":"tokamak/auto","messages":[{"role":"user","content":` + mustJSON(ask) + `}]}`)
}

func classified(choice string, confidence float64) *Classification {
	return &Classification{Choice: choice, Confidence: confidence, Version: "jev-1.13.0", InputTokens: 480,
		Probabilities: map[string]float64{choice: confidence}}
}

func newTestRouter(def *Policy, cls *fakeClassifier, res *fakeResolver, access AccessPolicies) (*Router, *memRepo) {
	repo := &memRepo{def: def}
	return NewRouter(NewService(repo, nil), cls, res, access), repo
}

func route(t *testing.T, r *Router, body []byte) (*Decision, error) {
	t.Helper()
	return r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 3}, Dialect: DialectChat, Body: body})
}

// ── tests ───────────────────────────────────────────────────────────────────

func TestRoute_NoPolicyOrDisabledLeavesTheRequestAlone(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.9)}
	r, _ := newTestRouter(nil, cls, resolverWith("mock/small"), nil)
	d, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Nil(t, d, "no policy: the handler resolves tokamak/auto like any id and answers 404")

	off := validPolicy()
	off.Enabled = false
	r, _ = newTestRouter(off, cls, resolverWith("mock/small"), nil)
	d, err = route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Nil(t, d)
	require.Empty(t, cls.calls, "a disabled policy never calls the classifier")
}

func TestRoute_ClassifiedTierPicksItsFirstModel(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.97)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.Model)
	require.Equal(t, "fast", d.Tier)
	require.Equal(t, ReasonClassified, d.Reason)
	require.Equal(t, "jev-1.13.0", d.ClassifierVersion)
	require.Equal(t, "platform", d.PolicyScope)
	require.Len(t, cls.calls, 1)
	require.Equal(t, "hi", cls.calls[0].State.Request)
	require.Equal(t, DefaultClassifierModel, cls.calls[0].Model)
	require.Len(t, cls.calls[0].Question.Criteria, 3)
}

func TestRoute_LowConfidenceEscalatesOneTier(t *testing.T) {
	cls := &fakeClassifier{answer: classified("balanced", 0.39)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err := route(t, r, chatBody("derive the closed form"))
	require.NoError(t, err)
	require.Equal(t, "mock/large", d.Model)
	require.Equal(t, "frontier", d.Tier)
	require.Equal(t, "balanced", d.ClassifiedTier)
	require.Equal(t, ReasonLowConfidence, d.Reason)
}

func TestRoute_ClassifierFailureUsesTheFallbackTier(t *testing.T) {
	cls := &fakeClassifier{err: errors.New("no answer within 1.5s")}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err := route(t, r, chatBody("anything"))
	require.NoError(t, err, "a classifier outage degrades to the fallback tier, never to an error")
	require.Equal(t, "mock/large", d.Model, "no fallback tier configured: the strongest")
	require.Equal(t, ReasonClassifierFailed, d.Reason)
	require.Contains(t, d.ClassifierError, "no answer")

	p := validPolicy()
	p.FallbackTier = "balanced"
	r, _ = newTestRouter(p, cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err = route(t, r, chatBody("anything"))
	require.NoError(t, err)
	require.Equal(t, "mock/medium", d.Model)
}

func TestRoute_UnknownChoiceIsAFailure(t *testing.T) {
	cls := &fakeClassifier{answer: classified("premium", 0.99)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err := route(t, r, chatBody("x"))
	require.NoError(t, err)
	require.Equal(t, ReasonClassifierFailed, d.Reason)
	require.Equal(t, "mock/large", d.Model)
}

func TestRoute_NoHumanTextSkipsTheClassifier(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	d, err := route(t, r, []byte(`{"model":"tokamak/auto","messages":[{"role":"assistant","content":"x"}]}`))
	require.NoError(t, err)
	require.Equal(t, ReasonNoRequestText, d.Reason)
	require.Equal(t, "mock/large", d.Model)
	require.Empty(t, cls.calls)
}

func TestRoute_CandidateWalk(t *testing.T) {
	t.Run("an unavailable model yields to the next in its tier", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("frontier", 0.9)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large-b"), nil)
		d, err := route(t, r, chatBody("hard"))
		require.NoError(t, err)
		require.Equal(t, "mock/large-b", d.Model)
		require.Equal(t, []Rejection{{Model: "mock/large", Tier: "frontier", Reason: RejectUnavailable}}, d.Rejected)
	})
	t.Run("an empty tier escalates before it downgrades", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("fast", 0.9)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/medium", "mock/large"), nil)
		d, err := route(t, r, chatBody("hi"))
		require.NoError(t, err)
		require.Equal(t, "mock/medium", d.Model)
		require.Equal(t, "balanced", d.Tier)
	})
	t.Run("the strongest tier falls back downward", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("frontier", 0.9)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium"), nil)
		d, err := route(t, r, chatBody("hard"))
		require.NoError(t, err)
		require.Equal(t, "mock/medium", d.Model)
	})
	t.Run("a System One model is never dispatched a generation", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("fast", 0.9)}
		res := resolverWith("mock/small", "mock/medium")
		res.kinds["mock/small"] = domainmodel.ProviderJev
		r, _ := newTestRouter(validPolicy(), cls, res, nil)
		d, err := route(t, r, chatBody("hi"))
		require.NoError(t, err)
		require.Equal(t, "mock/medium", d.Model)
		require.Equal(t, RejectNotGenerative, d.Rejected[0].Reason)
	})
	t.Run("nothing servable is a NoCandidateError", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("fast", 0.9)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith(), nil)
		_, err := route(t, r, chatBody("hi"))
		var nc *NoCandidateError
		require.ErrorAs(t, err, &nc)
		require.False(t, nc.Denied)
	})
}

func TestRoute_AccessPolicyExcludedCandidateIsNeverChosen(t *testing.T) {
	// The org allows only the medium model, in block mode. Classified fast,
	// the router must skip mock/small and land on mock/medium — never the
	// excluded model, whatever the classifier says.
	set := accesspolicy.NewSet(accesspolicy.Policy{
		ScopeKind: accesspolicy.ScopeOrg, AllowedModels: []string{"mock/medium"}, EnforcementMode: accesspolicy.ModeBlock,
	})
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), fakeAccess{set: set})
	d, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Equal(t, "mock/medium", d.Model)
	require.Equal(t, Rejection{Model: "mock/small", Tier: "fast", Reason: RejectAccessPolicy}, d.Rejected[0])

	for _, choice := range []string{"fast", "balanced", "frontier"} {
		cls.answer = classified(choice, 0.99)
		d, err := route(t, r, chatBody("ask "+choice))
		require.NoError(t, err)
		require.Equal(t, "mock/medium", d.Model, "classified %s", choice)
	}

	t.Run("every candidate refused is a denial", func(t *testing.T) {
		deny := accesspolicy.NewSet(accesspolicy.Policy{
			ScopeKind: accesspolicy.ScopeOrg, AllowedModels: []string{"other/model"}, EnforcementMode: accesspolicy.ModeBlock,
		})
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large", "mock/large-b"), fakeAccess{set: deny})
		_, err := route(t, r, chatBody("hi"))
		var nc *NoCandidateError
		require.ErrorAs(t, err, &nc)
		require.True(t, nc.Denied)
	})
	t.Run("observe mode dispatches and flags", func(t *testing.T) {
		observe := accesspolicy.NewSet(accesspolicy.Policy{
			ScopeKind: accesspolicy.ScopeOrg, AllowedModels: []string{"other/model"}, EnforcementMode: accesspolicy.ModeObserve,
		})
		cls := &fakeClassifier{answer: classified("fast", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small"), fakeAccess{set: observe})
		d, err := route(t, r, chatBody("hi"))
		require.NoError(t, err)
		require.Equal(t, "mock/small", d.Model)
		require.True(t, d.AccessPolicyObserved)
	})
	t.Run("a policy that cannot be loaded fails closed", func(t *testing.T) {
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small"), fakeAccess{err: errors.New("db down")})
		_, err := route(t, r, chatBody("hi"))
		require.Error(t, err)
	})
}

func TestRoute_ContextWindow(t *testing.T) {
	res := resolverWith("mock/small", "mock/medium", "mock/large")
	res.models["mock/small"].TokenLimits = &domainmodel.TokenLimits{ContextLength: 8000}
	res.models["mock/medium"].TokenLimits = &domainmodel.TokenLimits{ContextLength: 200000}
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	r, _ := newTestRouter(validPolicy(), cls, res, nil)
	req := Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectChat, Body: chatBody("summarize"), EstimatedInputTokens: 50000}
	d, err := r.Route(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "mock/medium", d.Model)
	require.Equal(t, RejectContextWindow, d.Rejected[0].Reason)

	// Nothing declares a window big enough: the first window-only rejection
	// serves rather than refusing on a bytes/4 estimate.
	res.models["mock/medium"].TokenLimits.ContextLength = 8000
	res.models["mock/large"].TokenLimits = &domainmodel.TokenLimits{ContextLength: 8000}
	d, err = r.Route(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.Model)
	require.True(t, d.ContextWindowIgnored)
}

func TestRoute_ClassificationIsCachedPerHumanTurn(t *testing.T) {
	cls := &fakeClassifier{answer: classified("balanced", 0.8)}
	r, repo := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)

	first, err := route(t, r, chatBody("write a function"))
	require.NoError(t, err)
	require.False(t, first.Cached)

	// A tool-loop turn: same human text, new tool results. Same model, no
	// second classifier call.
	loop := []byte(`{"model":"tokamak/auto","messages":[{"role":"user","content":"write a function"},` +
		`{"role":"assistant","content":"calling tool"},{"role":"tool","content":"result"}]}`)
	second, err := route(t, r, loop)
	require.NoError(t, err)
	require.True(t, second.Cached)
	require.Equal(t, first.Model, second.Model)
	require.Len(t, cls.calls, 1)

	// A new policy revision is a new question.
	_, err = r.policies.Save(context.Background(), validPolicyWithVersion(repo.def.Version))
	require.NoError(t, err)
	_, err = route(t, r, chatBody("write a function"))
	require.NoError(t, err)
	require.Len(t, cls.calls, 2)

	// Previews never read or write the cache.
	_, err = r.Preview(context.Background(), repo.def, Request{Dialect: DialectChat, Body: chatBody("write a function")})
	require.NoError(t, err)
	require.Len(t, cls.calls, 3)
}

func validPolicyWithVersion(v int) *Policy {
	p := validPolicy()
	p.Version = v
	return p
}

func TestRoute_OrganizationOverrideGovernsItsOrganization(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	r, repo := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large", "org/small"), nil)
	org := uint(7)
	own := validPolicy()
	own.OrganizationID = &org
	own.Tiers[0].Models = []string{"org/small"}
	repo.byOrg = map[uint]*Policy{7: own}

	d, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Equal(t, "org/small", d.Model)
	require.Equal(t, "organization", d.PolicyScope)

	// Other organizations keep the platform default.
	d, err = r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 8}, Dialect: DialectChat, Body: chatBody("hi")})
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.Model)

	// Switching the override off disables the virtual model for org 7 only.
	off := validPolicy()
	off.OrganizationID = &org
	off.Enabled = false
	_, err = r.policies.Save(context.Background(), off)
	require.NoError(t, err)
	d, err = route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Nil(t, d)
	_, enabled := r.Enabled(context.Background(), 8)
	require.True(t, enabled)
}

func TestService_EffectiveIsCachedAndWritesPurge(t *testing.T) {
	repo := &memRepo{def: validPolicy()}
	svc := NewService(repo, nil)
	for i := 0; i < 3; i++ {
		_, err := svc.Effective(context.Background(), 7)
		require.NoError(t, err)
	}
	require.Equal(t, 2, repo.gets, "one org read and one default read, then cached")

	_, err := svc.Save(context.Background(), validPolicy())
	require.NoError(t, err)
	_, err = svc.Effective(context.Background(), 7)
	require.NoError(t, err)
	require.Equal(t, 4, repo.gets, "a save purges the cache")
}

func TestService_CheckValidatesAgainstTheCatalog(t *testing.T) {
	res := resolverWith("jev/jev-latest", "mock/small", "mock/medium", "mock/large", "mock/large-b", "jev/other")
	res.kinds["jev/jev-latest"] = domainmodel.ProviderJev
	res.kinds["jev/other"] = domainmodel.ProviderJev
	svc := NewService(&memRepo{}, res)
	ctx := context.Background()
	require.NoError(t, svc.Check(ctx, validPolicy()))

	p := validPolicy()
	p.ClassifierModel = "mock/small"
	require.ErrorContains(t, svc.Check(ctx, p), "must be a Jev")

	p = validPolicy()
	p.ClassifierModel = "jev/missing"
	require.ErrorContains(t, svc.Check(ctx, p), "not in the catalog")

	p = validPolicy()
	p.Tiers[0].Models = []string{"mock/unknown"}
	require.ErrorContains(t, svc.Check(ctx, p), "not in the catalog")

	p = validPolicy()
	p.Tiers[0].Models = []string{"jev/other"}
	require.ErrorContains(t, svc.Check(ctx, p), "cannot serve a generation")

	p = validPolicy()
	p.Tiers = p.Tiers[:1]
	err := svc.Check(ctx, p)
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeValidation))
}

func TestRoute_AFailedClassifierIsSkippedUntilItsBackoffEnds(t *testing.T) {
	cls := &fakeClassifier{err: errors.New("no answer within 1.5s")}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	now := time.Unix(1_790_000_000, 0)
	r.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		d, err := route(t, r, chatBody(fmt.Sprintf("ask %d", i)))
		require.NoError(t, err)
		require.Equal(t, ReasonClassifierFailed, d.Reason)
		require.Equal(t, "mock/large", d.Model)
	}
	require.Len(t, cls.calls, 1, "an outage costs one timeout, not one per request")

	now = now.Add(classifierBackoff)
	cls.err, cls.answer = nil, classified("fast", 0.9)
	d, err := route(t, r, chatBody("ask again"))
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.Model, "the classifier is retried once the backoff ends")
	require.Len(t, cls.calls, 2)
}

func TestRoute_CachedDecisionsCarryNoClassifierCost(t *testing.T) {
	cls := &fakeClassifier{answer: &Classification{Choice: "fast", Confidence: 0.9, InputTokens: 600, Latency: 280 * time.Millisecond}}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	first, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.Equal(t, 600, first.ClassifierInputTokens)
	require.Equal(t, int64(280), first.ClassifierLatencyMS)
	second, err := route(t, r, chatBody("hi"))
	require.NoError(t, err)
	require.True(t, second.Cached)
	require.Zero(t, second.ClassifierInputTokens, "summing classifier_input_tokens must count each call once")
	require.Zero(t, second.ClassifierLatencyMS)
}

func TestRoute_CacheOnlyNeverCallsTheClassifier(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.9)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	count := Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectMessages, CacheOnly: true,
		Body: []byte(`{"model":"tokamak/auto","messages":[{"role":"user","content":"hi"}]}`)}
	d, err := r.Route(context.Background(), count)
	require.NoError(t, err)
	require.Equal(t, ReasonClassifierSkipped, d.Reason)
	require.Equal(t, "mock/large", d.Model, "an unclassified count goes to the fallback tier")
	require.Empty(t, cls.calls)

	// Once the turn has been classified by a generation, a count reuses it.
	_, err = r.Route(context.Background(), Request{Subject: count.Subject, Dialect: DialectMessages, Body: count.Body})
	require.NoError(t, err)
	d, err = r.Route(context.Background(), count)
	require.NoError(t, err)
	require.Equal(t, "mock/small", d.Model)
	require.True(t, d.Cached)
	require.Len(t, cls.calls, 1)
}

func TestRoute_ContinuationStaysOnItsModel(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	res := resolverWith("mock/small", "mock/medium", "mock/large", "mock/large-b")
	res.providers["mock/small"], res.providers["mock/medium"], res.providers["mock/large"], res.providers["mock/large-b"] = 1, 1, 2, 3
	r, _ := newTestRouter(validPolicy(), cls, res, nil)
	followUp := []byte(`{"model":"tokamak/auto","previous_response_id":"resp_1","input":"yes, do it"}`)

	d, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectResponses, Body: followUp,
		Continuation: &Continuation{Model: "mock/large", ProviderID: 2}})
	require.NoError(t, err)
	require.Equal(t, "mock/large", d.Model, "a follow-up stays on the model that holds the conversation")
	require.Equal(t, ReasonContinuation, d.Reason)
	require.Empty(t, cls.calls, "no classification of a thin follow-up")

	t.Run("an unknown model still stays on the provider", func(t *testing.T) {
		d, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectResponses, Body: followUp,
			Continuation: &Continuation{ProviderID: 3}})
		require.NoError(t, err)
		require.Equal(t, "mock/large-b", d.Model, "classified fast, but only provider 3 holds the conversation")
		require.Contains(t, d.Rejected, Rejection{Model: "mock/small", Tier: "fast", Reason: RejectOtherProvider})
		require.False(t, d.ContinuationUnpinned)
	})
	t.Run("a provider with no candidate is not a refusal", func(t *testing.T) {
		d, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectResponses, Body: followUp,
			Continuation: &Continuation{ProviderID: 99}})
		require.NoError(t, err)
		require.Equal(t, "mock/small", d.Model)
		require.True(t, d.ContinuationUnpinned)
	})
	t.Run("a model the policy no longer lists is reclassified", func(t *testing.T) {
		d, err := r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7}, Dialect: DialectResponses, Body: followUp,
			Continuation: &Continuation{Model: "retired/model", ProviderID: 1}})
		require.NoError(t, err)
		require.Equal(t, "mock/small", d.Model)
		require.Equal(t, ReasonClassified, d.Reason)
	})
}

func TestRoute_BackoffIsPerPolicyAndIgnoresCancelledRequests(t *testing.T) {
	cls := &fakeClassifier{err: errors.New("no answer within 100ms")}
	r, repo := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	org := uint(7)
	own := validPolicy()
	own.OrganizationID = &org
	repo.byOrg = map[uint]*Policy{7: own}

	// Org 7's own policy fails and backs off...
	_, err := route(t, r, chatBody("ask 1"))
	require.NoError(t, err)
	_, err = route(t, r, chatBody("ask 2"))
	require.NoError(t, err)
	require.Len(t, cls.calls, 1)
	// ...but the platform policy other organizations use still asks.
	_, err = r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 8}, Dialect: DialectChat, Body: chatBody("ask 3")})
	require.NoError(t, err)
	require.Len(t, cls.calls, 2)

	// A caller that went away does not start a backoff.
	r2, _ := newTestRouter(validPolicy(), &fakeClassifier{err: context.Canceled}, resolverWith("mock/small", "mock/medium", "mock/large"), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = r2.Route(ctx, Request{Subject: Subject{OrganizationID: 8}, Dialect: DialectChat, Body: chatBody("x")})
	_, backingOff := r2.backingOff(backoffKey(validPolicy()))
	require.False(t, backingOff)
}

func TestRoute_RecordsTierRankAndBaseline(t *testing.T) {
	cls := &fakeClassifier{answer: classified("fast", 0.99)}
	r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large", "mock/large-b"), nil)

	d, err := route(t, r, chatBody("fix the typo"))
	require.NoError(t, err)
	require.Equal(t, 0, d.TierRank)
	require.Equal(t, "mock/large", d.BaselineModel, "a cheap route's baseline is the strongest tier's first candidate")

	cls.answer = classified("balanced", 0.99)
	d, err = route(t, r, chatBody("write a function"))
	require.NoError(t, err)
	require.Equal(t, 1, d.TierRank)

	cls.answer = classified("frontier", 0.99)
	d, err = route(t, r, chatBody("design a system"))
	require.NoError(t, err)
	require.Equal(t, 2, d.TierRank)
	require.Equal(t, d.Model, d.BaselineModel, "a request served by the strongest tier is its own baseline")

	t.Run("a strongest candidate this request found unservable is skipped", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("frontier", 0.99)}
		// mock/large is not in the catalog: the walk rejects it and serves
		// mock/large-b, which is then the baseline too.
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large-b"), nil)
		d, err := route(t, r, chatBody("design a system"))
		require.NoError(t, err)
		require.Equal(t, "mock/large-b", d.Model)
		require.Equal(t, "mock/large-b", d.BaselineModel)
	})

	t.Run("a strongest candidate a cheap route never reached is checked too", func(t *testing.T) {
		// mock/large is out of the catalog (an inactive model): a cheap route never
		// looks at it, but a baseline naming it has no catalog price, so the
		// report would count no saving for any request below the strongest tier.
		cls := &fakeClassifier{answer: classified("fast", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large-b"), nil)
		d, err := route(t, r, chatBody("fix the typo"))
		require.NoError(t, err)
		require.Equal(t, "mock/small", d.Model)
		require.Equal(t, "mock/large-b", d.BaselineModel)
		require.Empty(t, d.Rejected, "the baseline's own checks are not the request's rejections")
	})

	t.Run("an access policy that refuses the strongest candidate moves the baseline", func(t *testing.T) {
		set := accesspolicy.NewSet(accesspolicy.Policy{
			ScopeKind: accesspolicy.ScopeOrg, AllowedModels: []string{"mock/small", "mock/medium", "mock/large-b"},
			EnforcementMode: accesspolicy.ModeBlock,
		})
		cls := &fakeClassifier{answer: classified("fast", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large", "mock/large-b"), fakeAccess{set: set})
		d, err := route(t, r, chatBody("fix the typo"))
		require.NoError(t, err)
		require.Equal(t, "mock/large-b", d.BaselineModel, "a model this subject may not use was never the alternative")
	})

	t.Run("a cheap route with no servable strongest candidate has no baseline", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("fast", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium"), nil)
		d, err := route(t, r, chatBody("fix the typo"))
		require.NoError(t, err)
		require.Equal(t, "mock/small", d.Model)
		require.Empty(t, d.BaselineModel)
	})

	t.Run("no servable strongest candidate leaves the baseline empty", func(t *testing.T) {
		set := accesspolicy.NewSet(accesspolicy.Policy{
			ScopeKind: accesspolicy.ScopeOrg, AllowedModels: []string{"mock/medium"}, EnforcementMode: accesspolicy.ModeBlock,
		})
		cls := &fakeClassifier{answer: classified("frontier", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small", "mock/medium", "mock/large"), fakeAccess{set: set})
		d, err := route(t, r, chatBody("design a system"))
		require.NoError(t, err)
		require.Equal(t, "mock/medium", d.Model)
		require.Equal(t, 1, d.TierRank, "walked down from the strongest tier")
		require.Empty(t, d.BaselineModel)
	})

	t.Run("the rank and baseline are in the routing record", func(t *testing.T) {
		cls.answer = classified("fast", 0.99)
		d, err := route(t, r, chatBody("hello there"))
		require.NoError(t, err)
		require.Contains(t, string(d.JSON()), `"tier_rank":0`)
		require.Contains(t, string(d.JSON()), `"baseline_model":"mock/large"`)
	})
}

// ── strengths and the native API ────────────────────────────────────────────

func strengthPolicy() *Policy {
	p := validPolicy()
	p.Tasks = DefaultTasks()
	p.TaskMinConfidence = DefaultTaskMinConfidence
	p.Tiers[2].Models = []string{"openai/astra", "anthropic/fable"}
	p.Tiers[2].Strengths = map[string][]string{"openai/astra": {"math", "research"}, "anthropic/fable": {"coding", "frontend"}}
	return p
}

func withTask(c *Classification, task string, confidence float64) *Classification {
	c.Extra = map[string]ChoiceAnswer{TaskQuestionID: {Type: "choice", Choice: task, Confidence: confidence}}
	return c
}

func routeDialect(t *testing.T, r *Router, dialect Dialect, body []byte) (*Decision, error) {
	t.Helper()
	return r.Route(context.Background(), Request{Subject: Subject{OrganizationID: 7, UserID: 3}, Dialect: dialect, Body: body})
}

func messagesBody(ask string) []byte {
	return []byte(`{"model":"tokamak/auto","max_tokens":64,"messages":[{"role":"user","content":` + mustJSON(ask) + `}]}`)
}

func TestRoute_TheStrongModelOfTheTierServesItsKindOfWork(t *testing.T) {
	res := resolverWith("mock/small", "mock/medium", "openai/astra", "anthropic/fable")
	cls := &fakeClassifier{answer: withTask(classified("frontier", 0.95), "coding", 0.9)}
	r, _ := newTestRouter(strengthPolicy(), cls, res, nil)

	d, err := route(t, r, chatBody("rewrite the payment module"))
	require.NoError(t, err)
	require.Equal(t, "anthropic/fable", d.Model, "fable is strong at coding, so it goes before the tier's first model")
	require.Equal(t, "coding", d.Task)
	require.True(t, d.TaskApplied)
	require.Equal(t, PickedByStrength, d.PickedBy)
	require.Contains(t, cls.calls[0].Extra, TaskQuestionID, "the kind of work is asked in the same call")
	require.Len(t, cls.calls, 1)

	cls.answer = withTask(classified("frontier", 0.95), "math", 0.9)
	d, err = route(t, r, chatBody("prove the bound"))
	require.NoError(t, err)
	require.Equal(t, "openai/astra", d.Model)
	require.Empty(t, d.PickedBy, "astra is the tier's first model anyway: its order decided")

	cls.answer = withTask(classified("frontier", 0.95), "coding", 0.3)
	d, err = route(t, r, chatBody("something vague"))
	require.NoError(t, err)
	require.Equal(t, "openai/astra", d.Model, "below the task floor the tier's own order serves")
	require.Equal(t, "coding", d.Task, "the answer is still recorded")
	require.False(t, d.TaskApplied)

	cls.answer = withTask(classified("frontier", 0.95), "poetry", 0.99)
	d, err = route(t, r, chatBody("a sonnet"))
	require.NoError(t, err)
	require.Empty(t, d.Task, "an option that is not one of the policy's kinds is ignored")

	t.Run("a strong model that cannot serve yields to the tier's order", func(t *testing.T) {
		cls := &fakeClassifier{answer: withTask(classified("frontier", 0.95), "coding", 0.9)}
		r, _ := newTestRouter(strengthPolicy(), cls, resolverWith("mock/small", "mock/medium", "openai/astra"), nil)
		d, err := route(t, r, chatBody("rewrite the payment module"))
		require.NoError(t, err)
		require.Equal(t, "openai/astra", d.Model)
		require.Empty(t, d.PickedBy)
		require.Equal(t, Rejection{Model: "anthropic/fable", Tier: "frontier", Reason: RejectUnavailable}, d.Rejected[0])
	})

	t.Run("a policy without tasks asks only the tier", func(t *testing.T) {
		cls := &fakeClassifier{answer: classified("fast", 0.99)}
		r, _ := newTestRouter(validPolicy(), cls, resolverWith("mock/small"), nil)
		_, err := route(t, r, chatBody("hi"))
		require.NoError(t, err)
		require.Empty(t, cls.calls[0].Extra)
	})
}

func TestRoute_PreferNativeAPIOrdersByTheRequestsAPI(t *testing.T) {
	p := strengthPolicy()
	p.PreferNativeAPI = true
	res := resolverWith("mock/small", "mock/medium", "openai/astra", "anthropic/fable")
	cls := &fakeClassifier{answer: withTask(classified("frontier", 0.95), "architecture", 0.9)}
	r, _ := newTestRouter(p, cls, res, nil)

	d, err := routeDialect(t, r, DialectMessages, messagesBody("design the gateway"))
	require.NoError(t, err)
	require.Equal(t, "anthropic/fable", d.Model, "Claude Code speaks Messages: the Anthropic model goes first")
	require.Equal(t, PickedByNativeAPI, d.PickedBy)

	d, err = routeDialect(t, r, DialectChat, chatBody("design the gateway"))
	require.NoError(t, err)
	require.Equal(t, "openai/astra", d.Model, "Chat Completions has no native family: the tier's order")

	cls.answer = withTask(classified("frontier", 0.95), "math", 0.9)
	d, err = routeDialect(t, r, DialectMessages, messagesBody("prove the bound"))
	require.NoError(t, err)
	require.Equal(t, "openai/astra", d.Model, "a strength outranks the API preference")
	require.Empty(t, d.PickedBy)

	t.Run("without a classification the preference still orders", func(t *testing.T) {
		cls := &fakeClassifier{err: errors.New("down")}
		r, _ := newTestRouter(p, cls, res, nil)
		d, err := routeDialect(t, r, DialectMessages, messagesBody("anything"))
		require.NoError(t, err)
		require.Equal(t, ReasonClassifierFailed, d.Reason)
		require.Equal(t, "anthropic/fable", d.Model)
		require.Empty(t, d.Task)
	})
}

func TestPreference_Order(t *testing.T) {
	tier := Tier{Name: "frontier", Models: []string{"openai/a", "google/b", "anthropic/c", "anthropic/d"},
		Strengths: map[string][]string{"anthropic/d": {"coding"}, "google/b": {"coding"}}}
	require.Equal(t, tier.Models, preference{}.order(tier), "no preference: the listed order, untouched")
	require.Equal(t, []string{"google/b", "anthropic/d", "openai/a", "anthropic/c"}, preference{task: "coding"}.order(tier))
	require.Equal(t, []string{"anthropic/d", "google/b", "anthropic/c", "openai/a"},
		preference{task: "coding", native: true, dialect: DialectMessages}.order(tier), "strength first, the API breaks ties")
	require.Equal(t, []string{"openai/a", "google/b", "anthropic/c", "anthropic/d"}, tier.Models, "the policy's slice is not reordered in place")
}
