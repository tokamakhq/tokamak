package passthrough

import (
	"testing"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
)

// TestProviderCostUSD_OneHourCacheWrites: the cost to serve prices 1h writes on
// the provider model's 1h line when it has one, and at the cache-creation rate
// when it does not.
func TestProviderCostUSD_OneHourCacheWrites(t *testing.T) {
	base := []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 3000, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 15000, Currency: "USD"},
		{Unit: domainmodel.Per1KCacheCreationTokens, Amount: 3750, Currency: "USD"},
	}
	usage := &inference.PassthroughUsage{CacheWriteTokens: 1000, CacheWrite1hTokens: 400}

	got, ok := ProviderCostUSD(lines(base...), usage)
	if !ok {
		t.Fatal("priced model must report ok")
	}
	// No 1h line: all 1000 writes at 3750 -> 0.00375.
	if got.String() != "0.00375" {
		t.Errorf("without a 1h line cost = %s, want 0.00375", got.String())
	}

	with1h := append(append([]domainmodel.PriceLine(nil), base...),
		domainmodel.PriceLine{Unit: domainmodel.Per1KCacheCreation1hTokens, Amount: 6000, Currency: "USD"})
	got, ok = ProviderCostUSD(lines(with1h...), usage)
	if !ok {
		t.Fatal("a 1h line is a known unit and must not make the quote unknown")
	}
	// 600 x 3750 / 1e9 = 0.00225; 400 x 6000 / 1e9 = 0.0024 -> 0.00465
	if got.String() != "0.00465" {
		t.Errorf("with a 1h line cost = %s, want 0.00465", got.String())
	}
}
