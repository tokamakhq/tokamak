package insightsummarizer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/insightsummary"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
)

type fakeOrgs struct {
	models map[uint]string
	calls  int
}

func (f *fakeOrgs) ResolveInternalModel(_ context.Context, id *uint) string {
	f.calls++
	if id == nil {
		return ""
	}
	return f.models[*id]
}

func orgs(m map[uint]string) *fakeOrgs { return &fakeOrgs{models: m} }

type fakeResolver struct {
	calls    []string
	err      error
	upstream string
	provider *domainmodel.Provider
}

func (f *fakeResolver) SelectProviderModelForModelPublicID(_ context.Context, id string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	f.calls = append(f.calls, id)
	if f.err != nil {
		return nil, nil, f.err
	}
	p := f.provider
	if p == nil {
		p = &domainmodel.Provider{PublicID: "p1", DisplayName: "Jan Router", Kind: domainmodel.ProviderKind("custom"), BaseURL: "http://router.internal/v1"}
	}
	return &domainmodel.ProviderModel{ModelPublicID: id, ProviderOriginalModelID: f.upstream}, p, nil
}

// fakeAnswer is one upstream attempt's outcome.
type fakeAnswer struct {
	status int
	body   string
	header http.Header
}

// fakeForwarder plays the shared forward: it records the request, walks the
// scripted answers, and on a credential rejection asks RetryCredential exactly
// as inference.ForwardPassthrough does before moving to the next answer.
type fakeForwarder struct {
	reqs    []inference.PassthroughRequest
	creds   []*credentialsource.Credential // the credential each answer was produced with
	answers []fakeAnswer
	err     error
	block   time.Duration
}

func (f *fakeForwarder) ForwardPassthrough(ctx context.Context, w http.ResponseWriter, req inference.PassthroughRequest) (int, *inference.PassthroughUsage, error) {
	f.reqs = append(f.reqs, req)
	if f.block > 0 {
		select {
		case <-time.After(f.block):
		case <-ctx.Done():
		}
	}
	if f.err != nil {
		return 0, nil, f.err
	}
	cred := req.Credential
	i := 0
	ans := f.answers[i]
	for (ans.status == 401 || ans.status == 403 || ans.status == 429) && req.RetryCredential != nil && i < len(f.answers)-1 {
		next, ok := req.RetryCredential(ans.status, ans.header, ans.body)
		if !ok {
			break
		}
		cred = next
		i++
		ans = f.answers[i]
	}
	f.creds = append(f.creds, cred)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ans.status)
	_, _ = w.Write([]byte(ans.body))
	usage := &inference.PassthroughUsage{UpstreamStatus: ans.status, ResponseHeader: ans.header, PromptTokens: 10, CompletionTokens: 5}
	if ans.status >= 400 {
		usage.ErrorBody = ans.body
	}
	if cred != nil && cred.IsPool() {
		usage.Credential = cred
	}
	return ans.status, usage, nil
}

func ok(body string) []fakeAnswer { return []fakeAnswer{{status: http.StatusOK, body: body}} }

type fakeSession struct {
	cred      *credentialsource.Credential
	observed  []int
	nextOK    bool
	nextCalls int
}

func (s *fakeSession) Credential() *credentialsource.Credential { return s.cred }
func (s *fakeSession) Observe(_ context.Context, obs claudepool.Observation) {
	s.observed = append(s.observed, obs.Status)
}
func (s *fakeSession) Next(_ context.Context, _ claudepool.Observation) (*credentialsource.Credential, bool) {
	s.nextCalls++
	if !s.nextOK {
		return nil, false
	}
	// The order falls through to the provider key, reported as nil.
	s.cred = nil
	return nil, true
}

type fakePool struct {
	begun   []claudepool.BeginRequest
	session *fakeSession
}

func (p *fakePool) Begin(_ context.Context, req claudepool.BeginRequest) PoolSession {
	p.begun = append(p.begun, req)
	if p.session == nil {
		return nil
	}
	return p.session
}

const okAnswer = `{"choices":[{"message":{"content":"{\"summary\":\"did things\"}"}}]}`
const okAnthropic = `{"type":"message","content":[{"type":"text","text":"{\"summary\":"},{"type":"text","text":"\"did things\"}"}],"usage":{"input_tokens":10,"output_tokens":5}}`

func anthropicProvider() *domainmodel.Provider {
	return &domainmodel.Provider{PublicID: "p-native", DisplayName: "Anthropic native", Kind: domainmodel.ProviderAnthropic, BaseURL: "https://api.anthropic.com/v1"}
}

