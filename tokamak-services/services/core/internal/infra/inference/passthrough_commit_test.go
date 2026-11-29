package inference

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/credentialsource"
)

const (
	testCommitAfter = 100 * time.Millisecond
	// testSlowAnswer is well past testCommitAfter, so the stream is started
	// before the upstream answers.
	testSlowAnswer = 300 * time.Millisecond
)

// commitProvider fixes the early-commit window, keep-alive interval and idle
// timeout for the test instead of reading them from the runtime snapshot.
func commitProvider(after, keepAlive, idle time.Duration) *InferenceProvider {
	ip := keepAliveProvider(keepAlive, idle)
	ip.earlyCommit = func() time.Duration { return after }
	return ip
}

// slowUpstream reads the request, waits delay, then answers with status,
// headers and the body chunks, flushing each.
func slowUpstream(t *testing.T, delay time.Duration, status int, header http.Header, chunks ...string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		w.(http.Flusher).Flush()
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

var sse = http.Header{"Content-Type": {"text/event-stream"}}

type forwardResult struct {
	status int
	usage  *PassthroughUsage
	err    error
}

func forwardStream(ip *InferenceProvider, ts *httptest.Server, w http.ResponseWriter, path string, stream bool, header http.Header) forwardResult {
	if header == nil {
		header = http.Header{}
	}
	status, usage, err := ip.ForwardPassthrough(context.Background(), w, PassthroughRequest{
		Provider:       newPassthroughProvider(ts.URL + "/v1"),
		Path:           path,
		Body:           []byte(`{"model":"x","stream":true}`),
		Header:         header,
		ResponseHeader: http.Header{"X-Tokamak-Execution-Id": {"exe_test"}},
		Stream:         stream,
	})
	return forwardResult{status, usage, err}
}

// An upstream that sends nothing until its first token gets its stream
// started by core: a 200 with Tokamak's headers and a keep-alive at once, more
// keep-alives while waiting, then the upstream's events unchanged.
func TestEarlyCommit_StartsTheStreamForASlowUpstream(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK, sse, eventStart, eventDelta)
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/chat/completions", true, nil)

	require.NoError(t, res.err)
	require.Equal(t, http.StatusOK, res.status)
	sent := rec.Result().Header // as written with the status line
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", sent.Get("Content-Type"))
	require.Equal(t, "no", sent.Get("X-Accel-Buffering"))
	require.Equal(t, "exe_test", sent.Get("X-Tokamak-Execution-Id"))

	out := rec.Body.String()
	require.True(t, strings.HasPrefix(out, sseKeepAliveComment), "a keep-alive goes out with the committed headers:\n%q", out)
	require.True(t, strings.HasSuffix(out, eventStart+eventDelta), "the upstream's events arrive unchanged:\n%q", out)
	require.GreaterOrEqual(t, strings.Count(out, sseKeepAliveComment), 2)

	require.True(t, res.usage.Found)
	require.Equal(t, 100, res.usage.PromptTokens)
	require.Equal(t, 42, res.usage.CompletionTokens)
	require.Empty(t, res.usage.ErrorClass)
	require.Equal(t, http.StatusOK, res.usage.UpstreamStatus)
	require.True(t, res.usage.EarlyCommitted)
	require.GreaterOrEqual(t, res.usage.FirstByteMs, int((testSlowAnswer - 20*time.Millisecond).Milliseconds()),
		"the first-byte time is the upstream's first byte, not a keep-alive")
}

// An upstream that answers inside the window is relayed exactly as before:
// its real status, headers and body. That is every fast 429, 401 and 400.
func TestEarlyCommit_AFastAnswerIsUnchanged(t *testing.T) {
	const body = `{"error":{"message":"slow down","type":"rate_limit_error"}}`
	ts := slowUpstream(t, 0, http.StatusTooManyRequests, http.Header{"Content-Type": {"application/json"}, "Retry-After": {"3"}}, body)
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/chat/completions", true, nil)

	require.NoError(t, res.err)
	require.False(t, res.usage.EarlyCommitted)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "3", rec.Result().Header.Get("Retry-After"))
	require.Equal(t, body, rec.Body.String())
}

