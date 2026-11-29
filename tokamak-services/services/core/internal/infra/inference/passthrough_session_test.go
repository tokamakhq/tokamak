package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/sessionrouting"
)

// A self-hosted provider with three replicas: a forward carrying a session
// key reaches the same replica every turn, round-robin without one, and the
// key never travels upstream.
func TestForwardPassthrough_SessionKeyPinsTheReplica(t *testing.T) {
	var (
		mu      sync.Mutex
		hits    = map[string]int{}
		headers []http.Header
	)
	var servers []*httptest.Server
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("replica-%d", i)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[name]++
			headers = append(headers, r.Header.Clone())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
		}))
		defer ts.Close()
		servers = append(servers, ts)
	}
	provider := newPassthroughProvider("")
	for _, ts := range servers {
		provider.Endpoints = append(provider.Endpoints, domainmodel.Endpoint{URL: ts.URL + "/v1", Healthy: true})
	}
	ip := NewInferenceProvider(nil)
	key := sessionrouting.NewKeyer([]byte("s")).Endpoint(9, "codex-conversation-1")

	forward := func(k sessionrouting.Key) {
		t.Helper()
		status, _, err := ip.ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
			Provider: provider, Path: "/chat/completions", Body: []byte(`{"model":"m"}`),
			Header: http.Header{"Content-Type": {"application/json"}}, Method: http.MethodPost, SessionKey: k,
		})
		if err != nil || status != http.StatusOK {
			t.Fatalf("forward: %d %v", status, err)
		}
	}
	for turn := 0; turn < 6; turn++ {
		forward(key)
	}
	mu.Lock()
	if len(hits) != 1 {
		t.Fatalf("one session's six turns reached %d replicas: %v", len(hits), hits)
	}
	for k := range hits {
		delete(hits, k)
	}
	mu.Unlock()

	for turn := 0; turn < 6; turn++ {
		forward(sessionrouting.Key{})
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hits) != 3 {
		t.Fatalf("session-less forwards must still round-robin over all replicas: %v", hits)
	}
	for _, h := range headers {
		for name, values := range h {
			for _, v := range values {
				if strings.Contains(v, key.Short()) || strings.Contains(v, "codex-conversation-1") {
					t.Fatalf("header %s carries the session key upstream: %q", name, v)
				}
			}
		}
	}
	for _, ep := range provider.Endpoints {
		if n := ip.router.(interface{ InFlight(string, string) int64 }).InFlight(provider.PublicID, ep.URL); n != 0 {
			t.Fatalf("%s still counts %d forwards in flight", ep.URL, n)
		}
	}
}
