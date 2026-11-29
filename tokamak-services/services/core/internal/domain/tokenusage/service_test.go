package tokenusage

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// TestBuildUsageResponse_CacheSavings verifies cache tokens are aggregated and
// cache savings are attributed per model row and rolled up to the total, while
// provider rows (which carry no model id) stay at zero.
func TestBuildUsageResponse_CacheSavings(t *testing.T) {
	svc := &Service{} // buildUsageResponse does not touch the repo
	now := time.Now()
	fixture := fixturePrices().rates
	t.Cleanup(func() { SetDefaultPriceLookup(nil) })
	SetDefaultPriceLookup(&stubLookup{rates: map[string]ModelPrice{
		"claude-opus-4-6": fixture["cached-model"],
		"gpt-4o":          fixture["flat-model"],
	}})

	summaries := []UsageSummary{
		{Model: "claude-opus-4-6", Provider: "anthropic", TotalTokens: 100, CacheReadTokens: 1_000_000, RequestCount: 1},
		{Model: "gpt-4o", Provider: "openai", TotalTokens: 50, CacheReadTokens: 1_000_000, RequestCount: 1},
	}

	resp := svc.buildUsageResponse(summaries, now, now)

	// opus saves $13.50 (per the cache-read rate); gpt-4o has no cache rate ⇒ $0.
	if !resp.TotalUsage.CacheSavingsUSD.Equal(decimal.NewFromFloat(13.5)) {
		t.Fatalf("total cache savings = %s; want 13.5", resp.TotalUsage.CacheSavingsUSD)
	}
	if resp.TotalUsage.CacheReadTokens != 2_000_000 {
		t.Errorf("total cache read tokens = %d; want 2000000", resp.TotalUsage.CacheReadTokens)
	}

	var opus, gpt *UsageSummary
	for i := range resp.ByModel {
		switch resp.ByModel[i].Model {
		case "claude-opus-4-6":
			opus = &resp.ByModel[i]
		case "gpt-4o":
			gpt = &resp.ByModel[i]
		}
	}
	if opus == nil || gpt == nil {
		t.Fatalf("missing model rows: %+v", resp.ByModel)
	}
	if !opus.CacheSavingsUSD.Equal(decimal.NewFromFloat(13.5)) {
		t.Errorf("opus row savings = %s; want 13.5", opus.CacheSavingsUSD)
	}
	if !gpt.CacheSavingsUSD.Equal(decimal.Zero) {
		t.Errorf("gpt-4o row savings = %s; want 0", gpt.CacheSavingsUSD)
	}

	// Provider rows carry no model id, so per-row savings stays zero.
	for _, p := range resp.ByProvider {
		if !p.CacheSavingsUSD.Equal(decimal.Zero) {
			t.Errorf("provider %s savings = %s; want 0 (no model attribution)", p.Provider, p.CacheSavingsUSD)
		}
	}
}
