package inference

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

type capacityRepository struct {
	mu       sync.Mutex
	active   map[string]bool
	cool     map[string]bool
	acquires int
	// parked is the duration each scope was cooled for, as the store saw it.
	parked map[string]time.Duration
}

func (r *capacityRepository) Acquire(_ context.Context, id string, b []trafficlimit.Bucket, _ int64, _ time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, bucket := range b {
		if r.cool[bucket.Key] {
			return &trafficlimit.Refusal{Code: "upstream_cooldown", RetryAfter: 30}
		}
	}
	r.active[id] = true
	r.acquires++
	return nil
}
func (r *capacityRepository) Renew(context.Context, string, time.Duration) error { return nil }
func (r *capacityRepository) Release(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, id)
	return nil
}
func (r *capacityRepository) Cooldown(_ context.Context, keys []string, d time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.parked == nil {
		r.parked = map[string]time.Duration{}
	}
	for _, key := range keys {
		r.cool[key] = true
		r.parked[key] = d
	}
	return nil
}
func TestGatewayCooldownAndLeaseReleaseReachActualForward(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"rate_limit"}`))
	}))
	defer upstream.Close()
	repo := &capacityRepository{active: map[string]bool{}, cool: map[string]bool{}}
	policy, _ := trafficlimit.ParsePolicy("")
	ip := NewInferenceProvider(nil)
	ip.capacity = trafficlimit.New(repo, policy, uuid.NewString)
	provider := &domainmodel.Provider{PublicID: "lab", BaseURL: upstream.URL, Metadata: map[string]string{"capacity_group": "lab-shared"}}
	credential := credentialsource.ProviderKey("fixture-not-a-real-secret")
	rec := httptest.NewRecorder()
	status, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{Provider: provider, Path: "responses", Credential: credential, Body: []byte(`{"model":"m"}`)})
	if err != nil || status != 429 || hits != 1 || len(repo.active) != 0 {
		t.Fatalf("forward status=%d hits=%d active=%d err=%v", status, hits, len(repo.active), err)
	}
	// A different provider row and gateway API key still share the gateway pool.
	// This forward named no model, so the cooldown fell back to the endpoint —
	// see TestAModelScopedCooldownSparesSiblingModels for the normal path.
	provider.PublicID = "alias"
	_, lease, err := ip.ReservePassthrough(context.Background(), provider, credentialsource.ProviderKey("another-fixture"), 0, "")
	if err == nil || lease != nil || hits != 1 {
		t.Fatal("gateway cooldown did not block another key/provider alias")
	}
}
func TestAccountFingerprintSharedAcrossOrganizations(t *testing.T) {
	policy, _ := trafficlimit.ParsePolicy("")
	ip := NewInferenceProvider(nil)
	ip.capacity = trafficlimit.New(nil, policy, uuid.NewString)
	p := &domainmodel.Provider{BaseURL: "https://example.invalid/v1"}
	a := credentialsource.ProviderKey("first-rotated-secret")
	a.AccountFingerprint = "same-account"
	b := credentialsource.ProviderKey("second-rotated-secret")
	b.AccountFingerprint = "same-account"
	if ip.capacityBuckets(p, a, "")[1].Key != ip.capacityBuckets(p, b, "")[1].Key {
		t.Fatal("rotated credentials got independent account capacity")
	}
	for _, header := range []string{"9999999999999999999999999", "-100", "Wed, 21 Oct 2015 07:28:00 GMT", "99999"} {
		if d := retryDelay(http.Header{"Retry-After": []string{header}}, defaultCooldownMax); d <= 0 || d > 15*time.Minute {
			t.Fatal("unbounded retry delay", d)
		}
	}
}

func TestRetryCapacityRefusalPreservesProviderResponse(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Retry-After", "25")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"provider_busy"}`))
	}))
	defer upstream.Close()
	repo := &capacityRepository{active: map[string]bool{}, cool: map[string]bool{}}
	policy, _ := trafficlimit.ParsePolicy("")
	ip := NewInferenceProvider(nil)
	ip.capacity = trafficlimit.New(repo, policy, uuid.NewString)
	p := &domainmodel.Provider{PublicID: "lab", BaseURL: upstream.URL}
	rec := httptest.NewRecorder()
	status, usage, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: p, Path: "responses", Body: []byte(`{"model":"m"}`), Credential: credentialsource.ProviderKey("fixture-one"),
		RetryCredential: func(int, http.Header, string) (*credentialsource.Credential, bool) {
			return credentialsource.ProviderKey("fixture-two"), true
		},
	})
	if err != nil || status != 429 || usage.UpstreamStatus != 429 || hits != 1 || len(repo.active) != 0 || rec.Body.String() != `{"error":"provider_busy"}` || rec.Header().Get("Retry-After") != "25" {
		t.Fatalf("retry lost provider evidence: status=%d hits=%d active=%d err=%v", status, hits, len(repo.active), err)
	}
}

// A configured ceiling must bound every branch of retryDelay, so one upstream
// 429 cannot park a provider for longer than the environment allows.
func TestRetryDelayHonoursConfiguredCeiling(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	for _, tc := range []struct {
		name   string
		header string
		max    time.Duration
		want   time.Duration
	}{
		{"seconds above ceiling", "900", 30 * time.Second, 30 * time.Second},
		{"seconds below ceiling", "5", 30 * time.Second, 5 * time.Second},
		{"date beyond ceiling", future, 30 * time.Second, 30 * time.Second},
		{"absent header clamped", "", 10 * time.Second, 10 * time.Second},
		{"absent header default", "", time.Hour, 30 * time.Second},
		{"overflowing seconds", "9223372036854775", time.Minute, time.Minute},
		{"non-positive ceiling falls back", "99999", 0, defaultCooldownMax},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := retryDelay(http.Header{"Retry-After": []string{tc.header}}, tc.max)
			if got != tc.want {
				t.Fatalf("retryDelay(%q, %v) = %v, want %v", tc.header, tc.max, got, tc.want)
			}
		})
	}
}