// Only streaming requests on the three dialects are started early.
func TestEarlyCommit_OnlyForStreamsOnTheThreeDialects(t *testing.T) {
	const body = `{"id":"x","usage":{"prompt_tokens":3,"completion_tokens":4}}`
	for _, tc := range []struct {
		name   string
		path   string
		stream bool
	}{
		{"not streaming", "/chat/completions", false},
		{"count_tokens", "/messages/count_tokens", true},
		{"another route", "/embeddings", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := slowUpstream(t, testSlowAnswer, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, body)
			rec := httptest.NewRecorder()
			res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, tc.path, tc.stream, nil)

			require.NoError(t, res.err)
			require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
			require.Equal(t, body, rec.Body.String())
		})
	}
}

func TestEarlyCommit_OffAtZero(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK, sse, eventStart)
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(0, testKeepAlive, time.Minute), ts, rec, "/chat/completions", true, nil)

	require.NoError(t, res.err)
	require.Equal(t, eventStart, rec.Body.String())
}

// A slow upstream that fails ends the started stream with one error event in
// the request's own dialect, carrying the provider's own error; the usage row
// still gets the upstream's real status.
func TestEarlyCommit_ASlowFailureBecomesAnErrorEvent(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
		body   string
		want   string
	}{
		{
			path:   "/chat/completions",
			status: http.StatusInternalServerError,
			body:   `{"error":{"message":"upstream exploded","type":"server_error","code":"boom"}}`,
			want:   `data: {"error":{"message":"upstream exploded","type":"server_error","code":"boom"}}` + "\n\n",
		},
		{
			path:   "/messages",
			status: 529,
			body:   `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			want:   "event: error\n" + `data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}` + "\n\n",
		},
		{
			path:   "/responses",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`,
			want: "event: response.failed\n" +
				`data: {"response":{"created_at":0,"error":{"code":"rate_limit_exceeded","message":"slow down"},"id":"resp_tokamak_X","model":"","object":"response","output":[],"status":"failed"},"type":"response.failed"}` + "\n\n",
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ts := slowUpstream(t, testSlowAnswer, tc.status, http.Header{"Content-Type": {"application/json"}}, tc.body)
			rec := httptest.NewRecorder()
			res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, tc.path, true, nil)

			require.NoError(t, res.err)
			require.Equal(t, http.StatusOK, rec.Code, "the client already had a 200")
			require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
			// Everything after the keep-alives is exactly the one error event
			// (a synthesized Response's id and creation time normalized).
			out := strings.ReplaceAll(rec.Body.String(), sseKeepAliveComment, "")
			out = regexp.MustCompile(`"id":"resp_tokamak_[0-9a-f]{24}"`).ReplaceAllString(out, `"id":"resp_tokamak_X"`)
			out = regexp.MustCompile(`"created_at":[0-9]+`).ReplaceAllString(out, `"created_at":0`)
			require.Equal(t, tc.want, out, "exactly one error event")
			require.Equal(t, tc.status, res.status, "the forward reports the upstream's status")
			require.Equal(t, tc.status, res.usage.UpstreamStatus)
		})
	}
}

// An error body in no known shape still yields a well-formed event, with a
// message that names the status and nothing else.
func TestEarlyCommit_AnUnshapedErrorBody(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusBadGateway, http.Header{"Content-Type": {"text/html"}}, "<html>bad gateway</html>")
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/messages", true, nil)

	require.NoError(t, res.err)
	require.True(t, strings.HasSuffix(rec.Body.String(),
		"event: error\n"+`data: {"error":{"message":"the provider answered HTTP 502","type":"api_error"},"type":"error"}`+"\n\n"),
		"%q", rec.Body.String())
}

