package tokenusage

import (
	"testing"

	"github.com/shopspring/decimal"
)

// perM converts a published $/1M token rate into the per-token decimal the
// calculator works in.
func perM(dollars float64) decimal.Decimal {
	return decimal.NewFromFloat(dollars).Div(decimal.NewFromInt(1_000_000))
}

// fixturePrices is a stand-in catalog. The calculator has no price table of its
// own, so every test that needs a known rate names it here.
func fixturePrices() *stubLookup {
	return &stubLookup{rates: map[string]ModelPrice{
		// No cache lines: cache tokens contribute nothing.
		"flat-model": {PromptPrice: perM(5), CompletionPrice: perM(15)},
		// Anthropic-style cache lines: write 1.25x prompt, read 0.10x prompt.
		"cached-model": {
			PromptPrice:        perM(15),
			CompletionPrice:    perM(75),
			CacheCreationPrice: perM(18.75),
			CacheReadPrice:     perM(1.5),
		},
	}}
}

func TestCostCalculator_Calculate_KnownModel(t *testing.T) {
	tests := []struct {
		name             string
		model            string
		promptTokens     int
		completionTokens int
		want             decimal.Decimal
	}{
		{
			name:             "flat model 1k prompt 500 completion",
			model:            "flat-model",
			promptTokens:     1000,
			completionTokens: 500,
			// 1000 * 0.000005 + 500 * 0.000015 = 0.005 + 0.0075 = 0.0125
			want: decimal.NewFromFloat(0.0125),
		},
		{
			name:             "cached model per 1M tokens",
			model:            "cached-model",
			promptTokens:     1_000_000,
			completionTokens: 1_000_000,
			// 1M * 0.000015 + 1M * 0.000075 = 15 + 75 = 90
			want: decimal.NewFromInt(90),
		},
		{
			name:             "zero tokens returns zero",
			model:            "flat-model",
			promptTokens:     0,
			completionTokens: 0,
			want:             decimal.Zero,
		},
	}

	calc := NewCostCalculatorWith(fixturePrices())
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Call with zero cache tokens — these tests verify prompt+completion math
			got := calc.Calculate(tt.model, tt.promptTokens, tt.completionTokens, 0, 0)
			if !got.Equal(tt.want) {
				t.Errorf("Calculate(%s, %d, %d) = %s; want %s",
					tt.model, tt.promptTokens, tt.completionTokens, got, tt.want)
			}
		})
	}
}

func TestCostCalculator_Calculate_UnknownModelFallback(t *testing.T) {
	calc := NewCostCalculatorWith(fixturePrices())
	got := calc.Calculate("not-a-real-model-id", 1_000_000, 1_000_000, 0, 0)
	// Fallback is $3/$6 per 1M tokens = 3 + 6 = 9
	want := decimal.NewFromInt(9)
	if !got.Equal(want) {
		t.Errorf("Calculate(unknown) = %s; want %s (fallback $3/$6 per 1M)", got, want)
	}
}

// TestDefaultLookup_PricesNothingBeforeBootstrap pins the removal of the
// hardcoded price table: until bootstrap registers the DB catalog, even a
// well-known model id is unpriced and costs the fallback rate.
func TestDefaultLookup_PricesNothingBeforeBootstrap(t *testing.T) {
	SetDefaultPriceLookup(nil)
	for _, model := range []string{"gpt-4o", "claude-opus-4-6", "claude-sonnet-4-6", "tokamak-1-preview"} {
		if _, ok := DefaultPriceLookup().Lookup(model); ok {
			t.Errorf("default lookup priced %q; only the DB catalog may price a model", model)
		}
		if got, want := CalculateCost(model, 1_000_000, 1_000_000, 0, 0), decimal.NewFromInt(9); !got.Equal(want) {
			t.Errorf("CalculateCost(%s) = %s; want the fallback %s", model, got, want)
		}
	}
	if _, ok := NewCostCalculatorWith(nil).lookup.Lookup("gpt-4o"); ok {
		t.Error("NewCostCalculatorWith(nil) must price nothing")
	}
}

func TestCalculateCost_DelegatesToCalculator(t *testing.T) {
	t.Cleanup(func() { SetDefaultPriceLookup(nil) })
	SetDefaultPriceLookup(fixturePrices())
	want := NewCostCalculatorWith(fixturePrices()).Calculate("flat-model", 100, 200, 0, 0)
	got := CalculateCost("flat-model", 100, 200, 0, 0)
	if !got.Equal(want) {
		t.Errorf("CalculateCost = %s; want %s (must delegate to CostCalculator)", got, want)
	}
}

