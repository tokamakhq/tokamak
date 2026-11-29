package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/billingsettle"
	domainmodel "tokamak/core/internal/domain/model"
	domain "tokamak/core/internal/domain/websearch"
	"tokamak/core/internal/handlers/creditgate"
)

// fakeClient answers every call with what the test set.
type fakeClient struct {
	search    *domain.SearchResponse
	fetch     *domain.FetchResponse
	err       error
	lastQuery domain.SearchRequest
	lastFetch domain.FetchRequest
	calls     int
}

func (f *fakeClient) Search(_ context.Context, _ domain.Endpoint, req domain.SearchRequest) (*domain.SearchResponse, error) {
	f.calls++
	f.lastQuery = req
	return f.search, f.err
}

func (f *fakeClient) Fetch(_ context.Context, _ domain.Endpoint, req domain.FetchRequest) (*domain.FetchResponse, error) {
	f.calls++
	f.lastFetch = req
	return f.fetch, f.err
}

// fakeSelector serves one provider, or a selection error.
type fakeSelector struct {
	sel     *domain.Selected
	err     error
	name    string
	capable domainmodel.WebCapability
}

func (f *fakeSelector) Select(_ context.Context, capability domainmodel.WebCapability, name string) (*domain.Selected, error) {
	f.name, f.capable = name, capability
	return f.sel, f.err
}

var defaultNow = time.Now

type allowHosts struct{ err error }

func (a allowHosts) CheckHost(context.Context, string) error { return a.err }

func selected(t *testing.T, kind domainmodel.ProviderKind, meta map[string]string, client domain.Client) *domain.Selected {
	t.Helper()
	m := map[string]string{
		domainmodel.MetadataWebSearchPricePer1KSearch: "0.75",
		domainmodel.MetadataWebSearchPricePer1KFetch:  "0.75",
		domainmodel.MetadataWebSearchMaxResults:       "5",
		domainmodel.MetadataWebSearchMaxFetchChars:    "2000",
	}
	for k, v := range meta {
		m[k] = v
	}
	settings, err := domainmodel.ParseWebSearchSettings(kind, m)
	if err != nil {
		t.Fatal(err)
	}
	return &domain.Selected{
		Provider: &domainmodel.Provider{PublicID: "prov_test", DisplayName: "Test Search", Kind: kind, Metadata: m},
		Settings: settings,
		Client:   client,
	}
}

type harness struct {
	engine  *gin.Engine
	client  *fakeClient
	sel     *fakeSelector
	settled []creditgate.SettleOutcome
}

func newHarness(t *testing.T, kind domainmodel.ProviderKind, meta map[string]string) *harness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &harness{client: &fakeClient{}}
	h.sel = &fakeSelector{sel: selected(t, kind, meta, h.client)}
	handler := &Handler{service: h.sel, hosts: allowHosts{}, now: defaultNow}
	handler.observe = func(o creditgate.SettleOutcome) { h.settled = append(h.settled, o) }
	h.engine = gin.New()
	auth := func(next gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) {
			contract.SetAppUser(c, &contract.AppUser{ID: 7})
			next(c)
		}
	}
	h.engine.POST("/v1/web_search", auth(handler.Search))
	h.engine.POST("/v1/web_fetch", auth(handler.Fetch))
	return h
}