// An upstream that never answers is cut by the idle timeout; the started
// stream ends with an error event that names no internal address, and the
// caller gets a CommittedStreamError so it records a failed forward and
// writes nothing more.
func TestEarlyCommit_AnUpstreamThatNeverAnswers(t *testing.T) {
	ts := slowUpstream(t, time.Hour, http.StatusOK, sse, eventStart)
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, 400*time.Millisecond), ts, rec, "/chat/completions", true, nil)

	var committed *CommittedStreamError
	require.ErrorAs(t, res.err, &committed)
	require.ErrorIs(t, res.err, errStreamIdle)
	require.Equal(t, http.StatusOK, rec.Code)
	out := rec.Body.String()
	require.True(t, strings.HasSuffix(out,
		`data: {"error":{"message":"the provider sent nothing for 400ms","type":"server_error"}}`+"\n\n"), "%q", out)
	require.NotContains(t, out, "127.0.0.1")
}

// The client was promised a plain stream, so an encoded answer is decoded on
// the way through.
func TestEarlyCommit_DecodesACompressedAnswer(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, eventStart+eventDelta)
	require.NoError(t, zw.Close())
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK,
		http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": {"gzip"}}, gz.String())
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/chat/completions", true,
		http.Header{"Accept-Encoding": {"gzip"}})

	require.NoError(t, res.err)
	require.Empty(t, rec.Result().Header.Get("Content-Encoding"))
	require.True(t, strings.HasSuffix(rec.Body.String(), eventStart+eventDelta), "%q", rec.Body.String())
	require.Equal(t, 42, res.usage.CompletionTokens)
}

