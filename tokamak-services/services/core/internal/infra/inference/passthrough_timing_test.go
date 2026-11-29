package inference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
)

func detects(endpoint inferencemetrics.Endpoint, stream string) bool {
	d := newFirstContentDetector(endpoint)
	_, _ = d.Write([]byte(stream))
	_, ok := d.Found()
	return ok
}

// The detector fires on the first event that carries generated content in each
// dialect, and not on the framing events that precede it.
func TestFirstContentDetectorByDialect(t *testing.T) {
	cases := []struct {
		name     string
		endpoint inferencemetrics.Endpoint
		stream   string
		want     bool
	}{
		{"anthropic framing only", inferencemetrics.EndpointMessages,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[],\"usage\":{\"input_tokens\":3}}}\n\n" +
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: ping\ndata: {\"type\": \"ping\"}\n\n", false},
		{"anthropic text delta", inferencemetrics.EndpointMessages,
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi\"}}\n\n", true},
		{"anthropic delta with spaces", inferencemetrics.EndpointMessages,
			"data: { \"type\" : \"content_block_delta\", \"delta\": {\"type\":\"thinking_delta\",\"thinking\":\"x\"}}\r\n\r\n", true},
		{"anthropic message_delta is not content", inferencemetrics.EndpointMessages,
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n", false},
		{"responses created is not content", inferencemetrics.EndpointResponses,
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n" +
				"data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"message\",\"content\":[]}}\n\n", false},
		{"responses text delta", inferencemetrics.EndpointResponses,
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hel\"}\n\n", true},
		{"responses function args delta", inferencemetrics.EndpointResponses,
			"data: {\"type\":\"response.function_call_arguments.delta\",\"delta\":\"{\\\"a\"}\n\n", true},
		{"chat role chunk is not content", inferencemetrics.EndpointChat,
			"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n", false},
		{"chat null content is not content", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":null}}]}\n\n", false},
		{"chat content chunk", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"}}]}\n\n", true},
		{"chat reasoning chunk", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n", true},
		{"chat tool call chunk", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\"}]}}]}\n\n", true},
		{"chat empty tool calls", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"tool_calls\": [ ]}}]}\n\n", false},
		{"chat usage-only chunk", inferencemetrics.EndpointChat,
			"data: {\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":3}}\n\ndata: [DONE]\n\n", false},
		{"comment and event lines are ignored", inferencemetrics.EndpointChat,
			": keep-alive\n\nevent: content_block_delta\n\n", false},
		{"generic first data event", inferencemetrics.EndpointSystemOne,
			"data: [DONE]\n\ndata:\n\ndata: {\"answer\":1}\n\n", true},
		{"generic done only", inferencemetrics.EndpointOther, "data: [DONE]\n\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := detects(tc.endpoint, tc.stream); got != tc.want {
				t.Fatalf("detected = %v, want %v", got, tc.want)
			}
		})
	}
}

// An event split anywhere across reads is still classified, and the first
// content event, not a later one, sets the time.
func TestFirstContentDetectorSplitWrites(t *testing.T) {
	stream := "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
		"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"delta\":{\"content\":\"there\"}}]}\n\n"
	for size := 1; size <= 7; size++ {
		d := newFirstContentDetector(inferencemetrics.EndpointChat)
		fired := -1
		for i := 0; i < len(stream); i += size {
			end := min(i+size, len(stream))
			_, _ = d.Write([]byte(stream[i:end]))
			if _, ok := d.Found(); ok && fired < 0 {
				fired = end
			}
		}
		second := strings.Index(stream, "\"Hi\"")
		third := strings.Index(stream, "there")
		if fired < second || fired > third {
			t.Fatalf("chunk size %d: fired at byte %d, want on the second event (%d..%d)", size, fired, second, third)
		}
	}
}

// A line longer than the scanned head is classified on its head; memory stays
// fixed and the next line is read normally.
func TestFirstContentDetectorLongLines(t *testing.T) {
	long := "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"" + strings.Repeat("x", 3*firstContentScanCap) + "\"}}\n\n"
	if !detects(inferencemetrics.EndpointMessages, long) {
		t.Fatal("a long content event was not detected from its head")
	}
	pad := "data: {\"type\":\"ping\",\"pad\":\"" + strings.Repeat("y", 2*firstContentScanCap) + "\"}\n"
	next := "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"a\"}}\n"
	if !detects(inferencemetrics.EndpointMessages, pad+next) {
		t.Fatal("the event after an over-long line was not classified")
	}
	if detects(inferencemetrics.EndpointMessages, pad) {
		t.Fatal("an over-long non-content line was detected")
	}
}

func anthropicStream(deltas int) string {
	var b strings.Builder
	b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-x\",\"content\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n")
	b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
	for i := 0; i < deltas; i++ {
		fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"token %d of the answer \"}}\n\n", i)
	}
	b.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":42}}\n\n")
	b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	return b.String()
}

