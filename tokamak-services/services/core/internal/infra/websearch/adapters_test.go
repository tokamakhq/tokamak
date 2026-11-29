package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
	domain "tokamak/core/internal/domain/websearch"
)

// recorder is a fake provider: it records the last request and answers with
// a fixed status and body.
type recorder struct {
	path, auth string
	body       map[string]any
	status     int
	answer     string
}

func (r *recorder) server(t *testing.T, authHeader string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.path = req.URL.Path
		r.auth = req.Header.Get(authHeader)
		raw, _ := io.ReadAll(req.Body)
		r.body = map[string]any{}
		_ = json.Unmarshal(raw, &r.body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(r.status)
		_, _ = io.WriteString(w, r.answer)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func day(s string) *time.Time {
	t, _ := time.Parse("2006-01-02", s)
	return &t
}

func kindOf(t *testing.T, err error) domain.ErrorKind {
	t.Helper()
	var e *domain.Error
	if !errors.As(err, &e) {
		t.Fatalf("want a *websearch.Error, got %T %v", err, err)
	}
	return e.Kind
}

// ── DeepSeek ────────────────────────────────────────────────────────────────

const deepSeekSearchFixture = `{"results":[{"rerank_score":2.4,"title":"DeepSeek V4 model released","url":"https://example.com/deepseek-v4",
"snippet":"DeepSeek V4 is now available.","summary":"A longer summary.","content":"Full text.","site_name":"Example News",
"site_icon":null,"date":"2026-06-01T00:00:00+00:00","authority":3}]}`

func TestDeepSeekSearch(t *testing.T) {
	rec := &recorder{status: 200, answer: deepSeekSearchFixture}
	srv := rec.server(t, "Authorization")
	out, err := (&DeepSeek{http: srv.Client()}).Search(context.Background(),
		domain.Endpoint{BaseURL: srv.URL + "/v1", APIKey: "k"},
		domain.SearchRequest{Query: "deepseek v4", MaxResults: 5, IncludeDomains: []string{"github.com"},
			ExcludeDomains: []string{"x.com"}, PublishedAfter: day("2026-01-01"), IncludeContent: true,
			ProviderOptions: map[string]any{"ori_question": "what is new in deepseek"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.path != "/v1/tools/search" || rec.auth != "Bearer k" {
		t.Fatalf("path %q auth %q (a pasted /v1 base must not double the prefix)", rec.path, rec.auth)
	}
	if q := rec.body["query"]; q != "deepseek v4 (site:github.com) -site:x.com after:2026-01-01" {
		t.Fatalf("filters become operators: %q", q)
	}
	if rec.body["count"] != float64(5) || rec.body["need_content"] != true || rec.body["ori_question"] != "what is new in deepseek" {
		t.Fatalf("body: %v", rec.body)
	}
	r := out.Results[0]
	if r.URL != "https://example.com/deepseek-v4" || r.SiteName != "Example News" || r.Content == nil || *r.Content != "Full text." ||
		r.PublishedAt == nil || r.PublishedAt.Format("2006-01-02") != "2026-06-01" {
		t.Fatalf("result: %+v", r)
	}
}

func TestDeepSeekSearch_QueryTooLong(t *testing.T) {
	_, err := (&DeepSeek{http: http.DefaultClient}).Search(context.Background(), domain.Endpoint{BaseURL: "http://unused"},
		domain.SearchRequest{Query: strings.Repeat("a", 129), MaxResults: 1})
	if kindOf(t, err) != domain.KindInvalidRequest {
		t.Fatalf("a query over 128 characters is the caller's to fix: %v", err)
	}
}

func TestDeepSeekSearch_UnknownOption(t *testing.T) {
	_, err := (&DeepSeek{http: http.DefaultClient}).Search(context.Background(), domain.Endpoint{BaseURL: "http://unused"},
		domain.SearchRequest{Query: "q", MaxResults: 1, ProviderOptions: map[string]any{"localization": "1.2.3.4"}})
	if kindOf(t, err) != domain.KindInvalidRequest {
		t.Fatalf("an option the adapter does not accept is refused: %v", err)
	}
}

func TestDeepSeekFetch(t *testing.T) {
	rec := &recorder{status: 200, answer: `{"title":"Example article","content":"# Example article\n\nArticle content."}`}
	srv := rec.server(t, "Authorization")
	out, err := (&DeepSeek{http: srv.Client()}).Fetch(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.FetchRequest{URL: "https://example.com/article", MaxCharacters: 10})
	if err != nil {
		t.Fatal(err)
	}
	if rec.path != "/v1/tools/fetch" || rec.body["url"] != "https://example.com/article" {
		t.Fatalf("request: %s %v", rec.path, rec.body)
	}
	if out.Title != "Example article" || out.Content != "# Example " || !out.Truncated {
		t.Fatalf("the page is cut to max characters and marked: %+v", out)
	}
}

func TestDeepSeekFetch_Errors(t *testing.T) {
	cases := map[int]domain.ErrorKind{
		404: domain.KindFetchFailed, 403: domain.KindFetchFailed, 429: domain.KindRateLimited,
		401: domain.KindUpstream, 402: domain.KindUpstream, 500: domain.KindUpstream, 504: domain.KindUpstream,
	}
	for status, want := range cases {
		rec := &recorder{status: status, answer: `{"error":{"message":"nope","type":"invalid_request_error","param":null,"code":"x"}}`}
		srv := rec.server(t, "Authorization")
		_, err := (&DeepSeek{http: srv.Client()}).Fetch(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
			domain.FetchRequest{URL: "https://example.com", MaxCharacters: 100})
		if got := kindOf(t, err); got != want {
			t.Errorf("status %d: got %s want %s", status, got, want)
		}
		if !strings.Contains(err.Error(), "nope") {
			t.Errorf("status %d: the provider's message is kept: %v", status, err)
		}
	}
}

// ── Exa ─────────────────────────────────────────────────────────────────────

// exaSearchAnswer is trimmed from a live answer (2026-11-16).
const exaSearchAnswer = `{"requestId":"c0b5","resolvedSearchType":"","results":[{"id":"https://github.com/weave-os/router/",
"title":"weave-os/router","url":"https://github.com/weave-os/router/","publishedDate":"2026-03-01T00:00:00.000Z",
"highlights":["Weave Router is a proxy that selects a model for each API request."],"text":"Full page text"}],
"costDollars":{"total":0.007}}`

func TestExaSearch(t *testing.T) {
	rec := &recorder{status: 200, answer: exaSearchAnswer}
	srv := rec.server(t, "x-api-key")
	out, err := (&Exa{http: srv.Client()}).Search(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.SearchRequest{Query: "llm router", MaxResults: 3, Mode: "deep", IncludeDomains: []string{"github.com"},
			PublishedAfter: day("2026-01-01"), PublishedBefore: day("2026-06-01"), IncludeContent: true,
			ProviderOptions: map[string]any{"category": "company"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.path != "/search" || rec.auth != "k" {
		t.Fatalf("path %q auth %q", rec.path, rec.auth)
	}
	for k, want := range map[string]any{"query": "llm router", "type": "deep", "numResults": float64(3),
		"startPublishedDate": "2026-01-01T00:00:00Z", "endPublishedDate": "2026-06-01T00:00:00Z", "category": "company"} {
		if rec.body[k] != want {
			t.Errorf("camelCase field %s: got %v want %v", k, rec.body[k], want)
		}
	}
	contents, _ := rec.body["contents"].(map[string]any)
	if contents["highlights"] == nil || contents["text"] == nil {
		t.Fatalf("highlights always, text when include_content: %v", contents)
	}
	r := out.Results[0]
	if r.Title != "weave-os/router" || !strings.HasPrefix(r.Snippet, "Weave Router") || r.Content == nil || r.PublishedAt == nil {
		t.Fatalf("result: %+v", r)
	}
}

func TestExaFetch_StatusErrorInside200(t *testing.T) {
	rec := &recorder{status: 200, answer: `{"requestId":"x","results":[],"statuses":[{"id":"https://bad.example","status":"error",
"error":{"tag":"CRAWL_NOT_FOUND","httpStatusCode":404}}]}`}
	srv := rec.server(t, "x-api-key")
	_, err := (&Exa{http: srv.Client()}).Fetch(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.FetchRequest{URL: "https://bad.example", MaxCharacters: 1000})
	if kindOf(t, err) != domain.KindFetchFailed || !strings.Contains(err.Error(), "CRAWL_NOT_FOUND") {
		t.Fatalf("a failed page inside a 200 is a fetch failure: %v", err)
	}
	urls, _ := rec.body["urls"].([]any)
	if rec.path != "/contents" || len(urls) != 1 {
		t.Fatalf("request: %s %v", rec.path, rec.body)
	}
}

func TestExaFetch(t *testing.T) {
	rec := &recorder{status: 200, answer: `{"requestId":"a35b","results":[{"id":"https://example.com","title":"Example Domain",
"url":"https://example.com","author":null,"text":"Example Domain\n\nThis domain is for use in documentation examples."}],
"statuses":[{"id":"https://example.com","status":"success","source":"cached"}]}`}
	srv := rec.server(t, "x-api-key")
	out, err := (&Exa{http: srv.Client()}).Fetch(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.FetchRequest{URL: "https://example.com", MaxCharacters: 1000})
	if err != nil || out.Title != "Example Domain" || out.Truncated || !strings.Contains(out.Content, "documentation examples") {
		t.Fatalf("fetch: %+v %v", out, err)
	}
}

// ── Serper ──────────────────────────────────────────────────────────────────

const serperSearchAnswer = `{"searchParameters":{"q":"llm router","type":"search"},"organic":[
{"title":"An LLM router","link":"https://www.example.com/router","snippet":"Routes requests.","date":"Mar 10, 2026","position":1},
{"title":"Another","link":"https://another.example/","snippet":"Second.","date":"3 days ago","position":2}],"credits":1}`

func TestSerperSearch(t *testing.T) {
	rec := &recorder{status: 200, answer: serperSearchAnswer}
	srv := rec.server(t, "X-API-KEY")
	out, err := (&Serper{http: srv.Client()}).Search(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.SearchRequest{Query: "llm router", MaxResults: 2, IncludeDomains: []string{"a.com", "b.com"},
			PublishedAfter: day("2026-01-02"), ProviderOptions: map[string]any{"gl": "vn", "page": float64(2)}})
	if err != nil {
		t.Fatal(err)
	}
	if rec.path != "/search" || rec.auth != "k" {
		t.Fatalf("path %q auth %q", rec.path, rec.auth)
	}
	if rec.body["q"] != "llm router (site:a.com OR site:b.com)" || rec.body["tbs"] != "cdr:1,cd_min:1/2/2026" ||
		rec.body["gl"] != "vn" || rec.body["page"] != float64(2) || rec.body["num"] != float64(2) {
		t.Fatalf("body: %v", rec.body)
	}
	if len(out.Results) != 2 || out.Results[0].SiteName != "example.com" || out.Results[0].PublishedAt == nil ||
		out.Results[1].PublishedAt != nil {
		t.Fatalf("absolute dates are kept, relative ones dropped: %+v", out.Results)
	}
}

func TestSerperSearch_RefusesContent(t *testing.T) {
	_, err := (&Serper{http: http.DefaultClient}).Search(context.Background(), domain.Endpoint{BaseURL: "http://unused"},
		domain.SearchRequest{Query: "q", MaxResults: 1, IncludeContent: true})
	if kindOf(t, err) != domain.KindInvalidRequest {
		t.Fatalf("include_content is refused, not ignored: %v", err)
	}
}

func TestSerper_OutOfCreditsIsOurs(t *testing.T) {
	// Serper's answer to an exhausted balance, observed live 2026-11-16.
	rec := &recorder{status: 400, answer: `{"message":"Not enough credits","statusCode":400}`}
	srv := rec.server(t, "X-API-KEY")
	_, err := (&Serper{http: srv.Client()}).Search(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.SearchRequest{Query: "q", MaxResults: 1})
	if kindOf(t, err) != domain.KindUpstream {
		t.Fatalf("an exhausted provider balance is a provider failure, not the caller's 400: %v", err)
	}
}

func TestSerperFetch(t *testing.T) {
	rec := &recorder{status: 200, answer: `{"text":"plain","markdown":"# Title\nBody","metadata":{"title":"Title"},"credits":2}`}
	srv := rec.server(t, "X-API-KEY")
	out, err := (&Serper{http: srv.Client()}).Fetch(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.FetchRequest{URL: "https://example.com", MaxCharacters: 1000})
	if err != nil || out.Content != "# Title\nBody" || out.Title != "Title" {
		t.Fatalf("Markdown is preferred over text: %+v %v", out, err)
	}
	if rec.path != "/scrape" || rec.body["includeMarkdown"] != true {
		t.Fatalf("a non-Serper base scrapes at {base}/scrape: %s %v", rec.path, rec.body)
	}
	if got := serperScrapeEndpoint("https://google.serper.dev"); got != serperScrapeURL {
		t.Fatalf("the public host scrapes at scrape.serper.dev, got %s", got)
	}
}

// ── shared ──────────────────────────────────────────────────────────────────

func TestTransportFailureIsUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	_, err := (&DeepSeek{http: http.DefaultClient}).Search(context.Background(), domain.Endpoint{BaseURL: srv.URL, APIKey: "k"},
		domain.SearchRequest{Query: "q", MaxResults: 1})
	if kindOf(t, err) != domain.KindUpstream {
		t.Fatalf("an unreachable provider is upstream: %v", err)
	}
}

func TestRegistryHasEveryKind(t *testing.T) {
	r := NewRegistry()
	for _, k := range []string{"serper", "exa", "deepseek_search"} {
		if _, ok := r.ClientFor(domainKind(k)); !ok {
			t.Errorf("no adapter for %s", k)
		}
	}
}

func TestHostGuard(t *testing.T) {
	g := NewHostGuard()
	if err := g.CheckHost(context.Background(), "127.0.0.1"); err == nil {
		t.Fatal("a loopback literal is refused")
	}
	if err := g.CheckHost(context.Background(), "localhost"); err == nil {
		t.Fatal("localhost resolves to loopback and is refused")
	}
	if err := g.CheckHost(context.Background(), "8.8.8.8"); err != nil {
		t.Fatalf("a public literal passes without a lookup: %v", err)
	}
}

func domainKind(k string) domainmodel.ProviderKind { return domainmodel.ProviderKind(k) }
