package inference

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testKeepAlive = 40 * time.Millisecond

// keepAliveProvider is a provider whose keep-alive interval and idle timeout
// are fixed for the test instead of read from the runtime snapshot.
func keepAliveProvider(keepAlive, idle time.Duration) *InferenceProvider {
	ip := NewInferenceProvider(nil)
	ip.keepAlive = func() time.Duration { return keepAlive }
	ip.idleTimeout = func() time.Duration { return idle }
	return ip
}

// stallingUpstream answers with the given content type and writes each chunk,
// flushed, after its pause.
func stallingUpstream(t *testing.T, contentType string, header http.Header, steps ...func(w io.Writer)) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for _, step := range steps {
			step(w)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func write(s string) func(io.Writer) {
	return func(w io.Writer) { _, _ = io.WriteString(w, s) }
}

func pause(d time.Duration) func(io.Writer) {
	return func(io.Writer) { time.Sleep(d) }
}

func forwardTo(t *testing.T, ip *InferenceProvider, ts *httptest.Server, w http.ResponseWriter, header http.Header) *PassthroughUsage {
	t.Helper()
	if header == nil {
		header = http.Header{}
	}
	status, usage, err := ip.ForwardPassthrough(context.Background(), w, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"),
		Path:     "/messages",
		Body:     []byte(`{"model":"x","stream":true}`),
		Header:   header,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	return usage
}

const (
	eventStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}}\n\n"
	eventDelta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n"
)

// A silence between two events is filled with keep-alive comments, written
// between the events, and the events and their usage arrive unchanged.
func TestKeepAlive_FillsSilenceBetweenEvents(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart), pause(6*testKeepAlive), write(eventDelta))
	rec := httptest.NewRecorder()
	usage := forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, nil)

	out := rec.Body.String()
	require.True(t, strings.HasPrefix(out, eventStart), "the first event is untouched:\n%q", out)
	require.True(t, strings.HasSuffix(out, eventDelta), "the last event is untouched:\n%q", out)
	middle := strings.TrimSuffix(strings.TrimPrefix(out, eventStart), eventDelta)
	require.GreaterOrEqual(t, strings.Count(middle, sseKeepAliveComment), 2, "keep-alives during the silence:\n%q", out)
	require.Empty(t, strings.ReplaceAll(middle, sseKeepAliveComment, ""), "only keep-alives between the events")
	require.Equal(t, "no", rec.Header().Get("X-Accel-Buffering"))

	require.True(t, usage.Found)
	require.Equal(t, 100, usage.PromptTokens)
	require.Equal(t, 42, usage.CompletionTokens)
	require.Empty(t, usage.ErrorClass)
}

// An upstream that stalls halfway through an event gets no comment: one
// written there would become a line of that event.
func TestKeepAlive_NeverInsideAnEvent(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil,
		write("event: message_delta\ndata: {\"type\":\"message_delta\","), pause(6*testKeepAlive), write("\"usage\":{\"output_tokens\":42}}\n\n"))
	rec := httptest.NewRecorder()
	forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, nil)

	require.Equal(t, eventDelta, rec.Body.String())
}

// The first-byte time is the first byte the upstream sent, not a keep-alive
// written while waiting for it.
func TestKeepAlive_DoesNotSetFirstByteTime(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, pause(6*testKeepAlive), write(eventStart))
	rec := httptest.NewRecorder()
	usage := forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, nil)

	require.True(t, strings.HasPrefix(rec.Body.String(), sseKeepAliveComment), "a keep-alive before the first event:\n%q", rec.Body.String())
	require.True(t, strings.HasSuffix(rec.Body.String(), eventStart))
	require.GreaterOrEqual(t, usage.FirstByteMs, int((5 * testKeepAlive).Milliseconds()))
}

func TestKeepAlive_NotForJSON(t *testing.T) {
	const body = `{"id":"x","usage":{"prompt_tokens":3,"completion_tokens":4}}`
	ts := stallingUpstream(t, "application/json", nil, pause(6*testKeepAlive), write(body))
	rec := httptest.NewRecorder()
	forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, nil)

	require.Equal(t, body, rec.Body.String())
	require.Empty(t, rec.Header().Get("X-Accel-Buffering"))
}

