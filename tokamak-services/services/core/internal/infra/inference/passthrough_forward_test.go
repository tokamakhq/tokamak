package inference

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokamak/core/internal/domain/credentialsource"
	domainmodel "tokamak/core/internal/domain/model"
)

// newPassthroughProvider builds a custom-kind provider pointed at ts with the
// passthrough flag set.
func newPassthroughProvider(baseURL string) *domainmodel.Provider {
	return &domainmodel.Provider{
		ID:          1,
		PublicID:    "prov_passthrough_test",
		DisplayName: "Passthrough Test",
		Kind:        domainmodel.ProviderCustom,
		Active:      true,
		BaseURL:     baseURL,
	}
}

// TestForwardPassthrough_BodyIsByteIdentical is the core guarantee. The upstream
// asserts on the exact bytes, including a field Tokamak's request struct does
// not model and one it would normally rewrite or strip — a struct-level
// implementation would silently lose both.
func TestForwardPassthrough_BodyIsByteIdentical(t *testing.T) {
	const body = `{"model":"tokamak-1-preview","max_tokens":600,"messages":[{"role":"system","content":"inline"},{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}],"thinking":{"type":"enabled"},"some_future_field":{"nested":[1,2,3]}}`

	var gotBody string
	var gotPath string
	var gotAuth string
	var gotVersion string
	var gotCallerKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("anthropic-version")
		gotCallerKey = r.Header.Get("X-API-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message","model":"tokamak-1-preview","usage":{"input_tokens":5,"output_tokens":7}}`))
	}))
	defer ts.Close()

	ip := NewInferenceProvider(nil)
	provider := newPassthroughProvider(ts.URL + "/v1")

	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("anthropic-version", "2023-06-01")
	header.Set("X-API-Key", "caller-tokamak-key") // caller credential: must be dropped
	header.Set("Connection", "keep-alive")        // hop-by-hop: must be dropped
	header.Set("Content-Length", "999999")        // bogus: must be recomputed

	rec := httptest.NewRecorder()
	status, usage, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: provider,
		Path:     "/messages",
		Body:     []byte(body),
		Header:   header,
		Method:   http.MethodPost,
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status: got %d want 200", status)
	}
	if gotBody != body {
		t.Fatalf("body was modified.\n got: %s\nwant: %s", gotBody, body)
	}
	if gotPath != "/v1/messages" {
		t.Fatalf("path: got %q want /v1/messages", gotPath)
	}
	if gotVersion != "2023-06-01" {
		t.Fatalf("anthropic-version must be forwarded, got %q", gotVersion)
	}
	if gotCallerKey != "" {
		t.Fatalf("caller X-API-Key leaked upstream: %q", gotCallerKey)
	}
	if gotAuth != "" {
		t.Fatalf("no provider key configured, so no Authorization should be set, got %q", gotAuth)
	}
	if !usage.Found || usage.PromptTokens != 5 || usage.CompletionTokens != 7 {
		t.Fatalf("usage: got %+v want 5/7 found", usage)
	}
	if got := rec.Body.String(); !strings.Contains(got, `"output_tokens":7`) {
		t.Fatalf("response body not passed through to the client: %s", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("upstream Content-Type must be mirrored, got %q", ct)
	}
}

// TestForwardPassthrough_MirrorsUpstreamStatusAndBody proves an upstream error is
// relayed as-is rather than being reshaped into a Tokamak error envelope. A proxy
// that rewrites 4xx bodies breaks client error handling.
func TestForwardPassthrough_MirrorsUpstreamStatusAndBody(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Ratelimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
	}))
	defer ts.Close()

	ip := NewInferenceProvider(nil)
	rec := httptest.NewRecorder()
	status, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"),
		Path:     "/chat/completions",
		Body:     []byte(`{"model":"x"}`),
		Header:   http.Header{},
	})
	if err != nil {
		t.Fatalf("an upstream 429 is a relayed response, not a forward error: %v", err)
	}
	if status != http.StatusTooManyRequests || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status: got fn=%d rec=%d want 429", status, rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "rate_limit_error") {
		t.Fatalf("upstream error body must reach the client verbatim: %s", rec.Body.String())
	}
	if rec.Header().Get("X-Ratelimit-Remaining") != "0" {
		t.Fatal("upstream rate-limit headers must be mirrored")
	}
}

// TestForwardPassthrough_StreamsSSEAndCapturesUsage checks the streaming path end
// to end: the client gets the raw event stream and usage is still recovered.
func TestForwardPassthrough_StreamsSSEAndCapturesUsage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		for _, chunk := range []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hello\"}}\n\n",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n",
		} {
			_, _ = w.Write([]byte(chunk))
			if f != nil {
				f.Flush()
			}
		}
	}))
	defer ts.Close()

	ip := NewInferenceProvider(nil)
	rec := httptest.NewRecorder()
	_, usage, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"),
		Path:     "/messages",
		Body:     []byte(`{"model":"x","stream":true}`),
		Header:   http.Header{},
	})
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	out := rec.Body.String()
	for _, want := range []string{"message_start", "content_block_delta", "hello", "message_delta"} {
		if !strings.Contains(out, want) {
			t.Fatalf("SSE stream incomplete, missing %q:\n%s", want, out)
		}
	}
	if !usage.Found || usage.PromptTokens != 100 || usage.CompletionTokens != 42 {
		t.Fatalf("usage: got %+v want 100/42 found", usage)
	}
}

// TestForwardPassthrough_NoEndpointsIsAnError keeps the failure mode identical to
// the transformed path (createRestyClientWithKey returns the same message), so a
// misconfigured provider fails the same way whichever mode it is in.
func TestForwardPassthrough_NoEndpointsIsAnError(t *testing.T) {
	ip := NewInferenceProvider(nil)
	rec := httptest.NewRecorder()
	_, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: &domainmodel.Provider{PublicID: "prov_empty", Kind: domainmodel.ProviderCustom},
		Path:     "/messages",
		Body:     []byte(`{}`),
		Header:   http.Header{},
	})
	if err == nil {
		t.Fatal("expected an error when the provider has no endpoints and no base_url")
	}
	if !strings.Contains(err.Error(), "no endpoints configured") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestForwardPassthrough_NilProvider guards the programmer-error path.
func TestForwardPassthrough_NilProvider(t *testing.T) {
	ip := NewInferenceProvider(nil)
	if _, _, err := ip.ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{}); err == nil {
		t.Fatal("expected an error for a nil provider")
	}
}

// TestForwardPassthrough_DropsCallerIdentityHeaders: the identity headers core's
// auth middleware writes onto the request are for core, not for the provider.
// A third-party model API must not learn who the caller is; ordinary headers
// still go through.
func TestForwardPassthrough_DropsCallerIdentityHeaders(t *testing.T) {
	var seen http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	hdr := http.Header{}
	for _, h := range []string{"X-Principal-Id", "X-User-ID", "X-User-Subject", "X-User-Username", "X-User-Email", "X-Scopes", "X-Tokamak-Authz-Organization-ID", "X-Tokamak-Authz-Anything", "Authorization", "Cookie"} {
		hdr.Set(h, "secret")
	}
	hdr.Set("X-Custom-Upstream-Hint", "keep-me")
	hdr.Set("Anthropic-Version", "2023-06-01")
	rec := httptest.NewRecorder()
	if _, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{}`), Method: http.MethodPost,
		Header: hdr, Credential: credentialsource.ProviderKey("k"),
	}); err != nil {
		t.Fatal(err)
	}
	for name, values := range seen {
		for _, v := range values {
			if v == "secret" {
				t.Errorf("%s reached the provider", name)
			}
		}
	}
	if seen.Get("X-Custom-Upstream-Hint") != "keep-me" || seen.Get("Anthropic-Version") != "2023-06-01" {
		t.Fatalf("ordinary headers must still be forwarded: %v", seen)
	}
}