// A provider that ignores `stream: true` on a stream core already started is
// re-streamed: the client receives the whole answer as the dialect's own
// events, and it is charged as the success it is.
func TestEarlyCommit_ANonStreamingAnswerIsReStreamed(t *testing.T) {
	for _, tc := range []struct {
		path string
		body string
		want []string
	}{
		{
			path: "/chat/completions",
			body: `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`,
			want: []string{
				`data: {"choices":[{"delta":{"content":"hello","role":"assistant","tool_calls":[{"function":{"name":"f","arguments":"{}"},"id":"t1","index":0,"type":"function"}]},"finish_reason":"stop","index":0}],"created":1,"id":"c1","model":"m","object":"chat.completion.chunk","usage":{"prompt_tokens":3,"completion_tokens":4}}` + "\n\n",
				"data: [DONE]\n\n",
			},
		},
		{
			path: "/messages",
			body: `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"thinking","thinking":"hmm","signature":"sig"},{"type":"text","text":"hello"},{"type":"tool_use","id":"tu_1","name":"f","input":{"a":1}}],"stop_reason":"tool_use","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":4}}`,
			want: []string{
				"event: message_start\n" + `data: {"message":{"content":[],"id":"msg_1","model":"m","role":"assistant","stop_reason":null,"stop_sequence":null,"type":"message","usage":{"input_tokens":3,"output_tokens":4}},"type":"message_start"}` + "\n\n",
				"event: content_block_start\n" + `data: {"content_block":{"thinking":"","type":"thinking"},"index":0,"type":"content_block_start"}` + "\n\n",
				"event: content_block_delta\n" + `data: {"delta":{"thinking":"hmm","type":"thinking_delta"},"index":0,"type":"content_block_delta"}` + "\n\n",
				"event: content_block_delta\n" + `data: {"delta":{"signature":"sig","type":"signature_delta"},"index":0,"type":"content_block_delta"}` + "\n\n",
				"event: content_block_delta\n" + `data: {"delta":{"text":"hello","type":"text_delta"},"index":1,"type":"content_block_delta"}` + "\n\n",
				"event: content_block_start\n" + `data: {"content_block":{"id":"tu_1","input":{},"name":"f","type":"tool_use"},"index":2,"type":"content_block_start"}` + "\n\n",
				"event: content_block_delta\n" + `data: {"delta":{"partial_json":"{\"a\":1}","type":"input_json_delta"},"index":2,"type":"content_block_delta"}` + "\n\n",
				"event: message_delta\n" + `data: {"delta":{"stop_reason":"tool_use","stop_sequence":null},"type":"message_delta","usage":{"input_tokens":3,"output_tokens":4}}` + "\n\n",
				"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n",
			},
		},
		{
			path: "/responses",
			body: `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"hello"}]},{"type":"function_call","id":"fc1","call_id":"c1","name":"f","arguments":"{\"a\":1}"}],"usage":{"input_tokens":3,"output_tokens":4}}`,
			want: []string{
				"event: response.created\n" + `data: {"response":{"id":"resp_1","object":"response","output":[],"status":"in_progress","usage":{"input_tokens":3,"output_tokens":4}},"type":"response.created"}` + "\n\n",
				"event: response.output_item.added\n" + `data: {"item":{"content":[],"id":"m1","role":"assistant","type":"message"},"output_index":0,"type":"response.output_item.added"}` + "\n\n",
				"event: response.content_part.added\n" + `data: {"content_index":0,"item_id":"m1","output_index":0,"part":{"annotations":[],"text":"","type":"output_text"},"type":"response.content_part.added"}` + "\n\n",
				"event: response.output_text.delta\n" + `data: {"content_index":0,"delta":"hello","item_id":"m1","output_index":0,"type":"response.output_text.delta"}` + "\n\n",
				"event: response.output_text.done\n" + `data: {"content_index":0,"item_id":"m1","output_index":0,"text":"hello","type":"response.output_text.done"}` + "\n\n",
				"event: response.content_part.done\n" + `data: {"content_index":0,"item_id":"m1","output_index":0,"part":{"text":"hello","type":"output_text"},"type":"response.content_part.done"}` + "\n\n",
				"event: response.output_item.done\n" + `data: {"item":{"type":"message","id":"m1","role":"assistant","content":[{"type":"output_text","text":"hello"}]},"output_index":0,"type":"response.output_item.done"}` + "\n\n",
				"event: response.function_call_arguments.delta\n" + `data: {"delta":"{\"a\":1}","item_id":"fc1","output_index":1,"type":"response.function_call_arguments.delta"}` + "\n\n",
				"event: response.function_call_arguments.done\n" + `data: {"arguments":"{\"a\":1}","item_id":"fc1","output_index":1,"type":"response.function_call_arguments.done"}` + "\n\n",
				"event: response.completed\n",
			},
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			ts := slowUpstream(t, testSlowAnswer, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, tc.body)
			rec := httptest.NewRecorder()
			res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, tc.path, true, nil)

			require.NoError(t, res.err)
			out := rec.Body.String()
			for _, w := range tc.want {
				require.Contains(t, out, w)
			}
			require.NotContains(t, out, "error")
			require.Empty(t, res.usage.ErrorClass, "delivered, so charged as the success it is")
			require.True(t, res.usage.Found)
		})
	}
}