func TestRoutedUsesTheOrganizationModelThroughTheSharedForward(t *testing.T) {
	ctx := context.Background()
	res := &fakeResolver{upstream: "claude-opus-5"}
	fwd := &fakeForwarder{answers: ok(okAnswer)}
	pool := &fakePool{}
	r := NewRouted(orgs(map[uint]string{7: " anthropic/claude-opus-5 "}), res, fwd, pool, "", nil, 0)

	if !r.RequiresOrganizationModel() || !r.Available(ctx, 7) || r.Available(ctx, 8) || r.Available(ctx, 0) {
		t.Fatal("availability should follow the organization's choice when there is no deployment default")
	}
	text, model, err := r.Complete(ctx, 7, "sys", "usr")
	if err != nil || text != `{"summary":"did things"}` || model != "anthropic/claude-opus-5" {
		t.Fatalf("complete = %q %q %v", text, model, err)
	}
	if len(res.calls) != 1 || res.calls[0] != "anthropic/claude-opus-5" {
		t.Fatalf("resolver calls = %v", res.calls)
	}
	// An OpenAI-compatible provider gets chat completions with the provider's
	// own model id, on its own credential, and the pool is never consulted.
	if len(fwd.reqs) != 1 {
		t.Fatalf("forwards = %d", len(fwd.reqs))
	}
	req := fwd.reqs[0]
	if req.Path != "/chat/completions" || req.Method != http.MethodPost || req.Provider.DisplayName != "Jan Router" || req.Model != "claude-opus-5" || req.Credential != nil || req.RetryCredential != nil {
		t.Fatalf("forward request = %+v", req)
	}
	if req.Header.Get("Content-Type") != "application/json" || req.CapacityTokens == 0 {
		t.Fatalf("headers/capacity = %v %d", req.Header, req.CapacityTokens)
	}
	var body chatRequest
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Model != "claude-opus-5" || body.Stream || body.MaxTokens != summaryMaxTokens || len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[0].Content != "sys" || body.Messages[1].Content != "usr" {
		t.Fatalf("upstream body = %+v", body)
	}
	if len(pool.begun) != 0 {
		t.Fatalf("pool consulted for a non-anthropic provider: %+v", pool.begun)
	}
}