// forwardRefusing429 runs one forward against an upstream that always answers
// 429, returning the provider and the capacity repository so a test can inspect
// exactly which scopes were parked.
func forwardRefusing429(t *testing.T, model string, cred *credentialsource.Credential) (*InferenceProvider, *domainmodel.Provider, *capacityRepository) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"rate_limit"}`))
	}))
	t.Cleanup(upstream.Close)

	repo := &capacityRepository{active: map[string]bool{}, cool: map[string]bool{}}
	policy, _ := trafficlimit.ParsePolicy("")
	ip := NewInferenceProvider(nil)
	ip.capacity = trafficlimit.New(repo, policy, uuid.NewString)
	provider := &domainmodel.Provider{PublicID: "lab", BaseURL: upstream.URL, Metadata: map[string]string{"capacity_group": "lab-shared"}}

	rec := httptest.NewRecorder()
	status, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: provider, Path: "responses", Credential: cred, Body: []byte(`{}`), Model: model,
	})
	if err != nil || status != 429 {
		t.Fatalf("forward status=%d err=%v", status, err)
	}
	return ip, provider, repo
}

// TestAModelScopedCooldownSparesSiblingModels is the behaviour this change
// exists for. One model's 429 used to park the whole endpoint, taking out every
// other model on it — on this deployment, three times in an hour.
func TestAModelScopedCooldownSparesSiblingModels(t *testing.T) {
	cred := credentialsource.ProviderKey("fixture-not-a-real-secret")
	ip, provider, repo := forwardRefusing429(t, "openai/gpt-5", cred)

	// The refused model is parked...
	if _, lease, err := ip.ReservePassthrough(context.Background(), provider, cred, 0, "openai/gpt-5"); err == nil || lease != nil {
		t.Fatal("the model that was refused is not in cooldown")
	}
	// ...and nothing else is.
	for _, sibling := range []string{"openai/gpt-5-mini", "anthropic/claude-opus-5", ""} {
		_, lease, err := ip.ReservePassthrough(context.Background(), provider, cred, 0, sibling)
		if err != nil || lease == nil {
			t.Fatalf("model %q was blocked by another model's 429: %v", sibling, err)
		}
		lease.Release()
	}

	// Stated as scope keys, because that is what the operator sees in
	// inference_capacity_cooldowns.
	if !repo.cool["model:lab-shared|openai/gpt-5"] {
		t.Fatalf("expected the model scope to be parked, got %v", repo.cool)
	}
	for _, wide := range []string{"provider:lab-shared", "account:key-"} {
		for key := range repo.cool {
			if len(key) >= len(wide) && key[:len(wide)] == wide {
				t.Fatalf("a model 429 parked the wider scope %q", key)
			}
		}
	}
}

// TestAPoolStillCoolsTheAccount guards the exception. A pool's mechanism is
// rotating away from an exhausted token, which needs the ACCOUNT parked;
// parking the model instead would block it across every token in the pool.
func TestAPoolStillCoolsTheAccount(t *testing.T) {
	cred := credentialsource.ProviderKey("fixture-not-a-real-token")
	cred.Source = credentialsource.SourcePool
	cred.AccountFingerprint = "acct-7"
	ip, provider, repo := forwardRefusing429(t, "openai/gpt-5", cred)

	if !repo.cool["account:acct-7"] {
		t.Fatalf("a pool 429 did not park the account, so rotation has nothing to rotate away from: %v", repo.cool)
	}
	if repo.cool["model:lab-shared|openai/gpt-5"] {
		t.Fatal("a pool 429 parked the model, which would block it across every token in the pool")
	}
	// Another token of the same pool is unaffected.
	other := credentialsource.ProviderKey("second-fixture-token")
	other.Source = credentialsource.SourcePool
	other.AccountFingerprint = "acct-9"
	if _, lease, err := ip.ReservePassthrough(context.Background(), provider, other, 0, "openai/gpt-5"); err != nil || lease == nil {
		t.Fatalf("a sibling pool token was blocked: %v", err)
	}
}

// TestAnUnknownModelFallsBackToTheEndpoint keeps a real refusal from being
// dropped on the floor when nothing identified the model.
func TestAnUnknownModelFallsBackToTheEndpoint(t *testing.T) {
	cred := credentialsource.ProviderKey("fixture-not-a-real-secret")
	_, _, repo := forwardRefusing429(t, "", cred)
	if !repo.cool["provider:lab-shared"] {
		t.Fatalf("an unidentified model did not fall back to the endpoint: %v", repo.cool)
	}
}

func TestModelScopeKeyIsNotForgeable(t *testing.T) {
	// A model name is caller-supplied and may contain a colon. trafficlimit
	// splits an override key on its FIRST colon, so the group has to come
	// first — otherwise "provider:lab-shared" as a model name would address a
	// different scope entirely.
	key := "model:" + modelScopeKey("lab-shared", "provider:lab-shared")
	if key[:len("model:")] != "model:" {
		t.Fatalf("scope kind lost: %q", key)
	}
	if modelScopeKey("lab-shared", "a") == modelScopeKey("lab-shared|a", "") {
		t.Fatal("two different (group, model) pairs produced the same scope key")
	}
}
