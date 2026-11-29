package passthrough

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"tokamak/core/internal/handlers/creditgate"
)

func TestForward_BillingBytesDoNotChangeUsageEstimateOrRequest(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"漢🙂"}],"max_tokens":1}`
	c, _ := newCtx(body, true)
	var got creditgate.Request
	restore := captureGateRequest(t, &got)
	defer restore()
	fwd := &fakeForwarder{status: http.StatusOK}
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true),
		"/v1/messages", nil, Admission{EstimatedInputTokens: 29})
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, int64(len(body)), got.Units.InputBytes)
	require.Equal(t, int64(29), got.Units.InputTokens)
	require.Equal(t, int64(29), got.Limit.EstimatedInputToks)
	require.Equal(t, body, fwd.gotBody)
}

func TestForward_BillingSizesRewrittenBody(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"OK"}],"stream":true,"max_tokens":1}`
	c, _ := newCtx(body, true)
	var got creditgate.Request
	restore := captureGateRequest(t, &got)
	defer restore()
	fwd := &fakeForwarder{status: http.StatusOK}
	upstream := strings.Repeat("long-upstream-model-", 100)
	handled, err := Forward(context.Background(), c, fwd, passthroughProvider(true),
		"/v1/chat/completions", nil, Admission{EstimatedInputTokens: 29,
			UpstreamModel: upstream, EnsureStreamUsage: true})
	require.NoError(t, err)
	require.True(t, handled)
	require.Contains(t, fwd.gotBody, upstream)
	require.Contains(t, fwd.gotBody, `"include_usage":true`)
	require.Greater(t, len(fwd.gotBody), len(body))
	require.Equal(t, int64(len(fwd.gotBody)), got.Units.InputBytes)
	require.Equal(t, int64(29), got.Limit.EstimatedInputToks)
}
