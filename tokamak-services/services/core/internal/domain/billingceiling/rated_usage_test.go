package billingceiling

import "testing"

// The whole-unit dialects are rated on their whole-unit counts only: their
// token figures are zeroed, the request, image, search and seconds counts
// kept. Every token dialect rates the observed usage unchanged. Settlement
// and the catalog price preview both rate through RatedUsage.
func TestRatedUsageZeroesTokensOnlyForTheWholeUnitDialects(t *testing.T) {
	obs := Observed{
		PromptTokens: 10, CompletionTokens: 20, CacheReadTokens: 3, CacheWriteTokens: 4, CacheWrite1hTokens: 2,
		Requests: 1, Images: 2, WebSearches: 1, AudioInputSeconds: 30,
	}
	wholeUnit := Observed{Requests: 1, Images: 2, WebSearches: 1, AudioInputSeconds: 30}
	for _, d := range []Dialect{DialectImages, DialectTranscription, DialectWebTools} {
		if got := d.RatedUsage(obs); got != wholeUnit {
			t.Errorf("%s rated %+v; want only the whole-unit counts %+v", d, got, wholeUnit)
		}
	}
	for _, d := range []Dialect{DialectOpenAIChat, DialectAnthropicMessages, DialectOpenAIResponses, DialectPassthrough, DialectRealtime} {
		if got := d.RatedUsage(obs); got != obs {
			t.Errorf("%s rated %+v; want the observed usage unchanged", d, got)
		}
	}
}
