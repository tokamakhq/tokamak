package v1

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/chat"
	"tokamak/core/internal/handlers/messages"
	"tokamak/core/internal/handlers/modelgate"
	model "tokamak/core/internal/handlers/models"
	response "tokamak/core/internal/handlers/responses"
	"tokamak/core/internal/handlers/systemone"
)

// The golden unknown-model test for model-first resolution. It runs the REAL dialect handlers behind the real /v1
// admission chain (generationGuards), once without the model gate (the old
// order: traffic-guard, then the handler's own resolution) and once with it,
// and pins:
//
//   - the public 404 body, byte for byte, per dialect: unchanged by the gate;
//   - that the 404 costs no traffic-guard/capacity transaction with the gate,
//     and exactly one without it;
//   - the new order: an unknown model's 404 now comes before traffic-guard's
//     422, 429 and 503; a body past 32 MiB still gets 413.

// ── catalog fakes: a real ProviderHandler over in-memory repositories ────

type catalogModels struct {
	domainmodel.ProviderModelRepository
	mu    sync.Mutex
	rows  []*domainmodel.ProviderModel
	reads int
}

func (m *catalogModels) FindByFilter(_ context.Context, f domainmodel.ProviderModelFilter, _ *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	var out []*domainmodel.ProviderModel
	for _, pm := range m.rows {
		if f.ModelPublicID != nil && pm.ModelPublicID != *f.ModelPublicID {
			continue
		}
		if f.Active != nil && pm.Active != *f.Active {
			continue
		}
		out = append(out, pm)
	}
	return out, nil
}

func (m *catalogModels) catalogReads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads
}

type catalogProviders struct {
	domainmodel.ProviderRepository
	rows map[uint]*domainmodel.Provider
}

func (p *catalogProviders) FindByIDs(_ context.Context, ids []uint) ([]*domainmodel.Provider, error) {
	var out []*domainmodel.Provider
	for _, id := range ids {
		if prov, ok := p.rows[id]; ok {
			out = append(out, prov)
		}
	}
	return out, nil
}

// ── traffic-guard store fake: counts capacity transactions ──────────────

type capacityStore struct {
	mu       sync.Mutex
	acquired int
	err      error
}

func (s *capacityStore) Acquire(context.Context, string, []trafficlimit.Bucket, int64, time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquired++
	return s.err
}
func (s *capacityStore) Renew(context.Context, string, time.Duration) error      { return nil }
func (s *capacityStore) Release(context.Context, string) error                   { return nil }
func (s *capacityStore) Cooldown(context.Context, []string, time.Duration) error { return nil }

func (s *capacityStore) transactions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquired
}

// ── auth stub: the app user the route-level auth chain would resolve ────

type appUserGate struct {
	// loads counts user loads (the route-level auth chain), when set.
	loads *atomic.Int64
}

func (g appUserGate) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if g.loads != nil {
			g.loads.Add(1)
		}
		contract.SetAppUser(c, &contract.AppUser{ID: 42})
	}
}
func (g appUserGate) WithAppUserAuthChain(handlers ...gin.HandlerFunc) []gin.HandlerFunc {
	return append([]gin.HandlerFunc{g.RequireAuth()}, handlers...)
}

type goldenStack struct {
	engine    *gin.Engine
	store     *capacityStore
	catalog   *catalogModels
	userLoads *atomic.Int64
}

