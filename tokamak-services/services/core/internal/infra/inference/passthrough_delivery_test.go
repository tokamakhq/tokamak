package inference

import (
	"context"
	"errors"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type disconnectedWriter struct {
	header http.Header
	cancel context.CancelFunc
}

func (w *disconnectedWriter) Header() http.Header { return w.header }
func (w *disconnectedWriter) WriteHeader(int)     {}
func (w *disconnectedWriter) Write([]byte) (int, error) {
	w.cancel()
	return 0, errors.New("client disconnected")
}

func TestDisconnectedClientStillCapturesTerminalUsage(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5},\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))
	}))
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	status, usage, err := NewInferenceProvider(nil).ForwardPassthrough(ctx, &disconnectedWriter{header: make(http.Header), cancel: cancel}, PassthroughRequest{Provider: newPassthroughProvider(ts.URL), Path: "/messages", Method: http.MethodPost, Body: []byte(`{}`)})
	require.NoError(t, err)
	require.Equal(t, 200, status)
	require.True(t, usage.Found)
	require.Equal(t, 10, usage.PromptTokens)
	require.Equal(t, 5, usage.CompletionTokens)
	require.Equal(t, "client_cancelled", usage.ErrorClass)
	require.Equal(t, "end_turn", usage.FinishReason)
}

func TestDisconnectedLongGenerationCapturesUsageBeyondThirtySeconds(t *testing.T) {
	if testing.Short() {
		t.Skip("real-time regression crosses the former 30-second drain cutoff")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "text/event-stream")
		_, _ = response.Write([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n"))
		response.(http.Flusher).Flush()
		select {
		case <-ctx.Done():
		case <-request.Context().Done():
			return
		}
		select {
		case <-time.After(31 * time.Second):
		case <-request.Context().Done():
			return
		}
		_, _ = response.Write([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5},\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))
	}))
	defer upstream.Close()
	provider := NewInferenceProvider(nil)
	provider.streamTimeout = 40 * time.Second
	status, usage, err := provider.ForwardPassthrough(ctx, &disconnectedWriter{header: make(http.Header), cancel: cancel}, PassthroughRequest{
		Provider: newPassthroughProvider(upstream.URL), Path: "/messages", Method: http.MethodPost, Body: []byte(`{}`), Stream: true,
	})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, 5, usage.CompletionTokens)
	require.Equal(t, "end_turn", usage.FinishReason)
}
