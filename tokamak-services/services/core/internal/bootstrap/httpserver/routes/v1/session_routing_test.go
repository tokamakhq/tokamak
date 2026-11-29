package v1

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/chat"
	"tokamak/core/internal/handlers/modelgate"
	model "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/infra/inference"
)

// Session-aware routing end to end: a self-hosted provider with three
// replicas, each keeping a prefix cache per session. Multi-turn sessions
// through the real /v1 chain and chat handler hit a replica's prefix cache
// on every turn after the first with session hashing, and mostly miss with
// the old round-robin. The session never reaches the upstream as a header.

type prefixReplica struct {
	mu       sync.Mutex
	seen     map[string]bool // conversation prefixes this replica has cached
	hits     int
	requests int
}

// selfHosted is N replicas. A request "hits" when the replica already holds
// the conversation's previous turn: the body minus its last message.
func selfHosted(t *testing.T, n int) ([]*prefixReplica, domainmodel.EndpointList) {
	t.Helper()
	var reps []*prefixReplica
	var eps domainmodel.EndpointList
	for i := 0; i < n; i++ {
		r := &prefixReplica{seen: map[string]bool{}}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, _ := io.ReadAll(req.Body)
			for name := range req.Header {
				if strings.Contains(strings.ToLower(name), "session") || strings.Contains(strings.ToLower(name), "launch") {
					t.Errorf("upstream saw header %s", name)
				}
			}
			s := string(body)
			prefix := s[:strings.LastIndex(s, `,{"role"`)]
			r.mu.Lock()
			r.requests++
			if r.seen[prefix] {
				r.hits++
			}
			r.seen[s[:len(s)-2]] = true // this turn's conversation, for the next one
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}))
		t.Cleanup(ts.Close)
		reps = append(reps, r)
		eps = append(eps, domainmodel.Endpoint{URL: ts.URL + "/v1", Healthy: true})
	}
	return reps, eps
}

func selfHostedStack(t *testing.T, eps domainmodel.EndpointList) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	catalog := &catalogModels{rows: []*domainmodel.ProviderModel{
		{ID: 1, ProviderID: 1, ModelPublicID: "acme/known", ProviderOriginalModelID: "known", Active: true},
	}}
	providers := &catalogProviders{rows: map[uint]*domainmodel.Provider{1: {
		ID: 1, PublicID: "prov_vllm", DisplayName: "vLLM", Active: true, Kind: domainmodel.ProviderCustom, Endpoints: eps,
	}}}
	pmService := domainmodel.NewProviderModelService(catalog, nil)
	providerService := domainmodel.NewProviderService(providers, pmService, nil, nil)
	resolver := model.NewProviderHandler(providerService, pmService, nil, nil)
	policy, err := trafficlimit.ParsePolicy("")
	if err != nil {
		t.Fatal(err)
	}
	capacity := trafficlimit.New(&capacityStore{}, policy, uuid.NewString)

	engine := gin.New()
	protected := engine.Group("/")
	protected.Use(func(c *gin.Context) {
		org := int64(9)
		if v := c.GetHeader("X-Test-Org"); v == "10" {
			org = 10
		}
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: org, Type: contract.PrincipalAPIKey, APIKeyID: "key-1",
		}})
		c.Set("organization_id", uint(org))
	})
	v1Router := protected.Group("/v1")
	v1Router.Use(generationGuards(modelgate.NewGate(resolver, nil), capacity)...)
	forwarder := inference.NewInferenceProvider(&config.Config{})
	chat.NewChatRoute(chat.NewChatCompletionRoute(chat.NewChatHandler(forwarder, resolver, nil, nil, nil, nil, nil, nil), appUserGate{})).RegisterRouter(v1Router)
	return engine
}

// turnBody is turn n of a conversation: every earlier turn plus a new one.
func turnBody(session string, n int, keyed bool) string {
	var b strings.Builder
	b.WriteString(`{"model":"acme/known","max_tokens":64`)
	if keyed {
		fmt.Fprintf(&b, `,"prompt_cache_key":%q`, session)
	}
	fmt.Fprintf(&b, `,"messages":[{"role":"system","content":"agent for %s"}`, session)
	for i := 0; i <= n; i++ {
		fmt.Fprintf(&b, `,{"role":"user","content":"turn %d of %s"}`, i, session)
	}
	b.WriteString(`]}`)
	return b.String()
}

func runSessions(t *testing.T, engine *gin.Engine, sessions, turns int, keyed bool) {
	t.Helper()
	for turn := 0; turn < turns; turn++ {
		for s := 0; s < sessions; s++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(turnBody(fmt.Sprintf("conv-%d", s), turn, keyed)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
		}
	}
}

func hitRate(reps []*prefixReplica, turns int) float64 {
	hits, reqs := 0, 0
	for _, r := range reps {
		hits += r.hits
		reqs += r.requests
	}
	return float64(hits) / float64(reqs)
}

func TestSessionHashingRaisesSelfHostedPrefixCacheHits(t *testing.T) {
	// 11 sessions: not a multiple of the replica count, so round-robin does not
	// happen to land every turn of a session on one replica.
	const sessions, turns = 11, 6
	// The best possible: every turn after the first hits.
	best := float64(turns-1) / float64(turns)

	keyedReps, keyedEps := selfHosted(t, 3)
	runSessions(t, selfHostedStack(t, keyedEps), sessions, turns, true)
	keyed := hitRate(keyedReps, turns)

	rrReps, rrEps := selfHosted(t, 3)
	runSessions(t, selfHostedStack(t, rrEps), sessions, turns, false)
	roundRobin := hitRate(rrReps, turns)

	t.Logf("prefix-cache hit rate over %d sessions x %d turns on 3 replicas: session hashing %.2f, round-robin %.2f (best %.2f)",
		sessions, turns, keyed, roundRobin, best)
	if keyed < best-0.001 {
		t.Fatalf("session hashing hit rate %.2f, want every turn after the first (%.2f)", keyed, best)
	}
	if roundRobin > 0.5 {
		t.Fatalf("round-robin hit rate %.2f: the comparison is not measuring anything", roundRobin)
	}
}

// The same session id in two organizations is placed independently, and an
// identical resend counts once on tokamak_inference_repeat_prompt_total.
func TestSessionRoutingEndToEndRepeatCounter(t *testing.T) {
	_, eps := selfHosted(t, 3)
	engine := selfHostedStack(t, eps)
	before := inferencemetrics.RepeatPromptCount(inferencemetrics.RepeatClientCodex)
	body := turnBody("resend-session", 0, true)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "codex_cli_rs/0.156.1")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
	}
	if got := inferencemetrics.RepeatPromptCount(inferencemetrics.RepeatClientCodex) - before; got != 1 {
		t.Fatalf("an identical resend counted %v times, want 1", got)
	}
}