func newGoldenStack(t testing.TB, withGate bool, policy trafficlimit.Policy, principal contract.PrincipalType) *goldenStack {
	t.Helper()
	gin.SetMode(gin.TestMode)
	catalog := &catalogModels{rows: []*domainmodel.ProviderModel{
		{ID: 1, ProviderID: 1, ModelPublicID: "acme/known", ProviderOriginalModelID: "known", Active: true},
	}}
	providers := &catalogProviders{rows: map[uint]*domainmodel.Provider{1: {ID: 1, DisplayName: "Acme", Active: true, BaseURL: "https://acme.example/v1"}}}
	pmService := domainmodel.NewProviderModelService(catalog, nil)
	providerService := domainmodel.NewProviderService(providers, pmService, nil, nil)
	resolver := model.NewProviderHandler(providerService, pmService, nil, nil)

	store := &capacityStore{}
	capacity := trafficlimit.New(store, policy, uuid.NewString)
	var gate *modelgate.Gate
	if withGate {
		gate = modelgate.NewGate(resolver, nil)
	}

	engine := gin.New()
	protected := engine.Group("/")
	protected.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 9, Type: principal, APIKeyID: "key-1",
		}})
		c.Set("organization_id", uint(9))
	})
	v1Router := protected.Group("/v1")
	v1Router.Use(generationGuards(gate, capacity)...)

	auth := appUserGate{loads: &atomic.Int64{}}
	chatHandler := chat.NewChatHandler(nil, resolver, nil, nil, nil, nil, nil, nil)
	chat.NewChatRoute(chat.NewChatCompletionRoute(chatHandler, auth)).RegisterRouter(v1Router)
	messagesHandler := messages.NewMessagesHandler(nil, resolver, nil, nil, nil, nil, nil, nil, nil)
	messages.NewMessagesRoute(messagesHandler, auth, zerolog.Nop()).RegisterRouter(v1Router)
	responseHandler := response.NewResponseHandler(nil, resolver, providerService, nil, nil, nil, nil, nil, nil, nil)
	response.NewResponseRoute(responseHandler, auth).RegisterRouter(v1Router)
	systemone.NewRoute(systemone.NewHandler(nil, resolver, nil, nil, nil, nil), auth, zerolog.Nop()).RegisterRouter(v1Router)
	return &goldenStack{engine: engine, store: store, catalog: catalog, userLoads: auth.loads}
}

func (s *goldenStack) post(path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	return rec
}