// A forward observes the three upstream timings once each, under its endpoint
// family and stream value; a non-stream JSON answer has no content event.
func TestForwardPassthroughObservesUpstreamTiming(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "messages") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(anthropicStream(3)))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"object":"chat.completion","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer ts.Close()
	ip := NewInferenceProvider(nil)

	h0, f0, c0 := inferencemetrics.UpstreamSamples(inferencemetrics.EndpointMessages, true)
	rec := httptest.NewRecorder()
	if _, _, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Stream: true,
		Body: []byte(`{"model":"x","stream":true}`), Header: http.Header{},
	}); err != nil {
		t.Fatal(err)
	}
	h1, f1, c1 := inferencemetrics.UpstreamSamples(inferencemetrics.EndpointMessages, true)
	if h1-h0 != 1 || f1-f0 != 1 || c1-c0 != 1 {
		t.Fatalf("stream deltas headers/first_byte/first_content = %d/%d/%d, want 1/1/1", h1-h0, f1-f0, c1-c0)
	}
	if rec.Body.String() != anthropicStream(3) {
		t.Fatal("the stream reached the client changed")
	}

	h0, f0, c0 = inferencemetrics.UpstreamSamples(inferencemetrics.EndpointChat, false)
	if _, _, err := ip.ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/chat/completions",
		Body: []byte(`{"model":"x"}`), Header: http.Header{},
	}); err != nil {
		t.Fatal(err)
	}
	h1, f1, c1 = inferencemetrics.UpstreamSamples(inferencemetrics.EndpointChat, false)
	if h1-h0 != 1 || f1-f0 != 1 || c1-c0 != 0 {
		t.Fatalf("json deltas headers/first_byte/first_content = %d/%d/%d, want 1/1/0", h1-h0, f1-f0, c1-c0)
	}
}

// One span per upstream attempt, numbered, with only enum attributes: a
// rotated credential is a second span, and nothing secret is attached.
func TestForwardPassthroughAttemptSpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Traceparent") != "" {
			t.Errorf("a trace header reached the provider: %q", r.Header.Get("Traceparent"))
		}
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"type":"message","usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer ts.Close()

	second := &credentialsource.Credential{Secret: "tok-secret-2", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool}
	_, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider:   newPassthroughProvider(ts.URL + "/v1"),
		Path:       "/messages",
		Body:       []byte(`{"model":"claude-x","max_tokens":1}`),
		Header:     http.Header{},
		Credential: &credentialsource.Credential{Secret: "tok-secret-1", Scheme: credentialsource.SchemeBearer, Source: credentialsource.SourcePool},
		RetryCredential: func(int, http.Header, string) (*credentialsource.Credential, bool) {
			if second == nil {
				return nil, false
			}
			next := second
			second = nil
			return next, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	spans := recorder.Ended()
	if len(spans) != 2 {
		t.Fatalf("got %d attempt spans, want 2", len(spans))
	}
	allowed := map[attribute.Key]bool{
		"tokamak.inference.attempt": true, "tokamak.inference.endpoint": true, "tokamak.inference.stream": true,
		"tokamak.inference.provider_kind": true, "tokamak.inference.status_class": true,
	}
	for i, want := range []struct {
		attempt int64
		class   string
	}{{1, "4xx"}, {2, "2xx"}} {
		s := spans[i]
		if s.Name() != "inference.upstream_attempt" {
			t.Fatalf("span name %q", s.Name())
		}
		got := map[attribute.Key]attribute.Value{}
		for _, kv := range s.Attributes() {
			if !allowed[kv.Key] {
				t.Fatalf("unexpected span attribute %q", kv.Key)
			}
			if strings.Contains(kv.Value.String(), "tok-secret") || strings.Contains(kv.Value.String(), "127.0.0.1") {
				t.Fatalf("attribute %q leaks a secret or host: %q", kv.Key, kv.Value.String())
			}
			got[kv.Key] = kv.Value
		}
		if got["tokamak.inference.attempt"].AsInt64() != want.attempt || got["tokamak.inference.status_class"].AsString() != want.class ||
			got["tokamak.inference.endpoint"].AsString() != "messages" {
			t.Fatalf("span %d attributes %v, want attempt %d class %s endpoint messages", i, got, want.attempt, want.class)
		}
	}
}

// Overhead of the content detector on the observation path: the usage scanner
// alone against the scanner plus the detector, over a 200-delta stream. The
// detector stops after its first hit, so its cost is a fixed head.
func BenchmarkUsageObserver(b *testing.B) {
	stream := []byte(anthropicStream(200))
	chunks := make([][]byte, 0, len(stream)/256+1)
	for i := 0; i < len(stream); i += 256 {
		chunks = append(chunks, stream[i:min(i+256, len(stream))])
	}
	b.Run("scanner_only", func(b *testing.B) {
		b.SetBytes(int64(len(stream)))
		b.ReportAllocs()
		for b.Loop() {
			s := newUsageScanner("text/event-stream")
			for _, c := range chunks {
				_, _ = s.Write(c)
			}
		}
	})
	b.Run("scanner_plus_detector", func(b *testing.B) {
		b.SetBytes(int64(len(stream)))
		b.ReportAllocs()
		for b.Loop() {
			s := newUsageScanner("text/event-stream")
			o := &timedObserver{scanner: s, detector: newFirstContentDetector(inferencemetrics.EndpointMessages)}
			for _, c := range chunks {
				_, _ = o.Write(c)
			}
		}
	})
}

// Cost of one attempt span with the default (no-op) tracer provider, which is
// what runs when OTEL_ENABLED is off.
func BenchmarkAttemptSpanNoop(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, span := startAttemptSpan(ctx, 1, inferencemetrics.EndpointMessages, true, "anthropic")
		endAttemptSpan(span, 200)
	}
}

// The detector alone over the same stream, isolated from the scanner's cost:
// it classifies the head until the first content event and is one branch per
// write after that.
func BenchmarkFirstContentDetector(b *testing.B) {
	stream := []byte(anthropicStream(200))
	chunks := make([][]byte, 0, len(stream)/256+1)
	for i := 0; i < len(stream); i += 256 {
		chunks = append(chunks, stream[i:min(i+256, len(stream))])
	}
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	for b.Loop() {
		d := newFirstContentDetector(inferencemetrics.EndpointMessages)
		for _, c := range chunks {
			if !d.found {
				_, _ = d.Write(c)
			}
		}
	}
}
