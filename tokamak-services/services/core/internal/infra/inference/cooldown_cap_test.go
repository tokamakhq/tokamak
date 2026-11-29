package inference

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

// The gate: an injected upstream 429 with Retry-After: 900 parks the
// refused model for no more than 60 s, and the other models on the same
// provider stay admissible.
//
// The ceiling is exercised twice: through the runtime fallback
// (defaultCooldownMax, a provider with no ceiling resolver) and through the
// value the environment defaults produce (config.Load with nothing set), so
// both are held to 60 s. The global runtime snapshot is deliberately not
// published: it cannot be unpublished, and every later test in the package
// would inherit it.
func TestAnInjected429ParksTheModelForAtMostSixtySeconds(t *testing.T) {
	shipped := shippedConfig(t).InferenceCooldownMax
	for _, tc := range []struct {
		name    string
		ceiling func() time.Duration
	}{
		{"runtime fallback, no configuration", nil},
		{"shipped environment default", func() time.Duration { return shipped }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits++
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "900")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
			}))
			t.Cleanup(upstream.Close)

			repo := &capacityRepository{active: map[string]bool{}, cool: map[string]bool{}}
			policy, _ := trafficlimit.ParsePolicy("")
			ip := NewInferenceProvider(nil)
			// nil is a provider with no ceiling resolver: cooldownMaxNow falls
			// back to defaultCooldownMax, the runtime fallback.
			ip.cooldownMax = tc.ceiling
			ip.capacity = trafficlimit.New(repo, policy, uuid.NewString)
			provider := &domainmodel.Provider{PublicID: "lab", Kind: domainmodel.ProviderAnthropic, BaseURL: upstream.URL,
				Metadata: map[string]string{"capacity_group": "lab-cap"}}
			cred := credentialsource.ProviderKey("fixture-not-a-real-secret")

			rec := httptest.NewRecorder()
			status, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
				Provider: provider, Path: "messages", Credential: cred, Model: "claude-opus-x",
				Body: []byte(`{"model":"claude-opus-x","max_tokens":1}`),
			})
			if err != nil || status != http.StatusTooManyRequests || hits != 1 {
				t.Fatalf("forward status=%d hits=%d err=%v", status, hits, err)
			}
			// The client still sees the upstream's own answer; the cap is on
			// how long Tokamak parks the model, not on what it relays.
			if rec.Header().Get("Retry-After") != "900" {
				t.Fatalf("the upstream's Retry-After was not relayed: %q", rec.Header().Get("Retry-After"))
			}

			key := "model:lab-cap|claude-opus-x"
			parked, ok := repo.parked[key]
			if !ok {
				t.Fatalf("the refused model was not parked: %v", repo.parked)
			}
			if parked > 60*time.Second || parked <= 0 {
				t.Fatalf("a Retry-After: 900 parked the model for %v; the cap is 60s", parked)
			}
			if len(repo.parked) != 1 {
				t.Fatalf("a model 429 parked more than the model: %v", repo.parked)
			}

			// The refused model is refused; its siblings are not.
			if _, lease, err := ip.ReservePassthrough(context.Background(), provider, cred, 0, "claude-opus-x"); err == nil || lease != nil {
				t.Fatal("the refused model is not in cooldown")
			}
			for _, sibling := range []string{"claude-sonnet-x", "claude-haiku-x"} {
				_, lease, err := ip.ReservePassthrough(context.Background(), provider, cred, 0, sibling)
				if err != nil || lease == nil {
					t.Fatalf("sibling %q was blocked by another model's 429: %v", sibling, err)
				}
				lease.Release()
			}
		})
	}
}

// An operator can still choose a longer ceiling, up to the 15-minute clamp
// the store enforces; the 60 s is a default, not a new hard limit.
func TestAnOperatorCeilingAboveTheDefaultIsHonoured(t *testing.T) {
	ip := NewInferenceProvider(nil)
	ip.cooldownMax = func() time.Duration { return 5 * time.Minute }
	if got := retryDelay(http.Header{"Retry-After": []string{"900"}}, ip.cooldownMaxNow()); got != 5*time.Minute {
		t.Fatalf("retryDelay under a 5m ceiling = %v", got)
	}
	if trafficlimit.MaxCooldown != 15*time.Minute {
		t.Fatalf("the operator ceiling moved: MaxCooldown = %v", trafficlimit.MaxCooldown)
	}
}

func shippedConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("DB_POSTGRESQL_WRITE_DSN", "postgres://test:test@localhost:5432/test")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}