func TestRoutedSpeaksAnthropicMessagesToNativeProvidersThroughThePool(t *testing.T) {
	ctx := context.Background()
	res := &fakeResolver{upstream: "claude-opus-5-20260901", provider: anthropicProvider()}
	fwd := &fakeForwarder{answers: ok(okAnthropic)}
	pooled := &credentialsource.Credential{Secret: "sk-ant-oat01-pooled", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	sess := &fakeSession{cred: pooled}
	pool := &fakePool{session: sess}
	r := NewRouted(orgs(map[uint]string{7: "anthropic/claude-opus-5"}), res, fwd, pool, "", nil, 0)

	text, model, err := r.Complete(ctx, 7, "summarise this session", "prompts…")
	if err != nil || text != `{"summary":"did things"}` || model != "anthropic/claude-opus-5" {
		t.Fatalf("complete = %q %q %v", text, model, err)
	}
	// The pool is asked with the request's real shape and the organization.
	if len(pool.begun) != 1 {
		t.Fatalf("pool begun %d times", len(pool.begun))
	}
	b := pool.begun[0]
	if b.OrgID == nil || *b.OrgID != 7 || b.ProviderKind != "anthropic" || len(b.ProviderEndpoints) == 0 || b.ProviderEndpoints[len(b.ProviderEndpoints)-1] != "https://api.anthropic.com/v1" {
		t.Fatalf("begin request = %+v", b)
	}
	if b.Shape.Model != "anthropic/claude-opus-5" || b.Shape.UpstreamModel != "claude-opus-5-20260901" || b.Shape.FirstSystemBlock != "summarise this session" {
		t.Fatalf("shape = %+v", b.Shape)
	}
	// The Messages shape goes to /messages on the pooled credential.
	req := fwd.reqs[0]
	if req.Path != "/messages" || req.Credential != pooled || req.RetryCredential == nil {
		t.Fatalf("forward request = path %q cred %+v retry %v", req.Path, req.Credential, req.RetryCredential != nil)
	}
	var body anthropicRequest
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Model != "claude-opus-5-20260901" || body.MaxTokens != summaryMaxTokens || body.System != "summarise this session" || len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != "prompts…" {
		t.Fatalf("anthropic body = %+v", body)
	}
	// The one answer is observed exactly once.
	if len(sess.observed) != 1 || sess.observed[0] != http.StatusOK || sess.nextCalls != 0 {
		t.Fatalf("observed = %v next=%d", sess.observed, sess.nextCalls)
	}
}

func TestRoutedRotatesThePoolCredentialOnRejectionAndObservesEachAnswerOnce(t *testing.T) {
	ctx := context.Background()
	pooled := &credentialsource.Credential{Secret: "pooled", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	limited := http.Header{"Retry-After": {"30"}}

	// 429 on the pooled token, rotation to the provider key, then a 200.
	sess := &fakeSession{cred: pooled, nextOK: true}
	fwd := &fakeForwarder{answers: []fakeAnswer{{status: 429, body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, header: limited}, {status: 200, body: okAnthropic}}}
	r := NewRouted(orgs(map[uint]string{1: "anthropic/claude-opus-5"}), &fakeResolver{upstream: "claude-opus-5", provider: anthropicProvider()}, fwd, &fakePool{session: sess}, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err != nil {
		t.Fatalf("rotation path: %v", err)
	}
	if sess.nextCalls != 1 || len(fwd.creds) != 1 || fwd.creds[0] != nil {
		t.Fatalf("rotation: next=%d served with %+v", sess.nextCalls, fwd.creds)
	}
	if len(sess.observed) != 2 || sess.observed[0] != 429 || sess.observed[1] != 200 {
		t.Fatalf("observed = %v", sess.observed)
	}

	// The pool declines to rotate: the 429 is the final answer, observed once,
	// and surfaces as the error.
	sess = &fakeSession{cred: pooled, nextOK: false}
	fwd = &fakeForwarder{answers: []fakeAnswer{{status: 429, body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, header: limited}, {status: 200, body: okAnthropic}}}
	r = NewRouted(orgs(map[uint]string{1: "anthropic/claude-opus-5"}), &fakeResolver{upstream: "claude-opus-5", provider: anthropicProvider()}, fwd, &fakePool{session: sess}, "", nil, 0)
	_, _, err := r.Complete(ctx, 1, "s", "u")
	if err == nil || !strings.Contains(err.Error(), "HTTP 429") || !strings.Contains(err.Error(), "rate_limit_error slow down") || !strings.Contains(err.Error(), "Anthropic native") {
		t.Fatalf("declined rotation: %v", err)
	}
	if len(sess.observed) != 1 || sess.observed[0] != 429 || fwd.creds[0] != pooled {
		t.Fatalf("declined rotation observed=%v served=%+v", sess.observed, fwd.creds)
	}

	// No session (pool does not apply): provider key, no hooks.
	fwd = &fakeForwarder{answers: ok(okAnthropic)}
	r = NewRouted(orgs(map[uint]string{1: "anthropic/claude-opus-5"}), &fakeResolver{upstream: "claude-opus-5", provider: anthropicProvider()}, fwd, &fakePool{}, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err != nil || fwd.reqs[0].Credential != nil || fwd.reqs[0].RetryCredential != nil {
		t.Fatalf("provider-key path: %v %+v", err, fwd.reqs[0])
	}
}

func TestRoutedFallsBackToTheDeploymentDefaultThenReportsNoModel(t *testing.T) {
	ctx := context.Background()
	res := &fakeResolver{}
	fwd := &fakeForwarder{answers: ok(okAnswer)}
	o := orgs(map[uint]string{})
	r := NewRouted(o, res, fwd, nil, "minimaxai/minimax-m2.5", nil, time.Second)
	// A deployment default answers Available without reading the organization.
	if r.RequiresOrganizationModel() || !r.Available(ctx, 3) || o.calls != 0 {
		t.Fatalf("default availability: requires=%v lookups=%d", r.RequiresOrganizationModel(), o.calls)
	}
	_, model, err := r.Complete(ctx, 3, "s", "u")
	if err != nil || model != "minimaxai/minimax-m2.5" || len(res.calls) != 1 || res.calls[0] != model {
		t.Fatalf("default path: %q %v calls=%v", model, err, res.calls)
	}
	// No provider-side id recorded: the catalog id itself goes upstream.
	var body chatRequest
	_ = json.Unmarshal(fwd.reqs[0].Body, &body)
	if body.Model != "minimaxai/minimax-m2.5" {
		t.Fatalf("upstream model = %q", body.Model)
	}

	none := NewRouted(orgs(map[uint]string{}), res, fwd, nil, "", nil, 0)
	if none.Available(ctx, 3) || !none.RequiresOrganizationModel() {
		t.Fatal("nothing configured should not be available")
	}
	if _, _, err := none.Complete(ctx, 3, "s", "u"); !errors.Is(err, insightsummary.ErrNoModel) {
		t.Fatalf("no model: %v", err)
	}
	if len(res.calls) != 1 {
		t.Fatal("no-model path must not touch the resolver")
	}
}

func TestRoutedPrefersTheOrganizationModelOverTheLegacyEndpoint(t *testing.T) {
	ctx := context.Background()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer ext-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(okAnswer))
	}))
	defer srv.Close()
	ext := New(srv.URL, "ext-key", "ext/model", time.Second)
	if ext == nil {
		t.Fatal("legacy client not built")
	}
	res := &fakeResolver{upstream: "opus"}
	fwd := &fakeForwarder{answers: ok(okAnswer)}
	r := NewRouted(orgs(map[uint]string{1: "anthropic/claude-opus-5"}), res, fwd, nil, "ignored/default", ext, time.Second)
	if r.RequiresOrganizationModel() || !r.Available(ctx, 2) {
		t.Fatal("legacy endpoint is a deployment-wide fallback")
	}
	// An organization with its own model never reaches the legacy endpoint.
	if _, model, err := r.Complete(ctx, 1, "s", "u"); err != nil || model != "anthropic/claude-opus-5" || hits != 0 {
		t.Fatalf("org model: %q %v hits=%d", model, err, hits)
	}
	// One without it uses the legacy endpoint, ahead of the routed default.
	if _, model, err := r.Complete(ctx, 2, "s", "u"); err != nil || model != "ext/model" || hits != 1 || len(res.calls) != 1 {
		t.Fatalf("legacy path: %q %v hits=%d calls=%v", model, err, hits, res.calls)
	}
}