func defaultPolicy(t testing.TB) trafficlimit.Policy {
	t.Helper()
	p, err := trafficlimit.ParsePolicy("")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type goldenCase struct {
	path string
	body string
	want string // the public 404 body, pinned
}

// The four dialects' unknown-model 404s, as their handlers render them. These
// strings ARE the wire contract; the gate must not change a byte of them.
//
// The chat `code` is the resolver's trace id. API-key callers used to resolve
// through the including-inactive lookup and got its id (1c8f485c-…); every
// principal now resolves active models only, so they get the active lookup's
// id, the same body a session caller always got.
var goldenCases = []goldenCase{
	{"/v1/chat/completions", `{"model":"ghost/model","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`,
		`{"code":"caa8476d-1b95-42a7-a96b-18b0c11b2f64","error":"chat completion request rejected","message":"failed to select provider model: model not found in accessible providers"}`},
	{"/v1/messages", `{"model":"ghost/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		`{"error":{"message":"Model not found: ghost/model","type":"not_found_error"},"type":"error"}`},
	{"/v1/responses", `{"model":"ghost/model","input":"hi","max_output_tokens":16}`,
		`{"error":{"message":"model not found: ghost/model","type":"invalid_request_error","code":"model_not_found","param":null}}`},
	{"/v1/systemone", `{"model":"ghost/model","state":{},"questions":[]}`,
		`{"detail":{"error_type":"not_found_error","message":"Model not found: ghost/model"}}`},
}

func TestUnknownModel404IsGoldenAndCostsNoCapacityTransaction(t *testing.T) {
	for _, tc := range goldenCases {
		before := newGoldenStack(t, false, defaultPolicy(t), contract.PrincipalAPIKey)
		after := newGoldenStack(t, true, defaultPolicy(t), contract.PrincipalAPIKey)

		old := before.post(tc.path, "application/json", tc.body)
		got := after.post(tc.path, "application/json", tc.body)

		if old.Code != http.StatusNotFound || got.Code != http.StatusNotFound {
			t.Fatalf("%s: status before=%d after=%d, want 404", tc.path, old.Code, got.Code)
		}
		if strings.TrimSpace(old.Body.String()) != tc.want {
			t.Fatalf("%s: the handler's own 404 drifted from the golden body:\n got %s\nwant %s", tc.path, old.Body.String(), tc.want)
		}
		if !bytes.Equal(old.Body.Bytes(), got.Body.Bytes()) {
			t.Fatalf("%s: the gate changed the 404 body:\nbefore %s\nafter  %s", tc.path, old.Body.String(), got.Body.String())
		}
		if old.Header().Get("Content-Type") != got.Header().Get("Content-Type") {
			t.Fatalf("%s: content type %q -> %q", tc.path, old.Header().Get("Content-Type"), got.Header().Get("Content-Type"))
		}
		if before.store.transactions() != 1 {
			t.Fatalf("%s: the old order ran %d capacity transactions, want 1", tc.path, before.store.transactions())
		}
		if after.store.transactions() != 0 {
			t.Fatalf("%s: an unknown model cost %d capacity transactions, want 0", tc.path, after.store.transactions())
		}

		// A known model still goes through traffic-guard. The store refuses
		// it, so the request stops there and never needs an upstream.
		after.store.err = &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 3}
		known := strings.Replace(tc.body, "ghost/model", "acme/known", 1)
		if rec := after.post(tc.path, "application/json", known); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: known model answered %d, want traffic-guard's 429", tc.path, rec.Code)
		}
		if after.store.transactions() != 1 {
			t.Fatalf("%s: a known model skipped traffic-guard (%d transactions)", tc.path, after.store.transactions())
		}
	}
}

// JWT (user) callers get the same active-only 404 as API-key callers.
func TestUnknownModel404ForAUserPrincipalIsUnchanged(t *testing.T) {
	before := newGoldenStack(t, false, defaultPolicy(t), contract.PrincipalUser)
	after := newGoldenStack(t, true, defaultPolicy(t), contract.PrincipalUser)
	body := goldenCases[0].body
	old, got := before.post("/v1/chat/completions", "application/json", body), after.post("/v1/chat/completions", "application/json", body)
	want := `{"code":"caa8476d-1b95-42a7-a96b-18b0c11b2f64","error":"chat completion request rejected","message":"failed to select provider model: model not found in accessible providers"}`
	if got.Code != 404 || strings.TrimSpace(got.Body.String()) != want || !bytes.Equal(old.Body.Bytes(), got.Body.Bytes()) {
		t.Fatalf("before %d %s\nafter %d %s", old.Code, old.Body.String(), got.Code, got.Body.String())
	}
	if after.store.transactions() != 0 {
		t.Fatal("unknown model reached traffic-guard")
	}
}

// The order change, pinned. With the gate, an unknown model is answered 404
// ahead of traffic-guard's own refusals; without it, the refusal won.
func TestUnknownModel404NowPrecedesTrafficGuardRefusals(t *testing.T) {
	tpm := defaultPolicy(t)
	tpm.Organization = trafficlimit.Limit{TPM: 1_000_000}
	chatBody := goldenCases[0].body

	for name, tc := range map[string]struct {
		policy      trafficlimit.Policy
		storeErr    error
		contentType string
		oldStatus   int
	}{
		"over its limit (429)":         {defaultPolicy(t), &trafficlimit.Refusal{Code: "rate_limit", RetryAfter: 7}, "application/json", http.StatusTooManyRequests},
		"capacity store down (503)":    {defaultPolicy(t), errors.New("database down"), "application/json", http.StatusServiceUnavailable},
		"unboundable non-JSON (422)":   {tpm, nil, "text/plain", http.StatusUnprocessableEntity},
		"unboundable, rate off (none)": {defaultPolicy(t), nil, "text/plain", http.StatusNotFound},
	} {
		before := newGoldenStack(t, false, tc.policy, contract.PrincipalAPIKey)
		before.store.err = tc.storeErr
		after := newGoldenStack(t, true, tc.policy, contract.PrincipalAPIKey)
		after.store.err = tc.storeErr

		if got := before.post("/v1/chat/completions", tc.contentType, chatBody); got.Code != tc.oldStatus {
			t.Fatalf("%s: old order answered %d, want %d (%s)", name, got.Code, tc.oldStatus, got.Body.String())
		}
		got := after.post("/v1/chat/completions", tc.contentType, chatBody)
		if got.Code != http.StatusNotFound || strings.TrimSpace(got.Body.String()) != goldenCases[0].want {
			t.Fatalf("%s: with the gate answered %d %s, want the golden 404", name, got.Code, got.Body.String())
		}
		if after.store.transactions() != 0 {
			t.Fatalf("%s: %d capacity transactions", name, after.store.transactions())
		}
	}

	// A body past 32 MiB: its model is never read, so traffic-guard's 413
	// still answers, as before.
	huge := `{"model":"ghost/model","messages":[{"role":"user","content":"` + strings.Repeat("x", 32<<20) + `"}]}`
	for _, withGate := range []bool{false, true} {
		s := newGoldenStack(t, withGate, tpm, contract.PrincipalAPIKey)
		if got := s.post("/v1/chat/completions", "application/json", huge); got.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("gate=%v: oversized body answered %d, want 413", withGate, got.Code)
		}
	}
}

// B2's load gate, in process: a flood of unknown-model requests runs no
// traffic-guard transaction at all and, after the first miss, no catalog read.
// It logs the per-request cost beside the old order's, for the PR.
func TestUnknownModelFloodCostsNoTransactionsAndNoCatalogReads(t *testing.T) {
	const n = 2000
	after := newGoldenStack(t, true, defaultPolicy(t), contract.PrincipalAPIKey)
	before := newGoldenStack(t, false, defaultPolicy(t), contract.PrincipalAPIKey)
	body := goldenCases[0].body

	after.post("/v1/chat/completions", "application/json", body) // the first miss reads the catalog
	readsAfterFirst := after.catalog.catalogReads()

	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n/8; i++ {
				if rec := after.post("/v1/chat/completions", "application/json", body); rec.Code != http.StatusNotFound {
					t.Errorf("status %d", rec.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
	gated := time.Since(start)

	if got := after.store.transactions(); got != 0 {
		t.Fatalf("%d unknown-model requests ran %d traffic-guard transactions, want 0", n, got)
	}
	if got := after.catalog.catalogReads(); got != readsAfterFirst {
		t.Fatalf("cached misses read the catalog %d more times, want 0", got-readsAfterFirst)
	}

	start = time.Now()
	for i := 0; i < n; i++ {
		before.post("/v1/chat/completions", "application/json", body)
	}
	ungated := time.Since(start)
	if before.store.transactions() != n {
		t.Fatalf("old order: %d transactions for %d requests", before.store.transactions(), n)
	}
	// The old-order figure uses an in-memory capacity store and the same
	// cached resolver, so it understates the real gap: in prod each of those
	// transactions is 20+ statements under an advisory lock.
	t.Logf("%d unknown-model requests: gated %s (%s/req, 0 capacity transactions, %d catalog reads); guard-first order %s (%s/req, %d capacity transactions against an in-memory store)",
		n, gated, gated/time.Duration(n), readsAfterFirst, ungated, ungated/time.Duration(n), before.store.transactions())
}

func BenchmarkUnknownModel404(b *testing.B) {
	body := goldenCases[0].body
	for _, withGate := range []bool{false, true} {
		b.Run(fmt.Sprintf("gate=%v", withGate), func(b *testing.B) {
			s := newGoldenStack(b, withGate, defaultPolicy(b), contract.PrincipalAPIKey)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				s.post("/v1/chat/completions", "application/json", body)
			}
			b.ReportMetric(float64(s.store.transactions())/float64(b.N), "capacity-tx/op")
			b.ReportMetric(float64(s.catalog.catalogReads())/float64(b.N), "catalog-reads/op")
		})
	}
}
