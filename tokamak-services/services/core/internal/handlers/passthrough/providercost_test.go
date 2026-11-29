package passthrough

import (
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
)

func lines(ls ...domainmodel.PriceLine) *domainmodel.Pricing {
	return &domainmodel.Pricing{Lines: ls}
}

// TestProviderCostUSD_ExactFromMicroPerThousand pins the arithmetic the
// cost-to-serve column is written with: integer micro-USD per thousand tokens
// times tokens, scaled once, never a float.
func TestProviderCostUSD_ExactFromMicroPerThousand(t *testing.T) {
	// $2 per million prompt = 2000 micro per thousand; $12 per million completion.
	p := lines(
		domainmodel.PriceLine{Unit: domainmodel.Per1KPromptTokens, Amount: 2000, Currency: "USD"},
		domainmodel.PriceLine{Unit: domainmodel.Per1KCompletionTokens, Amount: 12000, Currency: "USD"},
		domainmodel.PriceLine{Unit: domainmodel.Per1KCacheReadTokens, Amount: 200, Currency: "USD"},
	)
	// 87 prompt, 28 completion, 1000 cache-read tokens.
	got, ok := ProviderCostUSD(p, &inference.PassthroughUsage{PromptTokens: 87, CompletionTokens: 28, CacheReadTokens: 1000})
	if !ok {
		t.Fatal("priced model must report ok")
	}
	// 87 × 2000 / 1e9 = 0.000174; 28 × 12000 / 1e9 = 0.000336; 1000 × 200 / 1e9 = 0.0002 → 0.00071
	if got.String() != "0.00071" {
		t.Errorf("cost = %s, want 0.00071", got.String())
	}
}

func TestProviderCostUSD_UnpricedIsNotZero(t *testing.T) {
	if _, ok := ProviderCostUSD(nil, &inference.PassthroughUsage{PromptTokens: 5}); ok {
		t.Error("nil pricing must not read as priced")
	}
	if _, ok := ProviderCostUSD(lines(), &inference.PassthroughUsage{PromptTokens: 5}); ok {
		t.Error("no lines must not read as priced")
	}
	// A model priced only per image is unpriced for a text passthrough.
	img := lines(domainmodel.PriceLine{Unit: domainmodel.PerImage, Amount: 40000})
	if _, ok := ProviderCostUSD(img, &inference.PassthroughUsage{PromptTokens: 5}); ok {
		t.Error("an image-only price list prices no text request")
	}
	// Zero tokens against a real price list IS priced, at zero: the model has a
	// price, this request just used nothing billable.
	got, ok := ProviderCostUSD(lines(domainmodel.PriceLine{Unit: domainmodel.Per1KPromptTokens, Amount: 2000}), &inference.PassthroughUsage{})
	if !ok || !got.IsZero() {
		t.Errorf("zero-token priced request: ok=%v cost=%s, want ok and 0", ok, got)
	}
}

// A zero-amount line, whatever its unit, prices the row at $0: "priced" means
// a line exists, so the coverage figure does not depend on which unit an
// operator chose to express a free model in.
func TestProviderCostUSD_ZeroLinesArePricedAtZero(t *testing.T) {
	usage := &inference.PassthroughUsage{PromptTokens: 1000, CompletionTokens: 10}
	for name, lines := range map[string][]domainmodel.PriceLine{
		"per request": {{Unit: domainmodel.PerRequest, Amount: 0}},
		"per 1K":      {{Unit: domainmodel.Per1KPromptTokens, Amount: 0}, {Unit: domainmodel.Per1KCompletionTokens, Amount: 0}},
	} {
		got, ok := ProviderCostUSD(&domainmodel.Pricing{Lines: lines}, usage)
		if !ok || !got.IsZero() {
			t.Errorf("%s: got (%s, %v), want (0, true)", name, got, ok)
		}
	}
}

func TestProviderCostUSD_PerRequestLineAdds(t *testing.T) {
	p := lines(
		domainmodel.PriceLine{Unit: domainmodel.Per1KPromptTokens, Amount: 1000},
		domainmodel.PriceLine{Unit: domainmodel.PerRequest, Amount: 15000}, // 1.5 cents
	)
	got, _ := ProviderCostUSD(p, &inference.PassthroughUsage{PromptTokens: 1000})
	// 1000 × 1000 / 1e9 = 0.001, plus 0.015
	if got.String() != "0.016" {
		t.Errorf("cost = %s, want 0.016", got.String())
	}
}

func TestProviderPricingOf_NilForUnpricedModel(t *testing.T) {
	if providerPricingOf(nil) != nil {
		t.Error("nil model")
	}
	if providerPricingOf(&domainmodel.ProviderModel{}) != nil {
		t.Error("model without lines")
	}
	pm := &domainmodel.ProviderModel{Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1}}}}
	if p := providerPricingOf(pm); p == nil || len(p.Lines) != 1 {
		t.Error("model with lines must yield its pricing")
	}
}

// Partial supplier prices must not inflate measured cost coverage.
func TestProviderCostUSD_PartialUsagePricingIsUnknown(t *testing.T) {
	p := lines(domainmodel.PriceLine{Unit: domainmodel.Per1KPromptTokens, Amount: 2000, Currency: "USD"})
	for name, usage := range map[string]*inference.PassthroughUsage{
		"completion": {PromptTokens: 100, CompletionTokens: 10},
		"cache read": {PromptTokens: 100, CacheReadTokens: 10},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := ProviderCostUSD(p, usage); ok {
				t.Fatal("a partially priced request must report unknown supplier cost")
			}
		})
	}
}
