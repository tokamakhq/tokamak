package passthrough

import (
	"context"
	"net/http"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/inference"
)

func onePrice(unit domainmodel.PriceUnit, micro domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: unit, Amount: micro, Currency: "USD"}}}
}

// offeringsRow is a row PRICE_SOURCE=offerings selected: its Pricing holds
// the sell price, its cost version differs, and its legacy price differs
// from both, so each figure below can only have come from one of them.
func offeringsRow(sell, cost, legacy domainmodel.Pricing) *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{ID: 7, ModelPublicID: "m", Pricing: sell, Offering: &domainmodel.OfferingPricing{
		Authoritative: true, Legacy: legacy, Sell: sell, SellPriced: true, SellVersionID: uintPtr(70),
		Cost: cost, CostPriced: true, CostVersionID: uintPtr(71)}}
}

func uintPtr(v uint) *uint { return &v }

// forwardAndRecord runs one forward through the producer (Forward) and the
// recorder (RecordUsage) on what the forward reported, and returns the gate
// request it admitted with and the usage row it wrote.
func forwardAndRecord(t *testing.T, adm Admission, usage *inference.PassthroughUsage) (creditgate.Request, tokenusage.TokenUsage) {
	t.Helper()
	var gateReq creditgate.Request
	restore := captureGateRequest(t, &gateReq)
	defer restore()

	repo := &capturingTokenRepo{}
	limits := usagelimits.NewService(&recordingLimitRepo{})
	tracking := usagetracking.NewService(tokenusage.NewService(repo), limits, nil, zerolog.Nop())
	c, _ := newCtx(`{"model":"m"}`, true)
	group := "grp_producer_cost"
	recorded := false
	record := func(status int, u *inference.PassthroughUsage, ids UsageIdentity) bool {
		ids.ReservationGroupID = &group
		RecordUsage(c, tracking, limits, 42, "m", "openai", status, u, ids)
		recorded = true
		return true
	}
	handled, err := Forward(context.Background(), c, &fakeForwarder{status: http.StatusOK, usage: usage},
		passthroughProvider(true), "/v1/images/generations", record, adm)
	require.NoError(t, err)
	require.True(t, handled)
	require.True(t, recorded)
	rows := repo.snapshot()
	require.Len(t, rows, 1)
	return gateReq, rows[0]
}

// TestImagesForwardAdmitsAtTheSellPriceAndRecordsTheCostVersion covers the Images API: the gate is handed the serving offering's sell price, and the row's
// provider_cost_usd is the reported image count at the cost version's
// per-image line, the token figures the upstream also reported being no
// price dimension of an image.
func TestImagesForwardAdmitsAtTheSellPriceAndRecordsTheCostVersion(t *testing.T) {
	sell := onePrice(domainmodel.PerImage, 40000)   // $0.04 per image
	cost := onePrice(domainmodel.PerImage, 25000)   // $0.025 per image
	legacy := onePrice(domainmodel.PerImage, 10000) // $0.01 per image
	pm := offeringsRow(sell, cost, legacy)

	gateReq, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: pm, Images: 2, ImagesCap: 4},
		&inference.PassthroughUsage{Found: true, Images: 2, PromptTokens: 50, CompletionTokens: 4000})

	require.Equal(t, billingceiling.DialectImages, gateReq.Dialect)
	require.NotNil(t, gateReq.Prices)
	require.True(t, gateReq.Prices.Authoritative)
	require.Equal(t, sell.Lines, gateReq.Prices.Catalog.Lines, "admitted at the sell price")
	require.Equal(t, uint(70), *gateReq.Prices.Ref.SellVersionID)

	require.NotNil(t, row.ProviderCostUSD, "an image cost version prices the reported images")
	require.Equal(t, "0.05", row.ProviderCostUSD.String(), "2 images at the cost version's $0.025, not the sell or legacy price")
}

// TestTextForwardWithProviderDataStaysOnTokens: a text request (chat, responses, messages) is admitted at the
// serving offering's sell price and its cost to serve is its tokens at the
// cost version, even when the provider's response carries a top-level
// `data` array the usage scanner counts as images.
func TestTextForwardWithProviderDataStaysOnTokens(t *testing.T) {
	sell := tokenPrice(3000, 15000)
	cost := tokenPrice(2000, 12000)
	cost.Lines = append(cost.Lines, domainmodel.PriceLine{Unit: domainmodel.PerImage, Amount: 25000, Currency: "USD"})
	legacy := tokenPrice(1000, 1000)
	pm := offeringsRow(sell, cost, legacy)

	gateReq, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: pm},
		&inference.PassthroughUsage{Found: true, Images: 3, PromptTokens: 1000, CompletionTokens: 1000})

	require.Equal(t, billingceiling.DialectPassthrough, gateReq.Dialect)
	require.NotNil(t, gateReq.Prices, "the text producer hands admission the offering prices")
	require.True(t, gateReq.Prices.Authoritative)
	require.Equal(t, sell.Lines, gateReq.Prices.Catalog.Lines, "admitted at the sell price")
	require.Equal(t, uint(71), *gateReq.Prices.Ref.CostVersionID)

	require.NotNil(t, row.ProviderCostUSD, "the tokens are priced")
	// 1000*2000/1e9 + 1000*12000/1e9 = 0.014; three `data` entries at the
	// per-image line would have been 0.075.
	require.Equal(t, "0.014", row.ProviderCostUSD.String(), "tokens at the cost version, not the `data` entries")
}