// A success core cannot re-stream (not the dialect's answer shape) ends with
// an error event, and keeps no usage evidence: the client never received it,
// so it is not charged.
func TestEarlyCommit_AnUndeliverableAnswerIsNotCharged(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK, http.Header{"Content-Type": {"application/json"}},
		`{"id":"x","usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/chat/completions", true, nil)

	require.NoError(t, res.err)
	require.Contains(t, rec.Body.String(), errEarlyCommitNotStreamed.Error())
	require.NotContains(t, rec.Body.String(), `"usage"`)
	require.Equal(t, "upstream_error", res.usage.ErrorClass)
	require.False(t, res.usage.Found, "no evidence, so nothing is charged")
	require.Zero(t, res.usage.CompletionTokens)
}

func TestStreamDialectOf(t *testing.T) {
	for path, want := range map[string]streamDialect{
		"/chat/completions":      dialectChat,
		"/v1/chat/completions/":  dialectChat,
		"/messages":              dialectMessages,
		"/messages/count_tokens": "",
		"/responses":             dialectResponses,
		"/responses/resp_1":      "",
		"/embeddings":            "",
	} {
		require.Equal(t, want, streamDialectOf(path), path)
	}
}

func TestCommittedStreamErrorUnwraps(t *testing.T) {
	cause := errors.New("dial tcp: refused")
	err := error(&CommittedStreamError{Cause: cause})
	require.ErrorIs(t, err, cause)
	require.Contains(t, err.Error(), "after the stream started")
}

// An encoding core cannot decode ends a started stream at once: the upstream
// is stopped rather than drained into an answer nobody receives, and nothing
// is charged.
func TestEarlyCommit_AnUndecodableEncodingEndsTheStreamAtOnce(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(testSlowAnswer)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "zstd")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "\x28\xb5\x2f\xfd")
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
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/responses", true,
		http.Header{"Accept-Encoding": {"zstd"}})

	require.NoError(t, res.err)
	require.Less(t, time.Since(start), 5*time.Second, "the upstream is stopped, not drained")
	require.Contains(t, rec.Body.String(), "event: response.failed")
	require.Contains(t, rec.Body.String(), "encoding is not supported")
	require.Equal(t, "upstream_error", res.usage.ErrorClass)
	require.False(t, res.usage.Found)
}

// The early return for an undecodable encoding keeps the pool credential that
// served it, like every other exit, so the row names the right account.
func TestEarlyCommit_AnUndecodableEncodingKeepsThePoolCredential(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK,
		http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": {"zstd"}}, "\x28\xb5\x2f\xfd")
	poolID := int64(7)
	pool := &credentialsource.Credential{Source: credentialsource.SourcePool, PoolCredentialID: &poolID, Secret: "s", Scheme: credentialsource.SchemeBearer}
	status, usage, err := commitProvider(testCommitAfter, testKeepAlive, time.Minute).ForwardPassthrough(context.Background(), httptest.NewRecorder(), PassthroughRequest{
		Provider:   newPassthroughProvider(ts.URL + "/v1"),
		Path:       "/messages",
		Body:       []byte(`{"model":"x","stream":true}`),
		Header:     http.Header{"Accept-Encoding": {"zstd"}},
		Credential: pool,
		Stream:     true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Same(t, pool, usage.Credential)
}

// An error status keeps its meaning even when its body cannot be decoded: a
// 429 in an unknown encoding is still a rate limit to the client.
func TestEarlyCommit_AnUndecodableErrorKeepsItsStatus(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusTooManyRequests,
		http.Header{"Content-Type": {"application/json"}, "Content-Encoding": {"zstd"}}, "\x28\xb5\x2f\xfd")
	rec := httptest.NewRecorder()
	res := forwardStream(commitProvider(testCommitAfter, testKeepAlive, time.Minute), ts, rec, "/responses", true,
		http.Header{"Accept-Encoding": {"zstd"}})

	require.NoError(t, res.err)
	require.Equal(t, http.StatusTooManyRequests, res.status)
	require.Contains(t, rec.Body.String(), `"code":"rate_limit_exceeded"`)
	require.Contains(t, rec.Body.String(), "the provider answered HTTP 429")
}

// An organization's key (bring your own key) asks for its rejections back so
// the request can fall back to Tokamak — but only while nothing is written.
// Once core started a slow stream, the client holds a 200: the rejection is
// relayed as the error event, never handed back to be served a second time.
func TestEarlyCommit_AnOrgKeyRejectionAfterTheCommitIsNotAbandoned(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusUnauthorized, http.Header{"Content-Type": {"application/json"}},
		`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	rec := httptest.NewRecorder()
	asked := false
	status, _, err := commitProvider(testCommitAfter, testKeepAlive, time.Minute).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider:           newPassthroughProvider(ts.URL + "/v1"),
		Path:               "/messages",
		Body:               []byte(`{"model":"x","stream":true}`),
		Header:             http.Header{},
		Stream:             true,
		AbandonOnRejection: func(int) bool { asked = true; return true },
	})
	var abandoned *AbandonedError
	require.False(t, errors.As(err, &abandoned), "a started stream cannot be handed back")
	require.False(t, asked, "not even asked: there is no request left to serve another way")
	require.Equal(t, http.StatusUnauthorized, status)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "event: error")
}
