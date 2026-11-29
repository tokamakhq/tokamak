package pricing

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/tokenusage"
)

// TestRateFromPricing_OneHourCacheWriteLine: a per_1k_cache_creation_1h_tokens
// line reaches the estimate rate, and its absence leaves the rate nil so 1h
// writes are estimated at the cache-creation rate.
func TestRateFromPricing_OneHourCacheWriteLine(t *testing.T) {
	base := []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 3000},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 15000},
		{Unit: domainmodel.Per1KCacheCreationTokens, Amount: 3750},
	}
	rate, ok := rateFromPricing(domainmodel.Pricing{Lines: base})
	if !ok || rate.CacheCreation1hPrice != nil {
		t.Fatalf("no 1h line: ok=%v 1h=%v, want ok and nil", ok, rate.CacheCreation1hPrice)
	}

	rate, ok = rateFromPricing(domainmodel.Pricing{Lines: append(base,
		domainmodel.PriceLine{Unit: domainmodel.Per1KCacheCreation1hTokens, Amount: 6000})})
	if !ok || rate.CacheCreation1hPrice == nil {
		t.Fatalf("1h line: ok=%v 1h=%v", ok, rate.CacheCreation1hPrice)
	}
	if want := decimal.RequireFromString("0.000006"); !rate.CacheCreation1hPrice.Equal(want) {
		t.Fatalf("1h per-token price = %s, want %s", rate.CacheCreation1hPrice, want)
	}
	price, _ := AsPriceLookup(staticSource{rate}).Lookup("m")
	if price.CacheCreation1hPrice == nil || !price.CacheCreation1hPrice.Equal(*rate.CacheCreation1hPrice) {
		t.Fatalf("AsPriceLookup dropped the 1h rate: %+v", price)
	}
}

// TestDBSource_OneHourRateReachesTheAnalyticsEstimate: the 1h rate survives
// LookupWithBasis, the path tokenusage.ResolvePriceWithBasis prices the usage
// row's estimate through, and CalculateCostForModelsTTL, the path the
// not-billed response estimate takes. Before, LookupWithBasis dropped it and
// every 1h write was estimated at the 5m rate even with a 1h line.
func TestDBSource_OneHourRateReachesTheAnalyticsEstimate(t *testing.T) {
	stub := &stubLookup{rows: map[string][]*domainmodel.ProviderModel{
		"anthropic/ttl": {activeRow("anthropic/ttl",
			line(domainmodel.Per1KPromptTokens, 3000),
			line(domainmodel.Per1KCompletionTokens, 15000),
			line(domainmodel.Per1KCacheCreationTokens, 3750),
			line(domainmodel.Per1KCacheReadTokens, 300),
			line(domainmodel.Per1KCacheCreation1hTokens, 6000),
		)},
	}}
	old := tokenusage.DefaultPriceLookup()
	t.Cleanup(func() { tokenusage.SetDefaultPriceLookup(old) })
	tokenusage.SetDefaultPriceLookup(AsPriceLookup(NewDBSource(stub, time.Minute)))

	rate, basis := tokenusage.ResolvePriceWithBasis([]string{"anthropic/ttl"})
	if basis != "catalog_estimate" || rate.CacheCreation1hPrice == nil {
		t.Fatalf("ResolvePriceWithBasis = %+v (%s), want the 1h rate from the catalog", rate, basis)
	}
	// 1000 in, 500 out, 8000 writes of which 5000 are 1h, 2000 reads:
	// 0.003 + 0.0075 + 3000x0.00000375 + 5000x0.000006 + 0.0006
	want := decimal.RequireFromString("0.05235")
	if got := tokenusage.CalculateWithPriceTTL(rate, 1000, 500, 8000, 5000, 2000); !got.Equal(want) {
		t.Fatalf("row estimate = %s, want %s", got, want)
	}
	if got := tokenusage.CalculateCostForModelsTTL([]string{"", "anthropic/ttl"}, 1000, 500, 8000, 5000, 2000); !got.Equal(want) {
		t.Fatalf("response estimate = %s, want %s", got, want)
	}
}

type staticSource struct{ r Rate }

func (s staticSource) Lookup(string) (Rate, bool) { return s.r, true }