// A compressed stream is relayed encoded; a plain-text comment in it would
// corrupt the client's decoder.
func TestKeepAlive_NotForCompressedStreams(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, eventStart+eventDelta)
	require.NoError(t, zw.Close())
	wire := gz.Bytes()
	half := len(wire) / 2

	ts := stallingUpstream(t, "text/event-stream", http.Header{"Content-Encoding": {"gzip"}},
		write(string(wire[:half])), pause(6*testKeepAlive), write(string(wire[half:])))
	rec := httptest.NewRecorder()
	forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, http.Header{"Accept-Encoding": {"gzip"}})

	require.Equal(t, wire, rec.Body.Bytes())
	// Still a stream to the edge: only the comment is skipped, not the
	// buffering opt-out.
	require.Equal(t, "no", rec.Header().Get("X-Accel-Buffering"))
}

func TestKeepAlive_OffAtZero(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart), pause(6*testKeepAlive), write(eventDelta))
	rec := httptest.NewRecorder()
	forwardTo(t, keepAliveProvider(0, time.Minute), ts, rec, nil)

	require.Equal(t, eventStart+eventDelta, rec.Body.String())
}

// recordingWriter counts writes and can start failing, like a client that
// hung up.
type recordingWriter struct {
	mu     sync.Mutex
	header http.Header
	writes int
	fail   bool
}

func (w *recordingWriter) Header() http.Header { return w.header }
func (w *recordingWriter) WriteHeader(int)     {}
func (w *recordingWriter) Flush()              {}
func (w *recordingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	if w.fail {
		return 0, errors.New("client disconnected")
	}
	return len(p), nil
}

func (w *recordingWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

// Once the forward returns, the keep-alive goroutine is gone: nothing writes
// to a ResponseWriter whose handler has finished.
func TestKeepAlive_NothingWritesAfterReturn(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart), pause(4*testKeepAlive), write(eventDelta))
	w := &recordingWriter{header: make(http.Header)}
	forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, w, nil)

	after := w.count()
	time.Sleep(4 * testKeepAlive)
	require.Equal(t, after, w.count())
}

// A client that hangs up during a silence stops the keep-alives, and the
// terminal usage is still captured.
func TestKeepAlive_StopsWhenTheClientIsGone(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart), pause(6*testKeepAlive), write(eventDelta))
	w := &recordingWriter{header: make(http.Header), fail: true}
	usage := forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, w, nil)

	// The first event's write fails; after that neither the stream nor the
	// keep-alive loop keeps writing to the dead connection.
	require.LessOrEqual(t, w.count(), 2)
	require.Equal(t, "client_cancelled", usage.ErrorClass)
	require.Equal(t, 42, usage.CompletionTokens)
}

// An upstream that stops sending is cut after the idle timeout, well before
// the exchange ceiling, and the row says the upstream failed.
func TestIdleTimeout_CutsAStalledUpstream(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, eventStart)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer ts.Close()
	defer close(release)

	rec := httptest.NewRecorder()
	start := time.Now()
	usage := forwardTo(t, keepAliveProvider(0, 150*time.Millisecond), ts, rec, nil)

	require.Less(t, time.Since(start), 5*time.Second)
	require.Equal(t, eventStart, rec.Body.String())
	require.Equal(t, "upstream_error", usage.ErrorClass)
	require.Equal(t, 100, usage.PromptTokens)
}

// An upstream that takes the request and never answers is cut after the idle
// timeout too, instead of holding the forward and its lease until the ceiling.
func TestIdleTimeout_CutsAnUpstreamThatNeverAnswers(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer ts.Close()
	defer close(release)

	start := time.Now()
	_, _, err := keepAliveProvider(0, 150*time.Millisecond).ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"),
		Path:     "/messages",
		Body:     []byte(`{"model":"x"}`),
		Header:   http.Header{},
	})
	require.Error(t, err)
	require.ErrorIs(t, err, errStreamIdle)
	require.Less(t, time.Since(start), 5*time.Second)
}

// Tokamak's own edge decides buffering: an upstream's X-Accel-Buffering was
// meant for the upstream's proxy.
func TestKeepAlive_OverridesUpstreamBuffering(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", http.Header{"X-Accel-Buffering": {"yes"}}, write(eventDelta))
	rec := httptest.NewRecorder()
	forwardTo(t, keepAliveProvider(testKeepAlive, time.Minute), ts, rec, nil)

	require.Equal(t, []string{"no"}, rec.Header().Values("X-Accel-Buffering"))
}

