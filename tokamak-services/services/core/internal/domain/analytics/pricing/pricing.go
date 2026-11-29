// Package pricing is the canonical Go-side lookup for per-token model pricing.
// Prices come from one place: the provider_models.pricing catalog, read through
// DBSource. There is no hardcoded price table; a model the catalog does not
// price is estimated at FallbackRate, and billing refuses to charge at it.
package pricing

import (
	"github.com/shopspring/decimal"
)

// Rate is the per-token price pair for one model, including Anthropic-style
// prompt-cache rates. Zero CacheCreationPrice / CacheReadPrice mean "this
// provider doesn't charge separately for cache tokens" — cache tokens are
// then ignored, matching legacy non-cache-aware behaviour.
type Rate struct {
	PromptPrice        decimal.Decimal
	CompletionPrice    decimal.Decimal
	CacheCreationPrice decimal.Decimal
	CacheReadPrice     decimal.Decimal
	// CacheCreation1hPrice is the one-hour cache-write rate, nil when the model
	// has no per_1k_cache_creation_1h_tokens line (1h writes then cost
	// CacheCreationPrice). See tokenusage.ModelPrice.
	CacheCreation1hPrice *decimal.Decimal
}

// Source resolves a model identifier to its price pair.
type Source interface {
	Lookup(model string) (Rate, bool)
}

// FallbackRate is the conservative $3/$6 per 1M tokens used when a model is
// not in the catalog. Surfacing it lets callers log/alert when it kicks in.
var FallbackRate = Rate{
	PromptPrice:     decimal.NewFromFloat(0.000003),
	CompletionPrice: decimal.NewFromFloat(0.000006),
}

// Calculate is a thin convenience over Source.Lookup — returns the USD cost
// for (promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
// at this model's current rate.
func Calculate(
	s Source,
	model string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheReadTokens int,
) decimal.Decimal {
	rate, _ := s.Lookup(model)
	cost := rate.PromptPrice.Mul(decimal.NewFromInt(int64(promptTokens)))
	cost = cost.Add(rate.CompletionPrice.Mul(decimal.NewFromInt(int64(completionTokens))))
	if !rate.CacheCreationPrice.IsZero() && cacheCreationTokens > 0 {
		cost = cost.Add(rate.CacheCreationPrice.Mul(decimal.NewFromInt(int64(cacheCreationTokens))))
	}
	if !rate.CacheReadPrice.IsZero() && cacheReadTokens > 0 {
		cost = cost.Add(rate.CacheReadPrice.Mul(decimal.NewFromInt(int64(cacheReadTokens))))
	}
	return cost
}
