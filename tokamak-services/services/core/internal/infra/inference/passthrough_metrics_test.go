package inference

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/trafficlimit"
)

// The series that the passthrough forward produces.

func sseUpstream(t *testing.T, events string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(events))
	}))
	t.Cleanup(ts.Close)
	return ts
}

const completeAnthropicStream = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

func forwardMeteredStream(t *testing.T, ctx context.Context, url string) {
	t.Helper()
	status, _, err := NewInferenceProvider(nil).ForwardPassthrough(ctx, httptest.NewRecorder(), PassthroughRequest{
		Provider: newPassthroughProvider(url + "/v1"), Path: "/messages", Method: http.MethodPost,
		Body: []byte(`{"model":"claude-x","stream":true}`), Stream: true,
		Credential: credentialsource.ProviderKey("fixture-not-a-real-secret"),
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("forward status=%d err=%v", status, err)
	}
}

func TestStreamEndCountsACompleteStream(t *testing.T) {
	ts := sseUpstream(t, completeAnthropicStream)
	before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndComplete)
	forwardMeteredStream(t, context.Background(), ts.URL)
	if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndComplete); got != before+1 {
		t.Fatalf("complete delta = %v, want 1", got-before)
	}
}

// The caller hung up. Core keeps reading for usage evidence (DetachedContext),
// and the stream is still counted as one the client left, not a complete one.
func TestStreamEndCountsAClientThatWentAway(t *testing.T) {
	ts := sseUpstream(t, completeAnthropicStream)
	gone := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndClientGone)
	complete := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndComplete)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	forwardMeteredStream(t, ctx, ts.URL)
	if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndClientGone); got != gone+1 {
		t.Fatalf("client_gone delta = %v, want 1", got-gone)
	}
	if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndComplete); got != complete {
		t.Fatalf("an abandoned stream was also counted complete (delta %v)", got-complete)
	}
}

// An in-stream error event and a connection the upstream dropped mid-body are
// both upstream errors.
func TestStreamEndCountsUpstreamErrors(t *testing.T) {
	t.Run("error event", func(t *testing.T) {
		ts := sseUpstream(t, "event: error\n"+`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n\n")
		before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError)
		forwardMeteredStream(t, context.Background(), ts.URL)
		if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError); got != before+1 {
			t.Fatalf("upstream_error delta = %v, want 1", got-before)
		}
	})
	t.Run("dropped connection", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", "100000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
			w.(http.Flusher).Flush()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		}))
		t.Cleanup(ts.Close)
		before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError)
		forwardMeteredStream(t, context.Background(), ts.URL)
		if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError); got != before+1 {
			t.Fatalf("upstream_error delta = %v, want 1", got-before)
		}
	})
}

// A whole JSON answer is not a stream and is not counted as one.
func TestStreamEndIgnoresNonStreamedAnswers(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	t.Cleanup(ts.Close)
	reasons := []string{inferencemetrics.StreamEndComplete, inferencemetrics.StreamEndClientGone, inferencemetrics.StreamEndUpstreamError}
	before := make([]float64, len(reasons))
	for i, r := range reasons {
		before[i] = inferencemetrics.StreamEndCount(r)
	}
	status, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/chat/completions", Method: http.MethodPost,
		Body: []byte(`{"model":"m"}`), Credential: credentialsource.ProviderKey("fixture-not-a-real-secret"),
	})
	if err != nil || status != http.StatusOK {
		t.Fatalf("forward status=%d err=%v", status, err)
	}
	for i, r := range reasons {
		if got := inferencemetrics.StreamEndCount(r); got != before[i] {
			t.Fatalf("a non-streamed answer moved stream_end{reason=%q} by %v", r, got-before[i])
		}
	}
}

func TestStreamEndCountsAStartedStreamTheUpstreamFailed(t *testing.T) {
	t.Run("error status", func(t *testing.T) {
		ts := slowUpstream(t, testSlowAnswer, http.StatusBadGateway, http.Header{"Content-Type": {"text/html"}}, "<html>bad gateway</html>")
		before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError)
		res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, httptest.NewRecorder(), "/messages", true, nil)
		if res.err != nil {
			t.Fatalf("forward: %v", res.err)
		}
		if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndUpstreamError); got != before+1 {
			t.Fatalf("upstream_error delta = %v, want 1", got-before)
		}
	})
	t.Run("never answers", func(t *testing.T) {
		ts := slowUpstream(t, time.Hour, http.StatusOK, sse, eventStart)
		before := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndIdleTimeout)
		res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, 400*time.Millisecond), ts, httptest.NewRecorder(), "/chat/completions", true, nil)
		if res.err == nil {
			t.Fatal("want a CommittedStreamError")
		}
		if got := inferencemetrics.StreamEndCount(inferencemetrics.StreamEndIdleTimeout); got != before+1 {
			t.Fatalf("idle_timeout delta = %v, want 1", got-before)
		}
	})
}

// Two forwards to one upstream: the first dials, the second reuses the idle
// pooled connection.
func TestUpstreamConnectionReuseIsCounted(t *testing.T) {
	ts := sseUpstream(t, completeAnthropicStream)
	fresh := inferencemetrics.UpstreamConnCount(false)
	reused := inferencemetrics.UpstreamConnCount(true)
	forwardMeteredStream(t, context.Background(), ts.URL)
	if got := inferencemetrics.UpstreamConnCount(false); got < fresh+1 {
		t.Fatalf("the first forward did not count a new connection (delta %v)", got-fresh)
	}
	forwardMeteredStream(t, context.Background(), ts.URL)
	if got := inferencemetrics.UpstreamConnCount(true); got < reused+1 {
		t.Fatalf("the second forward did not count a reused connection (delta %v)", got-reused)
	}
}

// The park histogram records what the cooldown store keeps — the configured
// ceiling, not the upstream's Retry-After — labelled by provider kind.
func TestCooldownParkRecordsTheStoredDuration(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "900")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate_limit"}`))
	}))
	t.Cleanup(upstream.Close)

	repo := &capacityRepository{active: map[string]bool{}, cool: map[string]bool{}}
	policy, _ := trafficlimit.ParsePolicy("")
	ip := NewInferenceProvider(nil)
	ip.capacity = trafficlimit.New(repo, policy, uuid.NewString)
	ip.cooldownMax = func() time.Duration { return 20 * time.Second }
	provider := &domainmodel.Provider{PublicID: "lab", Kind: domainmodel.ProviderMistral, BaseURL: upstream.URL,
		Metadata: map[string]string{"capacity_group": "lab-park"}}

	n, sum := inferencemetrics.CooldownPark(string(domainmodel.ProviderMistral))
	status, _, err := ip.ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider: provider, Path: "chat/completions", Body: []byte(`{"model":"m"}`), Model: "m",
		Credential: credentialsource.ProviderKey("fixture-not-a-real-secret"),
	})
	if err != nil || status != http.StatusTooManyRequests {
		t.Fatalf("forward status=%d err=%v", status, err)
	}
	n2, sum2 := inferencemetrics.CooldownPark(string(domainmodel.ProviderMistral))
	if n2 != n+1 || sum2-sum != 20 {
		t.Fatalf("park samples %d->%d, seconds %v->%v; want one 20 s sample", n, n2, sum, sum2)
	}
}