// slowWriter takes its time over each write, like a client on a slow link.
type slowWriter struct {
	header http.Header
	delay  time.Duration
	body   bytes.Buffer
}

func (w *slowWriter) Header() http.Header { return w.header }
func (w *slowWriter) WriteHeader(int)     {}
func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.body.Write(p)
}

// Time spent blocked writing to a slow client is not upstream silence: an
// upstream that answered at once is not cut while core waits on the client.
func TestIdleTimeout_IgnoresASlowClient(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart), write(eventDelta))
	w := &slowWriter{header: make(http.Header), delay: 300 * time.Millisecond}
	usage := forwardTo(t, keepAliveProvider(0, 150*time.Millisecond), ts, w, nil)

	require.Empty(t, usage.ErrorClass)
	require.Equal(t, eventStart+eventDelta, w.body.String())
	require.Equal(t, 42, usage.CompletionTokens)
}

// A stream that keeps sending outlives the idle timeout many times over.
func TestIdleTimeout_SparesAWorkingStream(t *testing.T) {
	steps := []func(io.Writer){write(eventStart)}
	for i := 0; i < 6; i++ {
		steps = append(steps, pause(60*time.Millisecond), write("event: ping\ndata: {\"type\":\"ping\"}\n\n"))
	}
	steps = append(steps, write(eventDelta))
	ts := stallingUpstream(t, "text/event-stream", nil, steps...)
	rec := httptest.NewRecorder()
	usage := forwardTo(t, keepAliveProvider(0, 150*time.Millisecond), ts, rec, nil)

	require.Empty(t, usage.ErrorClass)
	require.True(t, strings.HasSuffix(rec.Body.String(), eventDelta))
}

// Over a real connection, the keep-alives arrive while the upstream is still
// silent, not batched with the next event: that is what keeps a proxy's idle
// timer from firing.
func TestKeepAlive_ReachesTheClientDuringTheSilence(t *testing.T) {
	const silence = 8 * testKeepAlive
	upstream := stallingUpstream(t, "text/event-stream", nil, write(eventStart), pause(silence), write(eventDelta))
	ip := keepAliveProvider(testKeepAlive, time.Minute)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, err := ip.ForwardPassthrough(r.Context(), w, PassthroughRequest{
			Provider: newPassthroughProvider(upstream.URL + "/v1"),
			Path:     "/messages",
			Body:     []byte(`{"model":"x","stream":true}`),
			Header:   http.Header{},
		})
		if err != nil {
			t.Errorf("forward: %v", err)
		}
	}))
	defer core.Close()

	resp, err := http.Post(core.URL, "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))

	start := time.Now()
	var keepAliveAt []time.Duration
	var deltaAt time.Duration
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		switch {
		case lines.Text() == ": keep-alive":
			keepAliveAt = append(keepAliveAt, time.Since(start))
		case strings.HasPrefix(lines.Text(), "event: message_delta"):
			deltaAt = time.Since(start)
		}
	}
	require.NoError(t, lines.Err())
	require.NotZero(t, deltaAt)
	require.GreaterOrEqual(t, len(keepAliveAt), 3, "keep-alives during the silence")
	require.Less(t, keepAliveAt[0], deltaAt-2*testKeepAlive, "the first keep-alive arrived well before the next event")
}

func TestIsEventStream(t *testing.T) {
	for _, tc := range []struct {
		status int
		ct     string
		enc    string
		stream bool
		plain  bool
	}{
		{200, "text/event-stream", "", true, true},
		{200, "text/event-stream; charset=utf-8", "identity", true, true},
		{200, "Text/Event-Stream", "", true, true},
		{200, "text/event-stream", "gzip", true, false},
		{200, "application/json", "", false, false},
		{429, "text/event-stream", "", false, false},
	} {
		h := http.Header{"Content-Type": {tc.ct}}
		if tc.enc != "" {
			h.Set("Content-Encoding", tc.enc)
		}
		require.Equal(t, tc.stream, isEventStream(tc.status, h), "stream %d %q %q", tc.status, tc.ct, tc.enc)
		require.Equal(t, tc.plain, isPlainEventStream(tc.status, h), "plain %d %q %q", tc.status, tc.ct, tc.enc)
	}
}
