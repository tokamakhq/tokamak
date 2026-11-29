package inference

import (
	"strings"
	"testing"
)

// TestUsageScanner_CacheWriteTTLSplit is the parse step: Anthropic
// reports cache writes per TTL under usage.cache_creation, and the 1h part is
// carried as a subset of the cache-write total. A report with only the flat
// cache_creation_input_tokens is all 5m.
func TestUsageScanner_CacheWriteTTLSplit(t *testing.T) {
	for _, tc := range []struct {
		name             string
		contentType      string
		body             string
		cacheWrite       int
		cacheWrite1h     int
		wantInconsistent bool
	}{
		{
			name:        "json: flat only is all 5m",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation_input_tokens":8000}}`,
			cacheWrite: 8000,
		},
		{
			name:        "json: flat plus breakdown",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation_input_tokens":8000,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":5000}}}`,
			cacheWrite: 8000, cacheWrite1h: 5000,
		},
		{
			name:        "json: breakdown without the flat figure sums to the total",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":3000,"ephemeral_1h_input_tokens":5000}}}`,
			cacheWrite: 8000, cacheWrite1h: 5000,
		},
		{
			// The flat figure is the total; the part the breakdown does not place
			// at 1h is 5m, as with a flat-only report.
			name:        "json: a breakdown that sums below the flat figure keeps the flat total",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation_input_tokens":8000,` +
				`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":2000}}}`,
			cacheWrite: 8000, cacheWrite1h: 2000,
		},
		{
			name:        "json: 1h larger than the total is refused",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation_input_tokens":100,` +
				`"cache_creation":{"ephemeral_1h_input_tokens":5000}}}`,
			cacheWrite: 100, cacheWrite1h: 5000, wantInconsistent: true,
		},
		{
			name:        "json: a negative 1h figure is refused",
			contentType: "application/json",
			body: `{"type":"message","usage":{"input_tokens":4,"output_tokens":9,` +
				`"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":-1}}}`,
			cacheWrite: 100, wantInconsistent: true,
		},
		{
			// The capture shape (runs e/e2): message_start carries the split,
			// message_delta restates the counters without it.
			name:        "sse: the split on message_start survives message_delta",
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":` +
					`{"input_tokens":4,"output_tokens":1,"cache_read_input_tokens":0,` +
					`"cache_creation_input_tokens":21000,` +
					`"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":21000}}}}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","usage":{"output_tokens":91,"cache_creation_input_tokens":21000}}`,
				``,
			}, "\n"),
			cacheWrite: 21000, cacheWrite1h: 21000,
		},
		{
			name:        "sse: default 5m stream",
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"usage":` +
					`{"input_tokens":4,"output_tokens":1,"cache_creation_input_tokens":21000,` +
					`"cache_creation":{"ephemeral_5m_input_tokens":21000,"ephemeral_1h_input_tokens":0}}}}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","usage":{"output_tokens":91}}`,
				``,
			}, "\n"),
			cacheWrite: 21000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newUsageScanner(tc.contentType)
			if _, err := s.Write([]byte(tc.body)); err != nil {
				t.Fatal(err)
			}
			got := s.Usage()
			if !got.Found {
				t.Fatalf("usage not found: %+v", got)
			}
			if got.CacheWriteTokens != tc.cacheWrite || got.CacheWrite1hTokens != tc.cacheWrite1h {
				t.Fatalf("cache writes = %d (1h %d), want %d (1h %d)",
					got.CacheWriteTokens, got.CacheWrite1hTokens, tc.cacheWrite, tc.cacheWrite1h)
			}
			if got.Inconsistent != tc.wantInconsistent {
				t.Fatalf("inconsistent = %v (%q), want %v", got.Inconsistent, got.Contradiction, tc.wantInconsistent)
			}
			// The split is a subset: it never changes the volume the limit sees.
			if !got.Inconsistent && got.TotalTokens() != got.PromptTokens+got.CompletionTokens+got.CacheReadTokens+got.CacheWriteTokens {
				t.Fatalf("TotalTokens changed with the split: %d", got.TotalTokens())
			}
		})
	}
}
