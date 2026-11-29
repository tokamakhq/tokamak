package v1

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/config"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
	"tokamak/core/internal/handlers/chat"
	"tokamak/core/internal/handlers/modelgate"
	model "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/infra/inference"
)

// The passthrough hot path in process (before/after).
//
// A known model on /v1/chat/completions runs the real /v1 admission chain
// (model gate, traffic-guard with a TPM limit so it reads the body), the real
// chat handler and the real InferenceProvider, forwarding to a stub upstream
// on loopback. The capacity store is in memory, so this measures core's own
// CPU per request (body parses, resolution, forwarding), not Postgres; the
// capacity transaction is measured separately in trafficlimitrepo.
//
//	go test -run '^$' -bench BenchmarkPassthroughHotPath ./internal/bootstrap/httpserver/routes/v1/
//
// p50-us and p95-us are per request, measured around ServeHTTP. To compare
// two revisions, build this test binary at each (go test -c) and run them
// interleaved on the same host, since a loaded host moves both.

func hotPathChatBody(size int) string {
	var b strings.Builder
	b.WriteString(`{"model":"acme/known","max_tokens":4096,"stream":false,"prompt_cache_key":"0b0c7a4e-2c1e-4f6e-9f3d-1a2b3c4d5e6f",`)
	b.WriteString(`"tools":[`)
	for i := 0; i < 20; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"type":"function","function":{"name":"tool_%d","description":"%s","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}`, i, strings.Repeat("Reads a file. ", 30))
	}
	b.WriteString(`],"messages":[{"role":"system","content":"You are a coding agent."}`)
	for i := 0; b.Len() < size-200; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `,{"role":"%s","content":"%s é \"q\" %d"}`, role, strings.Repeat("lorem ipsum dolor ", 40), i)
	}
	b.WriteString(`]}`)
	return b.String()
}

type hotPathStack struct {
	engine   *gin.Engine
	upstream *httptest.Server
	store    *capacityStore
}

func newHotPathStack(tb testing.TB) *hotPathStack {
	tb.Helper()
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`)
	}))
	tb.Cleanup(upstream.Close)

	catalog := &catalogModels{rows: []*domainmodel.ProviderModel{
		{ID: 1, ProviderID: 1, ModelPublicID: "acme/known", ProviderOriginalModelID: "known", Active: true},
	}}
	providers := &catalogProviders{rows: map[uint]*domainmodel.Provider{1: {
		ID: 1, PublicID: "prov_hot", DisplayName: "Acme", Active: true, Kind: domainmodel.ProviderCustom, BaseURL: upstream.URL,
	}}}
	pmService := domainmodel.NewProviderModelService(catalog, nil)
	providerService := domainmodel.NewProviderService(providers, pmService, nil, nil)
	resolver := model.NewProviderHandler(providerService, pmService, nil, nil)

	policy, err := trafficlimit.ParsePolicy("")
	if err != nil {
		tb.Fatal(err)
	}
	policy.Organization = trafficlimit.Limit{TPM: 1 << 40, RPM: 1 << 40, Concurrent: 1 << 20}
	store := &capacityStore{}
	capacity := trafficlimit.New(store, policy, uuid.NewString)

	engine := gin.New()
	protected := engine.Group("/")
	protected.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 9, Type: contract.PrincipalAPIKey, APIKeyID: "key-1",
		}})
		c.Set("organization_id", uint(9))
	})
	v1Router := protected.Group("/v1")
	v1Router.Use(generationGuards(modelgate.NewGate(resolver, nil), capacity)...)
	forwarder := inference.NewInferenceProvider(&config.Config{})
	chatHandler := chat.NewChatHandler(forwarder, resolver, nil, nil, nil, nil, nil, nil)
	chat.NewChatRoute(chat.NewChatCompletionRoute(chatHandler, appUserGate{})).RegisterRouter(v1Router)
	return &hotPathStack{engine: engine, upstream: upstream, store: store}
}

func TestPassthroughHotPathServes(t *testing.T) {
	s := newHotPathStack(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(hotPathChatBody(4<<10)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"chat.completion"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if s.store.transactions() != 1 {
		t.Fatalf("capacity transactions = %d, want 1", s.store.transactions())
	}
}

func BenchmarkPassthroughHotPath(b *testing.B) {
	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	defer zerolog.SetGlobalLevel(zerolog.TraceLevel)
	for _, size := range []int{50 << 10, 118 << 10} {
		body := hotPathChatBody(size)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			s := newHotPathStack(b)
			var (
				mu  sync.Mutex
				lat = make([]time.Duration, 0, b.N)
			)
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				start := time.Now()
				s.engine.ServeHTTP(rec, req)
				d := time.Since(start)
				if rec.Code != http.StatusOK {
					b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				mu.Lock()
				lat = append(lat, d)
				mu.Unlock()
			}
			b.StopTimer()
			sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
			b.ReportMetric(float64(lat[len(lat)/2].Microseconds()), "p50-us")
			b.ReportMetric(float64(lat[len(lat)*95/100].Microseconds()), "p95-us")
		})
	}
}