func (h *harness) post(path, body string) (*httptest.ResponseRecorder, map[string]any) {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.engine.ServeHTTP(w, req)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func code(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestSearch_Success(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.search = &domain.SearchResponse{Results: []domain.Result{
		{Title: "a", URL: "https://a.example"}, {Title: "b", URL: "https://b.example"}, {Title: "c", URL: "https://c.example"},
	}}
	w, out := h.post("/v1/web_search", `{"query":"  llm router ","max_results":2,"include_domains":["GitHub.com"],
		"published_after":"2026-01-01","provider":"deepseek"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if out["object"] != "web_search" || out["provider"] != "prov_test" || !strings.HasPrefix(out["id"].(string), "ws_") {
		t.Fatalf("envelope: %v", out)
	}
	if results := out["results"].([]any); len(results) != 2 {
		t.Fatalf("results are cut to max_results: %d", len(results))
	}
	if w.Header().Get(executionIDHeader) == "" {
		t.Fatal("the execution id header is set")
	}
	q := h.client.lastQuery
	if q.Query != "llm router" || q.MaxResults != 2 || len(q.IncludeDomains) != 1 || q.IncludeDomains[0] != "github.com" ||
		q.PublishedAfter == nil || h.sel.name != "deepseek" || h.sel.capable != domainmodel.WebCapabilitySearch {
		t.Fatalf("request: %+v (provider %q)", q, h.sel.name)
	}
	if len(h.settled) != 1 || h.settled[0].Outcome != billingsettle.OutcomeProviderSuccess ||
		!h.settled[0].UsageKnown || h.settled[0].WebSearches != 1 {
		t.Fatalf("a search with results is settled as one charged search: %+v", h.settled)
	}
	ev := h.settled[0].Usage
	if ev.Source != "web_search" || ev.Model != "deepseek/web_search" || ev.Provider != "Test Search" ||
		ev.CostUSD.String() != "0.00075" {
		t.Fatalf("usage row: source %q model %q provider %q cost %s", ev.Source, ev.Model, ev.Provider, ev.CostUSD)
	}
}

func TestSearch_DefaultResultCountIsCappedByProvider(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.search = &domain.SearchResponse{Results: []domain.Result{{URL: "https://a.example"}}}
	if w, _ := h.post("/v1/web_search", `{"query":"x"}`); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if h.client.lastQuery.MaxResults != 5 {
		t.Fatalf("the default of 10 is lowered to the provider's maximum of 5, got %d", h.client.lastQuery.MaxResults)
	}
}

func TestSearch_NoResultsIsNotCharged(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.search = &domain.SearchResponse{}
	w, out := h.post("/v1/web_search", `{"query":"nothing matches this"}`)
	if w.Code != http.StatusOK || len(out["results"].([]any)) != 0 {
		t.Fatalf("an empty answer is a 200 with no results: %d %v", w.Code, out)
	}
	if len(h.settled) != 1 || h.settled[0].Outcome != billingsettle.OutcomeProviderRejectedBeforeWork ||
		h.settled[0].UsageKnown || h.settled[0].WebSearches != 0 || !h.settled[0].Usage.CostUSD.IsZero() {
		t.Fatalf("an empty search is released uncharged: %+v", h.settled)
	}
}

func TestSearch_ProviderErrors(t *testing.T) {
	cases := []struct {
		kind   domain.ErrorKind
		status int
	}{
		{domain.KindInvalidRequest, 400}, {domain.KindRateLimited, 429}, {domain.KindUpstream, 502},
	}
	for _, tc := range cases {
		h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
		h.client.err = domain.Errorf(tc.kind, 0, "boom")
		w, out := h.post("/v1/web_search", `{"query":"x"}`)
		if w.Code != tc.status || code(out) != string(tc.kind) {
			t.Errorf("%s: status %d code %q", tc.kind, w.Code, code(out))
		}
		if len(h.settled) != 1 || h.settled[0].UsageKnown || h.settled[0].Outcome != billingsettle.OutcomeProviderRejectedBeforeWork {
			t.Errorf("%s: a failed call is released uncharged: %+v", tc.kind, h.settled)
		}
	}
}

func TestSearch_ValidationRefusesBeforeAnyCall(t *testing.T) {
	cases := []struct {
		body   string
		status int
		code   string
	}{
		{`{"query":""}`, 400, "invalid_request"},
		{`{"query":"x","unknown":1}`, 400, "invalid_request"},
		{`{"query":"x","max_results":0}`, 400, "invalid_request"},
		{`{"query":"x","max_results":6}`, 422, "max_results_exceeded"},
		{`{"query":"x","include_domains":["not a domain"]}`, 400, "invalid_request"},
		{`{"query":"x","published_after":"yesterday"}`, 400, "invalid_request"},
		{`{"query":"x","published_after":"2026-02-01","published_before":"2026-01-01"}`, 400, "invalid_request"},
		{`{"query":"` + strings.Repeat("a", domain.MaxQueryChars+1) + `"}`, 400, "invalid_request"},
		{`not json`, 400, "invalid_request"},
	}
	for _, tc := range cases {
		h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
		w, out := h.post("/v1/web_search", tc.body)
		if w.Code != tc.status || code(out) != tc.code {
			t.Errorf("%.60s: status %d code %q, want %d %q", tc.body, w.Code, code(out), tc.status, tc.code)
		}
		if h.client.calls != 0 || len(h.settled) != 0 {
			t.Errorf("%.60s: nothing is called or settled", tc.body)
		}
	}
}

func TestSearch_SelectionErrors(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.sel.err = &domain.ProviderError{Message: "provider \"tavily\" is not an active web search provider"}
	if w, out := h.post("/v1/web_search", `{"query":"x","provider":"tavily"}`); w.Code != 400 || code(out) != "invalid_provider" {
		t.Fatalf("unknown provider: %d %q", w.Code, code(out))
	}
	h.sel.err = domain.ErrUnavailable
	if w, out := h.post("/v1/web_search", `{"query":"x"}`); w.Code != 503 || code(out) != "web_search_unavailable" {
		t.Fatalf("no default: %d %q", w.Code, code(out))
	}
	h.sel.err = errors.New("db down")
	if w, _ := h.post("/v1/web_search", `{"query":"x"}`); w.Code != 503 {
		t.Fatalf("a selection failure is a 503: %d", w.Code)
	}
}

func TestFetch_Success(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.fetch = &domain.FetchResponse{URL: "https://example.com/a", Title: "A", Content: "# A", Truncated: true}
	w, out := h.post("/v1/web_fetch", `{"url":"https://example.com/a","max_characters":1500}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if out["object"] != "web_fetch" || out["content"] != "# A" || out["truncated"] != true || !strings.HasPrefix(out["id"].(string), "wf_") {
		t.Fatalf("envelope: %v", out)
	}
	if h.client.lastFetch.MaxCharacters != 1500 || h.sel.capable != domainmodel.WebCapabilityFetch {
		t.Fatalf("request: %+v", h.client.lastFetch)
	}
	if len(h.settled) != 1 || !h.settled[0].UsageKnown || h.settled[0].WebSearches != 0 || h.settled[0].Usage.Source != "web_fetch" {
		t.Fatalf("a fetch is settled as one charged request and no search: %+v", h.settled)
	}
}

func TestFetch_DefaultSizeIsProviderMaximum(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.fetch = &domain.FetchResponse{URL: "https://example.com", Content: "x"}
	h.post("/v1/web_fetch", `{"url":"https://example.com"}`)
	if h.client.lastFetch.MaxCharacters != 2000 {
		t.Fatalf("got %d", h.client.lastFetch.MaxCharacters)
	}
}

func TestFetch_Refusals(t *testing.T) {
	cases := []struct {
		body   string
		hosts  error
		status int
		code   string
	}{
		{`{"url":"http://169.254.169.254/latest"}`, nil, 400, "url_not_allowed"},
		{`{"url":"file:///etc/passwd"}`, nil, 400, "url_not_allowed"},
		{`{"url":"https://internal.example.com"}`, errors.New("url must name a public host"), 400, "url_not_allowed"},
		{`{"url":"https://example.com","max_characters":2001}`, nil, 422, "max_characters_exceeded"},
		{`{"url":"https://example.com","max_characters":0}`, nil, 400, "invalid_request"},
	}
	for _, tc := range cases {
		h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
		hosts := allowHosts{err: tc.hosts}
		h.engine = gin.New()
		handler := &Handler{service: h.sel, hosts: hosts, now: defaultNow}
		h.engine.POST("/v1/web_fetch", func(c *gin.Context) {
			contract.SetAppUser(c, &contract.AppUser{ID: 7})
			handler.Fetch(c)
		})
		w, out := h.post("/v1/web_fetch", tc.body)
		if w.Code != tc.status || code(out) != tc.code {
			t.Errorf("%s: status %d code %q", tc.body, w.Code, code(out))
		}
		if h.client.calls != 0 {
			t.Errorf("%s: the provider is never called", tc.body)
		}
	}
}

func TestFetch_PageFailureIs422AndUncharged(t *testing.T) {
	h := newHarness(t, domainmodel.ProviderDeepSeekSearch, nil)
	h.client.err = domain.Errorf(domain.KindFetchFailed, 404, "the page could not be fetched: gone")
	w, out := h.post("/v1/web_fetch", `{"url":"https://example.com/gone"}`)
	if w.Code != 422 || code(out) != "fetch_failed" {
		t.Fatalf("status %d code %q", w.Code, code(out))
	}
	if len(h.settled) != 1 || h.settled[0].UsageKnown {
		t.Fatalf("a failed fetch is not charged: %+v", h.settled)
	}
}

func TestUnauthenticated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	handler := &Handler{now: defaultNow}
	e.POST("/v1/web_search", handler.Search)
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/web_search", strings.NewReader(`{"query":"x"}`)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d", w.Code)
	}
}
