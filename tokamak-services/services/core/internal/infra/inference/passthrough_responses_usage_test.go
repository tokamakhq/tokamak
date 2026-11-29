package inference

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesUsageJSONAndStreamParity(t *testing.T) {
	response := `{"id":"resp_usage","object":"response","model":"test-model","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":80},"output_tokens":25,"output_tokens_details":{"reasoning_tokens":10},"total_tokens":125}}`
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"json", "application/json", response},
		{"stream", "text/event-stream", "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_usage\",\"usage\":null}}\n\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := newUsageScanner(tc.contentType)
			// Exercise arbitrary transport chunk boundaries.
			for _, b := range []byte(tc.body) {
				_, err := scanner.Write([]byte{b})
				require.NoError(t, err)
			}
			got := scanner.Usage()
			require.True(t, got.Found)
			require.False(t, got.Inconsistent)
			require.Equal(t, "resp_usage", got.ResponseID)
			require.Equal(t, "test-model", got.Model)
			require.Equal(t, 20, got.PromptTokens)
			require.Equal(t, 80, got.CacheReadTokens)
			require.Equal(t, 25, got.CompletionTokens, "reasoning is already included in output tokens")
			require.Equal(t, 125, got.LimitTokens())
		})
	}
}

func TestResponsesStreamExplicitZeroUsage(t *testing.T) {
	scanner := newUsageScanner("text/event-stream")
	_, err := scanner.Write([]byte(`data: {"type":"response.completed","response":{"id":"resp_zero","usage":{"input_tokens":0,"output_tokens":0}}}`))
	require.NoError(t, err)
	require.True(t, scanner.Usage().Found, "explicit zero differs from missing evidence")
}