func TestRoutedSurfacesResolutionUpstreamAndTimeoutFailures(t *testing.T) {
	ctx := context.Background()
	r := NewRouted(orgs(map[uint]string{1: "gone/model"}), &fakeResolver{err: errors.New("model not found in accessible providers")}, &fakeForwarder{answers: ok(okAnswer)}, nil, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err == nil || !strings.Contains(err.Error(), `"gone/model"`) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("resolution failure: %v", err)
	}

	throttled := &fakeForwarder{answers: []fakeAnswer{{status: 429, body: `{"error":{"message":"rate limited"}}`}}}
	r = NewRouted(orgs(map[uint]string{1: "a/b"}), &fakeResolver{upstream: "b"}, throttled, nil, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err == nil || !strings.Contains(err.Error(), "HTTP 429") || !strings.Contains(err.Error(), "rate limited") || !strings.Contains(err.Error(), "Jan Router") {
		t.Fatalf("upstream 429: %v", err)
	}

	empty := &fakeForwarder{answers: ok(`{"choices":[]}`)}
	r = NewRouted(orgs(map[uint]string{1: "a/b"}), &fakeResolver{upstream: "b"}, empty, nil, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err == nil || !strings.Contains(err.Error(), "no content") {
		t.Fatalf("empty answer: %v", err)
	}

	down := &fakeForwarder{err: errors.New("dial tcp: connection refused")}
	r = NewRouted(orgs(map[uint]string{1: "a/b"}), &fakeResolver{upstream: "b"}, down, nil, "", nil, 0)
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("transport failure: %v", err)
	}

	// The forward's upstream context is detached from ours, so the wait is
	// bounded here: a slow model is abandoned, not waited on.
	slow := &fakeForwarder{answers: ok(okAnswer), block: 300 * time.Millisecond}
	r = NewRouted(orgs(map[uint]string{1: "a/b"}), &fakeResolver{upstream: "b"}, slow, nil, "", nil, 40*time.Millisecond)
	start := time.Now()
	if _, _, err := r.Complete(ctx, 1, "s", "u"); err == nil || !strings.Contains(err.Error(), "no answer within") || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("timeout: %v after %s", err, time.Since(start))
	}
}

func TestParseAnthropicResponseShapes(t *testing.T) {
	if text, err := parseAnthropicResponse([]byte(okAnthropic), 200); err != nil || text != `{"summary":"did things"}` {
		t.Fatalf("joined text blocks: %q %v", text, err)
	}
	if _, err := parseAnthropicResponse([]byte(`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`), 401); err == nil || !strings.Contains(err.Error(), "HTTP 401: authentication_error invalid x-api-key") {
		t.Fatalf("error envelope: %v", err)
	}
	if _, err := parseAnthropicResponse([]byte(`{"type":"message","content":[{"type":"tool_use","id":"x"}]}`), 200); err == nil || !strings.Contains(err.Error(), "no content") {
		t.Fatalf("no text block: %v", err)
	}
	if _, err := parseAnthropicResponse([]byte(`<html>`), 502); err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("non-JSON error: %v", err)
	}
}
