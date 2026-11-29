package inference

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// upperFilter is a stand-in for the guardrail output plan: it rewrites the
// answer the client sees and records what it was handed.
type upperFilter struct {
	bodyStatus int
	bodyOut    []byte
	closed     bool
	seen       bytes.Buffer
	// refuse is the organization failing closed: an answer the filter cannot
	// screen is replaced by a 503.
	refuse bool
}

func (f *upperFilter) Unfilterable() (int, []byte, bool) {
	if !f.refuse {
		return 0, nil, false
	}
	return http.StatusServiceUnavailable, []byte(`{"error":{"code":"guardrail_unavailable"}}`), true
}

func (f *upperFilter) Body(status int, body []byte) (int, []byte) {
	f.seen.Write(body)
	if f.bodyOut != nil {
		return f.bodyStatus, f.bodyOut
	}
	return status, bytes.ToUpper(body)
}

type upperStream struct {
	f   *upperFilter
	dst io.Writer
}

func (s *upperStream) Write(p []byte) (int, error) {
	s.f.seen.Write(p)
	_, err := s.dst.Write(bytes.ReplaceAll(p, []byte("secret"), []byte("[MASKED]")))
	return len(p), err
}

func (s *upperStream) Close() error { s.f.closed = true; return nil }

func (f *upperFilter) Stream(dst io.Writer) io.WriteCloser { return &upperStream{f: f, dst: dst} }

// A non-streaming answer is held whole, filtered, sent with a matching
// Content-Length, and still metered from the provider's own bytes — even when
// the filter turns it into a refusal.
func TestOutputFilterNonStreaming(t *testing.T) {
	upstream := `{"id":"x","content":[{"type":"text","text":"the secret"}],"usage":{"input_tokens":7,"output_tokens":3}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(upstream)))
		_, _ = w.Write([]byte(upstream))
	}))
	defer ts.Close()
	for name, f := range map[string]*upperFilter{
		"rewrite": {},
		"block":   {bodyStatus: http.StatusBadRequest, bodyOut: []byte(`{"type":"error","error":{"code":"guardrail_blocked"}}`)},
	} {
		rec := httptest.NewRecorder()
		ip := NewInferenceProvider(nil)
		status, usage, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
			Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x"}`),
			Header: http.Header{}, Output: f,
		})
		require.NoError(t, err, name)
		require.Equal(t, http.StatusOK, status, "%s: the upstream status is what is metered", name)
		require.True(t, usage.Found, name)
		require.Equal(t, 7, usage.PromptTokens, name)
		require.Equal(t, upstream, f.seen.String(), name)
		want := strings.ToUpper(upstream)
		wantStatus := http.StatusOK
		if f.bodyOut != nil {
			want, wantStatus = string(f.bodyOut), f.bodyStatus
		}
		require.Equal(t, wantStatus, rec.Code, name)
		require.Equal(t, want, rec.Body.String(), name)
		require.Equal(t, strconv.Itoa(len(want)), rec.Header().Get("Content-Length"), name)
	}
}

// An event stream goes through the filter; usage is observed on the
// provider's bytes and the filter is closed at the end.
func TestOutputFilterStreaming(t *testing.T) {
	ts := stallingUpstream(t, "text/event-stream", nil, write(eventStart),
		write("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"a secret\"}}\n\n"),
		pause(10*time.Millisecond), write(eventDelta))
	rec := httptest.NewRecorder()
	ip := NewInferenceProvider(nil)
	f := &upperFilter{}
	status, usage, err := ip.ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x","stream":true}`),
		Header: http.Header{}, Stream: true, Output: f,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.True(t, f.closed)
	require.Equal(t, 42, usage.CompletionTokens)
	require.Contains(t, rec.Body.String(), "a [MASKED]")
	require.NotContains(t, rec.Body.String(), "a secret")
	require.Empty(t, rec.Header().Get("Content-Length"))
}

// An error answer is relayed untouched: guardrails screen answers, not errors.
func TestOutputFilterSkipsErrors(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"secret rate"}`))
	}))
	defer ts.Close()
	rec := httptest.NewRecorder()
	f := &upperFilter{}
	status, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x"}`), Header: http.Header{}, Output: f,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, status)
	require.Equal(t, `{"error":"secret rate"}`, rec.Body.String())
	require.Zero(t, f.seen.Len())
}

