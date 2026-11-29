package passthrough

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/inference"
)

func tokenPrice(prompt, completion domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: prompt, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: completion, Currency: "USD"},
	}}
}

// TestProviderCostIsTheServingOfferingsCostVersion: with
// PRICE_SOURCE=offerings provider_cost_usd is rated at the serving
// offering's cost version, never at its sell price (which its Pricing holds
// by then) nor at provider_models.pricing.
func TestProviderCostIsTheServingOfferingsCostVersion(t *testing.T) {
	sell, cost, legacy := tokenPrice(3000, 15000), tokenPrice(2000, 12000), tokenPrice(1000, 1000)
	pm := &domainmodel.ProviderModel{Pricing: sell, Offering: &domainmodel.OfferingPricing{
		Authoritative: true, Legacy: legacy, Sell: sell, SellPriced: true, Cost: cost, CostPriced: true}}
	require.Equal(t, &cost, providerPricingOf(pm))
	require.Nil(t, shadowCostOf(pm), "nothing to compare once offerings are authoritative")

	pm.Offering.CostPriced = false
	require.Nil(t, providerPricingOf(pm), "no cost version: provider_cost_usd is NULL, not the sell price")

	legacyRow := &domainmodel.ProviderModel{Pricing: legacy}
	require.Equal(t, &legacy, providerPricingOf(legacyRow), "legacy: the row's own price, as before")
	require.Nil(t, providerPricingOf(&domainmodel.ProviderModel{}))
	require.Nil(t, providerPricingOf(nil))
}

// TestShadowCostIsComparedNeverWritten: under PRICE_SOURCE=shadow the legacy
// price is what provider_cost_usd is rated at; the cost version is rated
// beside it and only counted.
func TestShadowCostIsComparedNeverWritten(t *testing.T) {
	cost, legacy := tokenPrice(2000, 12000), tokenPrice(1000, 1000)
	pm := &domainmodel.ProviderModel{Pricing: legacy, Offering: &domainmodel.OfferingPricing{
		Legacy: legacy, Cost: cost, CostPriced: true}}
	require.Equal(t, &legacy, providerPricingOf(pm))
	require.Equal(t, &cost, shadowCostOf(pm))

	usage := &inference.PassthroughUsage{PromptTokens: 1000, CompletionTokens: 1000}
	legacyCost, ok := ProviderCostUSD(providerPricingOf(pm), usage)
	require.True(t, ok)
	require.Equal(t, "0.002", legacyCost.String())

	stage := inferencemetrics.PriceStageCost
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	diff := inferencemetrics.PriceShadowDiffUSD(stage)
	observeShadowCost("", shadowCostOf(pm), legacyCost, ok, usage)
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
	// 1000*2000/1e9 + 1000*12000/1e9 = 0.014; |0.002 - 0.014| = 0.012
	require.InDelta(t, diff+0.012, inferencemetrics.PriceShadowDiffUSD(stage), 1e-12)

	pm.Offering.CostPriced = false
	unpriced := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultOfferingUnpriced)
	observeShadowCost("", shadowCostOf(pm), legacyCost, ok, usage)
	require.Equal(t, unpriced+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultOfferingUnpriced))

	before := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch)
	observeShadowCost("", nil, decimal.Zero, false, usage)
	require.Equal(t, before, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch), "legacy mode compares nothing")
}