// TestShadowForwardComparesTheRecordedCost: under PRICE_SOURCE=shadow the recorder
// writes the legacy cost to serve and counts it against the cost version;
// two unpriced sides, and a row whose usage was not reported, count
// unavailable, never a match.
func TestShadowForwardComparesTheRecordedCost(t *testing.T) {
	legacy, cost := tokenPrice(1000, 1000), tokenPrice(2000, 12000)
	shadowRow := func(legacy domainmodel.Pricing, costPriced bool) *domainmodel.ProviderModel {
		return &domainmodel.ProviderModel{ID: 7, ModelPublicID: "m", Pricing: legacy, Offering: &domainmodel.OfferingPricing{
			Legacy: legacy, Cost: cost, CostPriced: costPriced}}
	}
	stage := inferencemetrics.PriceStageCost
	usage := &inference.PassthroughUsage{Found: true, PromptTokens: 1000, CompletionTokens: 1000}

	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	_, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: shadowRow(legacy, true)}, usage)
	require.Equal(t, "0.002", row.ProviderCostUSD.String(), "the legacy cost is written")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers), "and compared with 0.014")

	match := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch)
	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	_, row = forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: shadowRow(domainmodel.Pricing{}, false)}, usage)
	require.Nil(t, row.ProviderCostUSD)
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable), "two unpriced sides")
	require.Equal(t, match, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch), "are never a match")

	_, _ = forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: shadowRow(legacy, true)}, &inference.PassthroughUsage{})
	require.Equal(t, unavailable+2, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable), "no reported usage")
}

// TestTranscriptionForwardSellsAndCostsItsSecondsSeparately covers a transcription: the unbilled row's estimate is the reported
// seconds at the SELL price, and provider_cost_usd the same seconds at the
// cost version, never one figure for both.
func TestTranscriptionForwardSellsAndCostsItsSecondsSeparately(t *testing.T) {
	sell := onePrice(domainmodel.Per1KAudioInputSeconds, 6000)   // $6 per 1K seconds
	cost := onePrice(domainmodel.Per1KAudioInputSeconds, 4000)   // $4 per 1K seconds
	legacy := onePrice(domainmodel.Per1KAudioInputSeconds, 1000) // $1 per 1K seconds
	pm := offeringsRow(sell, cost, legacy)

	gateReq, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: pm, AudioSeconds: 60},
		&inference.PassthroughUsage{Found: true, AudioSeconds: 60, PromptTokens: 12})

	require.Equal(t, billingceiling.DialectTranscription, gateReq.Dialect)
	require.Equal(t, sell.Lines, gateReq.Prices.Catalog.Lines)

	require.NotNil(t, row.ProviderCostUSD)
	require.Equal(t, "0.00024", row.ProviderCostUSD.String(), "60 s at the cost version")
	require.Equal(t, "0.00036", row.EstimatedCostUSD.String(), "60 s at the sell price, not the cost to serve")
}

// TestLegacyForwardKeepsOneFigureForSellAndCost: under legacy (no
// Offering) the row's own price is both, as before offerings existed.
func TestLegacyForwardKeepsOneFigureForSellAndCost(t *testing.T) {
	legacy := onePrice(domainmodel.Per1KAudioInputSeconds, 1000)
	pm := &domainmodel.ProviderModel{ID: 7, ModelPublicID: "m", Pricing: legacy}
	gateReq, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: pm, AudioSeconds: 60},
		&inference.PassthroughUsage{Found: true, AudioSeconds: 60})
	require.Nil(t, gateReq.Prices)
	require.Equal(t, "0.00006", row.ProviderCostUSD.String())
	require.Equal(t, "0.00006", row.EstimatedCostUSD.String())
}

// TestShadowForwardOfARemappedProducerCostsUnavailable:
// the served offering was remapped and repriced after this replica cached
// it (ProducerChanged): the legacy cost is written as before, and the cost
// comparison is unavailable, never rated at the replacement's cost version.
func TestShadowForwardOfARemappedProducerCostsUnavailable(t *testing.T) {
	legacy, cost := tokenPrice(1000, 1000), tokenPrice(2000, 12000)
	pm := &domainmodel.ProviderModel{ID: 7, ModelPublicID: "m", Pricing: legacy, Offering: &domainmodel.OfferingPricing{
		Legacy: legacy, Cost: cost, CostPriced: true, CostVersionID: uintPtr(22), ProducerChanged: true}}
	stage := inferencemetrics.PriceStageCost
	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	_, row := forwardAndRecord(t, Admission{ModelKey: "m", ProviderModel: pm},
		&inference.PassthroughUsage{Found: true, PromptTokens: 1000, CompletionTokens: 1000})
	require.Equal(t, "0.002", row.ProviderCostUSD.String(), "the legacy cost is written")
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable))
	require.Equal(t, differs, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers), "never rated at the replacement's cost version")
}
