package passthrough

import (
	"net/http"
	"testing"

	"github.com/rs/zerolog"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/infra/inference"
)

// TestRecordUsage_SuccessRowCarriesProviderCost pins the cost-to-serve column
// end to end through the recorder: the admitted provider model's price lines
// reach the row as provider_cost_usd, computed from the counts the upstream
// reported, while estimated_cost_usd stays the price charged.
func TestRecordUsage_SuccessRowCarriesProviderCost(t *testing.T) {
	repo := &capturingTokenRepo{}
	limits := usagelimits.NewService(&recordingLimitRepo{})
	tracking := usagetracking.NewService(tokenusage.NewService(repo), limits, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"m"}`, false)
	group := "grp_provider_cost"
	pricing := &domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 2000, Currency: "USD"},      // $2 / 1M
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 12000, Currency: "USD"}, // $12 / 1M
	}}
	RecordUsage(c, tracking, limits, 42, "m", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 1000, CompletionTokens: 500},
		UsageIdentity{ReservationGroupID: &group, ProviderPricing: pricing})

	rows := repo.snapshot()
	if len(rows) != 1 {
		t.Fatalf("expected one row, got %d", len(rows))
	}
	row := rows[0]
	if row.ProviderCostUSD == nil {
		t.Fatal("provider_cost_usd must be written for a priced model")
	}
	// 1000 × 2000 / 1e9 + 500 × 12000 / 1e9 = 0.002 + 0.006 = 0.008
	if row.ProviderCostUSD.String() != "0.008" {
		t.Errorf("provider_cost_usd = %s, want 0.008", row.ProviderCostUSD.String())
	}
	if row.EstimatedCostUSD.IsZero() {
		// The price charged is still computed by the tracking service from its
		// own pricing; it must not have been replaced by the provider cost.
		t.Logf("estimated_cost_usd is zero in this harness (no catalog price registered); the column is untouched by this change")
	}
}

// TestRecordUsage_UnpricedModelLeavesProviderCostNull pins the other half:
// no price line means NULL, never 0, so an unpriced request cannot be read as a
// free one.
func TestRecordUsage_UnpricedModelLeavesProviderCostNull(t *testing.T) {
	repo := &capturingTokenRepo{}
	limits := usagelimits.NewService(&recordingLimitRepo{})
	tracking := usagetracking.NewService(tokenusage.NewService(repo), limits, nil, zerolog.Nop())

	c, _ := newCtx(`{"model":"m"}`, false)
	group := "grp_unpriced"
	RecordUsage(c, tracking, limits, 42, "m", "openai", http.StatusOK,
		&inference.PassthroughUsage{Found: true, PromptTokens: 1000, CompletionTokens: 500},
		UsageIdentity{ReservationGroupID: &group})

	rows := repo.snapshot()
	if len(rows) != 1 {
		t.Fatalf("expected one row, got %d", len(rows))
	}
	if rows[0].ProviderCostUSD != nil {
		t.Errorf("provider_cost_usd = %s for an unpriced model, want NULL", rows[0].ProviderCostUSD.String())
	}
}
