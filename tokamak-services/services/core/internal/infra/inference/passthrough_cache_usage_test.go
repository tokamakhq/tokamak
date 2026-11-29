package inference

import (
	"strings"
	"testing"
)

// TestUsageScanner_CacheClassesReachTheSettlement is A2's regression.
//
// `wireUsage` decoded only input/output and prompt/completion, so
// `cache_read_input_tokens` and `cache_creation_input_tokens` had NOWHERE to
// land: no field to decode into, no field on PassthroughUsage to hold them, and
// nothing for the fold to merge. Under Anthropic's schema those classes are
// DISJOINT from `input_tokens`, so a cached Claude Code forward reporting 120k
// cache-read, 8k cache-creation and 4 input was billed for four prompt tokens —
// about $0.000012 against a real ~$0.066 — and recorded as a fully-evidenced
// capture with loss_kind NONE, so nothing alerted and no reconciler disagreed.
//
// The table asserts the value the settlement is handed, in both dialects and in
// both transports.
func TestUsageScanner_CacheClassesReachTheSettlement(t *testing.T) {
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
		wantFound   bool
		// The four disjoint classes as the settlement receives them.
		prompt, completion, cacheRead, cacheWrite int
		wantTotal                                 int
		wantInconsistent                          bool
	}{
		{
			// The live shape this bug was found in.
			name:        "anthropic json: a cached Claude Code forward",
			contentType: "application/json",
			body: `{"type":"message","model":"claude-sonnet-4-5","usage":{"input_tokens":4,` +
				`"output_tokens":91,"cache_read_input_tokens":120000,` +
				`"cache_creation_input_tokens":8000}}`,
			wantFound: true,
			prompt:    4, completion: 91, cacheRead: 120000, cacheWrite: 8000,
			wantTotal: 128095,
		},
		{
			// DISJOINT, NOT A BREAKDOWN: the prompt figure is left exactly as reported
			// and the cache classes add to it. Subtracting them here — the OpenAI
			// treatment — would under-report the prompt and could go negative.
			name:        "anthropic json: cache-read alone does not shrink the prompt",
			contentType: "application/json",
			body:        `{"type":"message","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":5000}}`,
			wantFound:   true,
			prompt:      10, completion: 2, cacheRead: 5000,
			wantTotal: 5012,
		},
		{
			// Anthropic splits its counters across two events: the input side plus both
			// cache classes on message_start, the running output count on message_delta.
			// A fold that knew only two classes dropped the cache pair even when the
			// wire carried it.
			name:        "anthropic sse: the cache classes arrive on message_start",
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"model":"claude-sonnet-4-5","usage":` +
					`{"input_tokens":4,"output_tokens":1,"cache_read_input_tokens":120000,` +
					`"cache_creation_input_tokens":8000}}}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","usage":{"output_tokens":91}}`,
				``,
			}, "\n"),
			wantFound: true,
			prompt:    4, completion: 91, cacheRead: 120000, cacheWrite: 8000,
			wantTotal: 128095,
		},
		{
			// OpenAI's cached_tokens is a SUBSET of prompt_tokens, the opposite relation
			// to Anthropic's. Passing the raw pair through would charge every cached
			// token twice — once at the full prompt rate and again at the cache-read
			// rate — so the prompt figure the settlement receives is the difference.
			name:        "openai json: cached_tokens is carved OUT of the prompt",
			contentType: "application/json",
			body: `{"object":"chat.completion","model":"gpt-5","usage":{"prompt_tokens":4013,` +
				`"completion_tokens":88,"total_tokens":4101,"prompt_tokens_details":{"cached_tokens":3968}}}`,
			wantFound: true,
			prompt:    45, completion: 88, cacheRead: 3968,
			wantTotal: 4101,
		},
		{
			name:        "openai sse: the terminal chunk's cached_tokens is carried",
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`data: {"id":"c1","object":"chat.completion.chunk","choices":[{"delta":{"content":"hi"}}]}`,
				``,
				`data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":` +
					`{"prompt_tokens":4013,"completion_tokens":88,"prompt_tokens_details":{"cached_tokens":3968}}}`,
				``,
				`data: [DONE]`,
				``,
			}, "\n"),
			wantFound: true,
			prompt:    45, completion: 88, cacheRead: 3968,
			wantTotal: 4101,
		},
		{
			// REFUSED, NOT REPAIRED. Clamping the negative difference to zero prices
			// the entire prompt at the cheaper cache-read rate, which manufactures a
			// charge from a breakdown the provider never reported. The report is still
			// FOUND — it exists — but it cannot be rated.
			name:        "openai json: more cached than prompt is a contradiction",
			contentType: "application/json",
			body: `{"object":"chat.completion","usage":{"prompt_tokens":10,"completion_tokens":2,` +
				`"prompt_tokens_details":{"cached_tokens":900}}}`,
			wantFound: true,
			prompt:    10, completion: 2, cacheRead: 900,
			wantTotal:        912,
			wantInconsistent: true,
		},
		{
			name:        "a negative cache count is a broken report",
			contentType: "application/json",
			body:        `{"type":"message","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":-5}}`,
			wantFound:   true,
			prompt:      10, completion: 2, cacheRead: 0,
			wantTotal:        12,
			wantInconsistent: true,
		},
		{
			// A cache-only report still evidences the generation: presence is a
			// property of the report existing, not of any particular counter.
			name:        "a cache-only usage object is still evidence",
			contentType: "application/json",
			body:        `{"type":"message","usage":{"cache_read_input_tokens":700}}`,
			wantFound:   true,
			cacheRead:   700,
			wantTotal:   700,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newUsageScanner(tc.contentType)
			if _, err := s.Write([]byte(tc.body)); err != nil {
				t.Fatalf("write: %v", err)
			}
			got := s.Usage()

			if got.Found != tc.wantFound {
				t.Fatalf("Found = %v, want %v", got.Found, tc.wantFound)
			}
			if got.PromptTokens != tc.prompt {
				t.Errorf("prompt = %d, want %d", got.PromptTokens, tc.prompt)
			}
			if got.CompletionTokens != tc.completion {
				t.Errorf("completion = %d, want %d", got.CompletionTokens, tc.completion)
			}
			if got.CacheReadTokens != tc.cacheRead {
				t.Errorf("cache-read = %d, want %d", got.CacheReadTokens, tc.cacheRead)
			}
			if got.CacheWriteTokens != tc.cacheWrite {
				t.Errorf("cache-write = %d, want %d", got.CacheWriteTokens, tc.cacheWrite)
			}
			if got.TotalTokens() != tc.wantTotal {
				t.Errorf("total = %d, want %d", got.TotalTokens(), tc.wantTotal)
			}
			if got.Inconsistent != tc.wantInconsistent {
				t.Errorf("Inconsistent = %v (%q), want %v",
					got.Inconsistent, got.Contradiction, tc.wantInconsistent)
			}
			if tc.wantInconsistent && got.Contradiction == "" {
				t.Error("a refused report must name the contradiction, or the log says nothing")
			}
		})
	}
}

