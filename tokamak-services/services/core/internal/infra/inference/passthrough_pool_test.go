package inference

import (
	"net/http"
	"testing"
)

// A pooled credential is a shared subscription account: its rate-limit
// utilization, reset times and organization/workspace ids describe the
// account, not the caller, and must not reach members. The provider-key path
// keeps forwarding them exactly as before.
func TestCopyResponseHeaders_StripsPooledAccountHeaders(t *testing.T) {
	src := http.Header{
		"Content-Type": {"application/json"},
		"Request-Id":   {"req_1"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": {"0.42"},
		"Anthropic-Ratelimit-Unified-Reset":          {"1788322200"},
		"Anthropic-Organization-Id":                  {"94560350-0000-0000-0000-000000000000"},
		"Anthropic-Workspace-Id":                     {"wrkspc_1"},
		"Connection":                                 {"keep-alive"}, // hop-by-hop, always dropped
	}

	pooled := http.Header{}
	copyResponseHeaders(src, pooled, true)
	for _, h := range []string{"Anthropic-Ratelimit-Unified-5h-Utilization", "Anthropic-Ratelimit-Unified-Reset", "Anthropic-Organization-Id", "Anthropic-Workspace-Id", "Connection"} {
		if pooled.Get(h) != "" {
			t.Fatalf("pooled forward must not expose %s to the member", h)
		}
	}
	if pooled.Get("Content-Type") != "application/json" || pooled.Get("Request-Id") != "req_1" {
		t.Fatalf("ordinary headers must still be forwarded: %v", pooled)
	}

	plain := http.Header{}
	copyResponseHeaders(src, plain, false)
	if plain.Get("Anthropic-Ratelimit-Unified-5h-Utilization") != "0.42" || plain.Get("Anthropic-Organization-Id") == "" {
		t.Fatalf("the provider-key path is unchanged and forwards the account headers: %v", plain)
	}
	if plain.Get("Connection") != "" {
		t.Fatal("hop-by-hop headers are dropped on every path")
	}
}

// The scanner keeps the head of a failure body so the credential source can
// tell Anthropic's identity-shape 429 (body message "Error", no retry-after)
// from a real rate limit. Success bodies are never captured.
func TestUsageScanner_CapturesErrorBodyHeadOnly(t *testing.T) {
	s := newUsageScanner("application/json")
	s.captureError = true
	body := `{"type":"error","error":{"type":"rate_limit_error","message":"Error"},"request_id":null}`
	if _, err := s.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if s.ErrorBody() != body {
		t.Fatalf("ErrorBody = %q", s.ErrorBody())
	}

	big := newUsageScanner("application/json")
	big.captureError = true
	chunk := make([]byte, errorBodyCap+100)
	for i := range chunk {
		chunk[i] = 'x'
	}
	_, _ = big.Write(chunk)
	if len(big.ErrorBody()) != errorBodyCap {
		t.Fatalf("captured body must be capped at %d, got %d", errorBodyCap, len(big.ErrorBody()))
	}

	ok := newUsageScanner("application/json")
	_, _ = ok.Write([]byte(`{"usage":{"input_tokens":1,"output_tokens":1}}`))
	if ok.ErrorBody() != "" {
		t.Fatal("a success body must not be captured as an error body")
	}
}