// TestCostCalculator_Calculate_CacheTokens verifies that cache writes and reads
// are charged at the model's own cache rates.
func TestCostCalculator_Calculate_CacheTokens(t *testing.T) {
	calc := NewCostCalculatorWith(fixturePrices())

	// cached-model ($15/$75 per 1M) with cache:
	//   prompt:        1M  × $15.00 = $15.00
	//   completion:    1M  × $75.00 = $75.00
	//   cache-create:  1M  × $18.75 = $18.75
	//   cache-read:    10M ×  $1.50 = $15.00
	//   total: $123.75
	got := calc.Calculate("cached-model", 1_000_000, 1_000_000, 1_000_000, 10_000_000)
	want := decimal.NewFromFloat(123.75)
	if !got.Equal(want) {
		t.Errorf("cached-model cache cost = %s; want %s", got, want)
	}
}

// TestCostCalculator_Calculate_CacheTokens_NoCachePricing verifies that models
// without configured cache rates don't accrue cache cost even if cache token
// counts are reported — matches the legacy ignore behavior.
func TestCostCalculator_Calculate_CacheTokens_NoCachePricing(t *testing.T) {
	calc := NewCostCalculatorWith(fixturePrices())
	got := calc.Calculate("flat-model", 1_000_000, 1_000_000, 1_000_000, 1_000_000)
	// 1M × $5 + 1M × $15 = $20. Cache tokens contribute zero (no cache rate set).
	want := decimal.NewFromInt(20)
	if !got.Equal(want) {
		t.Errorf("flat-model cost with cache tokens = %s; want %s (no cache rate ⇒ ignored)", got, want)
	}
}

// TestCostCalculator_CacheSavings verifies cache savings are computed only when a
// model has an explicit cache-read rate, as (prompt_rate − cache_read_rate) × tokens.
func TestCostCalculator_CacheSavings(t *testing.T) {
	calc := NewCostCalculatorWith(fixturePrices())
	tests := []struct {
		name            string
		model           string
		cacheReadTokens int
		want            decimal.Decimal
	}{
		{
			name:            "cache-priced model saves (prompt − cacheRead) per token",
			model:           "cached-model",
			cacheReadTokens: 1_000_000,
			// prompt $15/1M, cache-read $1.50/1M ⇒ (15 − 1.5) = $13.50
			want: decimal.NewFromFloat(13.5),
		},
		{
			name:            "flat-priced model has no cache rate ⇒ no savings",
			model:           "flat-model",
			cacheReadTokens: 1_000_000,
			want:            decimal.Zero,
		},
		{
			name:            "unknown model ⇒ no savings",
			model:           "not-a-real-model",
			cacheReadTokens: 1_000_000,
			want:            decimal.Zero,
		},
		{
			name:            "zero cache reads ⇒ no savings",
			model:           "cached-model",
			cacheReadTokens: 0,
			want:            decimal.Zero,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calc.CacheSavings(tt.model, tt.cacheReadTokens)
			if !got.Equal(tt.want) {
				t.Errorf("CacheSavings(%s, %d) = %s; want %s", tt.model, tt.cacheReadTokens, got, tt.want)
			}
		})
	}
}

// TestSetDefaultPriceLookup_RoundTrip verifies that bootstrap can swap in a
// DB-backed lookup and that subsequent CalculateCost calls use it.
func TestSetDefaultPriceLookup_RoundTrip(t *testing.T) {
	t.Cleanup(func() { SetDefaultPriceLookup(nil) }) // restore the unpriced default

	stub := &stubLookup{rates: map[string]ModelPrice{
		"test-model": {
			PromptPrice:     decimal.NewFromFloat(0.0001), // $100/M
			CompletionPrice: decimal.NewFromFloat(0.0002), // $200/M
		},
	}}
	SetDefaultPriceLookup(stub)

	got := CalculateCost("test-model", 1_000_000, 1_000_000, 0, 0)
	want := decimal.NewFromInt(300)
	if !got.Equal(want) {
		t.Errorf("stub-priced cost = %s; want %s", got, want)
	}
}

type stubLookup struct{ rates map[string]ModelPrice }

func (s *stubLookup) Lookup(model string) (ModelPrice, bool) {
	r, ok := s.rates[model]
	return r, ok
}

func TestParseGranularity(t *testing.T) {
	tests := []struct {
		in   string
		want Granularity
	}{
		{"minutes", GranularityMinutes},
		{"hours", GranularityHours},
		{"days", GranularityDays},
		{"", GranularityDays},
		{"invalid", GranularityDays},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := ParseGranularity(tt.in); got != tt.want {
				t.Errorf("ParseGranularity(%q) = %s; want %s", tt.in, got, tt.want)
			}
		})
	}
}