// TestOpenAIEstimateReplacementDiscardsTheCachedBasisToo.
//
// An interim `"estimated": true` frame counts the prompt the upstream router
// rewrote, not the caller's, and the first measured frame replaces it wholesale
// precisely so the two bases are never blended. The cached count is part of that
// basis, so it has to be discarded with the rest — otherwise a 2045-token
// estimate's cached figure survives onto a 9-token measured prompt and the
// disjoint split goes negative.
func TestOpenAIEstimateReplacementDiscardsTheCachedBasisToo(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":` +
			`{"prompt_tokens":2045,"completion_tokens":10,"estimated":true,` +
			`"prompt_tokens_details":{"cached_tokens":2000}}}`,
		``,
		`data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":` +
			`{"prompt_tokens":9,"completion_tokens":12}}`,
		``,
	}, "\n")

	s := newUsageScanner("text/event-stream")
	if _, err := s.Write([]byte(stream)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := s.Usage()

	if got.PromptTokens != 9 || got.CompletionTokens != 12 {
		t.Fatalf("measured frame must win outright: got %d/%d, want 9/12",
			got.PromptTokens, got.CompletionTokens)
	}
	if got.CacheReadTokens != 0 {
		t.Fatalf("the estimate's cached count (%d) survived onto the measured prompt; the "+
			"two frames count different things and blending them charges a prompt that "+
			"was never sent", got.CacheReadTokens)
	}
	if got.Inconsistent {
		t.Fatalf("nothing here contradicts itself: %q", got.Contradiction)
	}
}