// B5: a mock upstream sees none of Tokamak's own client
// headers, and still sees what the upstream relay and the Messages API read.
func TestForwardPassthrough_DropsTokamakClientHeadersKeepsUpstreamOnes(t *testing.T) {
	var seen http.Header
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	hdr := http.Header{}
	// Lower-case, as clients send them: the match is on the canonical form.
	hdr["x-tokamak-launch-id"] = []string{"launch-1"}
	hdr["x-tokamak-run-id"] = []string{"run-1"}
	hdr["x-tokamak-workload-class"] = []string{"interactive"}
	hdr["x-client-name"] = []string{"codex"}
	const turn = `{"installation_id":"i","workspaces":{"/w":{"associated_remote_urls":{"origin":"git@x:y.git"},"latest_git_commit_hash":"abc"}}}`
	hdr.Set("X-Codex-Turn-Metadata", turn)
	hdr.Set("X-Claude-Code-Session-Id", "0b8f6f0e-8f5e-4c43-9a55-3b1f1a2f9c11")
	hdr.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
	hdr.Set("Anthropic-Version", "2023-06-01")
	hdr.Set("Session-Id", "codex-session")

	rec := httptest.NewRecorder()
	if _, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{}`), Method: http.MethodPost,
		Header: hdr, Credential: credentialsource.ProviderKey("k"),
	}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"X-Tokamak-Launch-Id", "X-Tokamak-Run-Id", "X-Tokamak-Workload-Class", "X-Client-Name"} {
		if v := seen.Values(h); len(v) != 0 {
			t.Errorf("%s reached the upstream: %v", h, v)
		}
	}
	for h, want := range map[string]string{
		"X-Codex-Turn-Metadata":    turn,
		"X-Claude-Code-Session-Id": "0b8f6f0e-8f5e-4c43-9a55-3b1f1a2f9c11",
		"Anthropic-Beta":           "prompt-caching-2024-07-31",
		"Anthropic-Version":        "2023-06-01",
		"Session-Id":               "codex-session",
	} {
		if got := seen.Get(h); got != want {
			t.Errorf("%s = %q upstream, want %q", h, got, want)
		}
	}
}