// A provider that ignores Accept-Encoding: identity is decoded, so the filter
// still sees (and the client still gets) the plain answer.
func TestOutputFilterDecodesAnEncodedAnswer(t *testing.T) {
	upstream := `{"id":"x","content":[{"type":"text","text":"the secret"}],"usage":{"input_tokens":7,"output_tokens":3}}`
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, upstream)
	require.NoError(t, zw.Close())
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz.Bytes())
	}))
	defer ts.Close()
	rec := httptest.NewRecorder()
	f := &upperFilter{}
	_, usage, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x"}`),
		Header: http.Header{"Accept-Encoding": {"gzip"}}, Output: f,
	})
	require.NoError(t, err)
	require.Equal(t, upstream, f.seen.String())
	require.Equal(t, strings.ToUpper(upstream), rec.Body.String())
	require.Empty(t, rec.Header().Get("Content-Encoding"))
	require.Equal(t, 7, usage.PromptTokens)
}

// An answer the filter cannot screen (an encoding core cannot decode) is
// relayed as is for an organization that fails open, and refused with the
// filter's 503 for one that fails closed.
func TestOutputFilterUnfilterableFollowsFailMode(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "zstd")
		_, _ = w.Write([]byte("\x28\xb5\x2f\xfdsecret"))
	}))
	defer ts.Close()
	for _, refuse := range []bool{false, true} {
		rec := httptest.NewRecorder()
		_, _, err := NewInferenceProvider(nil).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
			Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x"}`),
			Header: http.Header{"Accept-Encoding": {"zstd"}}, Output: &upperFilter{refuse: refuse},
		})
		require.NoError(t, err)
		if refuse {
			require.Equal(t, http.StatusServiceUnavailable, rec.Code)
			require.Contains(t, rec.Body.String(), "guardrail_unavailable")
			require.NotContains(t, rec.Body.String(), "secret")
			require.Empty(t, rec.Header().Get("Content-Encoding"))
		} else {
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "secret", "fail open relays the answer as is")
		}
	}
}

// A stream core already started, answered with a whole JSON body, is screened
// before it is re-sent as the dialect's stream; a refusal ends it as an error
// event, and neither path leaks the unscreened text.
func TestOutputFilterCommittedStreamWholeBody(t *testing.T) {
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"the secret"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":4}}`
	for name, f := range map[string]*upperFilter{
		"rewrite": {bodyStatus: http.StatusOK, bodyOut: []byte(strings.Replace(body, "the secret", "the [MASKED]", 1))},
		"block":   {bodyStatus: http.StatusBadRequest, bodyOut: []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"guardrail_blocked","message":"blocked"}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			ts := slowUpstream(t, testSlowAnswer, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, body)
			rec := httptest.NewRecorder()
			_, usage, err := commitProvider(testCommitAfter, testKeepAlive, time.Minute).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
				Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x","stream":true}`),
				Header: http.Header{}, Stream: true, Output: f,
			})
			require.NoError(t, err)
			out := rec.Body.String()
			require.True(t, usage.EarlyCommitted)
			require.Equal(t, body, f.seen.String(), "the filter saw the provider's whole answer")
			require.NotContains(t, out, "the secret")
			if name == "block" {
				require.Contains(t, out, "event: error")
				require.Contains(t, out, "guardrail_blocked")
			} else {
				require.Contains(t, out, `"text":"the [MASKED]"`)
				require.Contains(t, out, "event: message_stop")
			}
		})
	}
}

// A stream core already started that the provider answers in an encoding core
// cannot decode is ended, never relayed unscreened, even with output
// guardrails on and the organization failing open.
func TestOutputFilterCommittedUndecodableIsNotRelayed(t *testing.T) {
	ts := slowUpstream(t, testSlowAnswer, http.StatusOK,
		http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": {"zstd"}}, "\x28\xb5\x2f\xfdsecret")
	rec := httptest.NewRecorder()
	_, usage, err := commitProvider(testCommitAfter, testKeepAlive, time.Minute).ForwardPassthrough(context.Background(), rec, PassthroughRequest{
		Provider: newPassthroughProvider(ts.URL + "/v1"), Path: "/messages", Body: []byte(`{"model":"x","stream":true}`),
		Header: http.Header{"Accept-Encoding": {"zstd"}}, Stream: true, Output: &upperFilter{},
	})
	require.NoError(t, err)
	require.True(t, usage.EarlyCommitted)
	require.NotContains(t, rec.Body.String(), "secret")
	require.Contains(t, rec.Body.String(), "event: error")
}
