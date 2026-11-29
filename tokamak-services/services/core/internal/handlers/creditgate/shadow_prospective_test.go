package creditgate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// ── Shadow's hold is the prospective route's ────────────
//
// Under PRICE_SOURCE=shadow the hold is compared at what offerings would
// admit: the offering offerings would serve (its own sell price and
// limits), raised to the dearest prospective candidate. The settlement is
// compared at the offering legacy actually served, at its own sell
// version: never at a replacement's.

var routeLimits = &domainmodel.TokenLimits{MaxCompletionTokens: 8192, ContextLength: 200000}

func sellPricing(prompt, completion int64) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		line(domainmodel.Per1KPromptTokens, prompt), line(domainmodel.Per1KCompletionTokens, completion)}}
}

// shadowAdmit admits one shadowed chat request at prices with billing off,
// so the ticket is bypassed and its settlement compared, never charged.
func shadowAdmit(t *testing.T, gate *creditgate.Gate, prices *creditgate.OfferingPrices) creditgate.Ticket {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)
	ticket, err := gate.Admit(c.Request.Context(), c, withPrices(paidModel, prices)(c))
	require.NoError(t, err)
	return ticket
}

// TestShadowHoldsAtTheProspectiveRoute: legacy serves offering 1, which
// offerings would not route to (no cost version: its own sell side is
// unpriced); offerings would serve offering 2. The hold is compared at
// offering 2's sell price, exactly as a request admitted at offering 2
// is, never counted offering_unpriced because the legacy row is.
func TestShadowHoldsAtTheProspectiveRoute(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	gate := settlingGate(t, r, newSettleStubs())
	route := sellPricing(12000, 60000)
	served := &domainmodel.ProviderModel{ID: 1, TokenLimits: routeLimits, Offering: &domainmodel.OfferingPricing{
		Route: &domainmodel.OfferingHold{OfferingID: 2, Sell: route, SellPriced: true, TokenLimits: routeLimits},
		Holds: []domainmodel.OfferingHold{{OfferingID: 2, Sell: route, SellPriced: true, TokenLimits: routeLimits}},
	}}
	stage := inferencemetrics.PriceStageHold
	unpriced := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultOfferingUnpriced)
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	diff := inferencemetrics.PriceShadowDiffUSD(stage)

	shadowAdmit(t, gate, creditgate.OfferingPricesOf(served))
	require.Equal(t, unpriced, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultOfferingUnpriced),
		"offerings would serve a priced offering: the hold is not unpriced")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
	got := inferencemetrics.PriceShadowDiffUSD(stage) - diff

	// The same request admitted at offering 2 itself.
	diff = inferencemetrics.PriceShadowDiffUSD(stage)
	shadowAdmit(t, gate, &creditgate.OfferingPrices{Catalog: sellCatalog(12000, 60000), Holds: []pricing.Catalog{sellCatalog(12000, 60000)}})
	require.InDelta(t, inferencemetrics.PriceShadowDiffUSD(stage)-diff, got, 1e-12, "the hold of the route offerings would serve")
}

// TestShadowSettlesAtTheProducersOwnVersions: legacy serves offering 1
// (sold at 6000/30000); offerings would serve offering 2 (12000/60000).
// The observed usage is compared at offering 1's sell price: legacy
// 100*3000/1e9 + 50*15000/1e9 = 0.00105 against 0.0021, a 0.00105 delta,
// never offering 2's 0.0042.
func TestShadowSettlesAtTheProducersOwnVersions(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	gate := settlingGate(t, r, newSettleStubs())
	own, route := sellPricing(6000, 30000), sellPricing(12000, 60000)
	served := &domainmodel.ProviderModel{ID: 1, TokenLimits: routeLimits, Offering: &domainmodel.OfferingPricing{
		Sell: own, SellPriced: true, SellVersionID: uintp(11), CostVersionID: uintp(12),
		Route: &domainmodel.OfferingHold{OfferingID: 2, Sell: route, SellPriced: true, TokenLimits: routeLimits},
		Holds: []domainmodel.OfferingHold{
			{OfferingID: 1, Sell: own, SellPriced: true, TokenLimits: routeLimits},
			{OfferingID: 2, Sell: route, SellPriced: true, TokenLimits: routeLimits}},
	}}
	ticket := shadowAdmit(t, gate, creditgate.OfferingPricesOf(served))
	stage := inferencemetrics.PriceStageSettle
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	diff := inferencemetrics.PriceShadowDiffUSD(stage)
	_, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
	require.InDelta(t, diff+0.00105, inferencemetrics.PriceShadowDiffUSD(stage), 1e-12, "rated at the producer's own sell version")
}

// TestShadowRemappedProducerSettlesUnavailable: the
// served offering was remapped and repriced after this replica cached it
// (ProducerChanged): the hold is still compared at the prospective route,
// while the settlement is unavailable, never rated at the replacement
// upstream's sell version.
func TestShadowRemappedProducerSettlesUnavailable(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	gate := settlingGate(t, r, newSettleStubs())
	replacement := sellPricing(12000, 60000)
	served := &domainmodel.ProviderModel{ID: 1, TokenLimits: routeLimits, Offering: &domainmodel.OfferingPricing{
		Sell: replacement, SellPriced: true, SellVersionID: uintp(21), CostVersionID: uintp(22), ProducerChanged: true,
		Route: &domainmodel.OfferingHold{OfferingID: 1, Sell: replacement, SellPriced: true, TokenLimits: routeLimits},
		Holds: []domainmodel.OfferingHold{{OfferingID: 1, Sell: replacement, SellPriced: true, TokenLimits: routeLimits}},
	}}
	hold := inferencemetrics.PriceStageHold
	holdDiffers := inferencemetrics.PriceShadowCount(hold, inferencemetrics.PriceResultDiffers)
	holdDiff := inferencemetrics.PriceShadowDiffUSD(hold)
	ticket := shadowAdmit(t, gate, creditgate.OfferingPricesOf(served))
	require.Equal(t, holdDiffers+1, inferencemetrics.PriceShadowCount(hold, inferencemetrics.PriceResultDiffers),
		"the hold is compared at the prospective route")
	gotHold := inferencemetrics.PriceShadowDiffUSD(hold) - holdDiff
	holdDiff = inferencemetrics.PriceShadowDiffUSD(hold)
	shadowAdmit(t, gate, &creditgate.OfferingPrices{Catalog: sellCatalog(12000, 60000), Holds: []pricing.Catalog{sellCatalog(12000, 60000)}})
	require.InDelta(t, inferencemetrics.PriceShadowDiffUSD(hold)-holdDiff, gotHold, 1e-12, "at the fresh route's sell price")

	settle := inferencemetrics.PriceStageSettle
	unavailable := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultUnavailable)
	differs := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultDiffers)
	match := inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultMatch)
	_, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultUnavailable))
	require.Equal(t, differs, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultDiffers), "never rated at the replacement's version")
	require.Equal(t, match, inferencemetrics.PriceShadowCount(settle, inferencemetrics.PriceResultMatch))
}
