package creditgate_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// ── PRICE_SOURCE: the gate admits at the offering prices ────────────
//
// With PRICE_SOURCE=offerings the producer hands the gate the serving
// offering's sell price and the sell prices of every offering the router may
// pick. The hold covers the dearest of them; the snapshot, which settlement
// rates at, keeps the serving offering's lines and names its versions. With
// PRICE_SOURCE=shadow the same prices are quoted beside the legacy ones and
// only counted.

// admitProbe captures the ticket a mounted producer was admitted with.
type admitProbe struct {
	ticket creditgate.Ticket
	err    error
}

func (r *rig) mountProbe(path string, build func(*gin.Context) creditgate.Request, probe *admitProbe) {
	r.engine.POST(path, func(c *gin.Context) {
		setPrincipal(c)
		probe.ticket, probe.err = r.gate.Admit(c.Request.Context(), c, build(c))
		if probe.err != nil {
			if creditgate.WriteAdmissionRefusal(c, probe.err) {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": probe.err.Error()})
			return
		}
		_ = r.gate.Dispatch(c.Request.Context(), probe.ticket, func(context.Context, uuid.UUID) error { return nil })
		c.JSON(http.StatusOK, gin.H{})
	})
}

func sellCatalog(prompt, completion int64) pricing.Catalog {
	return pricing.Catalog{
		Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, prompt), line(domainmodel.Per1KCompletionTokens, completion)},
		MaxCompletionTokens: 8192,
		ContextLength:       200000,
	}
}

func uintp(v uint) *uint { return &v }

func withPrices(model string, prices *creditgate.OfferingPrices) func(*gin.Context) creditgate.Request {
	base := chatRequest(model)
	return func(c *gin.Context) creditgate.Request {
		req := base(c)
		req.Prices = prices
		return req
	}
}

type snapshotView struct {
	PricingVersion string `json:"pricing_version"`
	Lines          []struct {
		Unit   string `json:"unit"`
		Amount int64  `json:"amount_micro_usd"`
	} `json:"lines"`
	Amount        string                   `json:"amount"`
	ServingAmount string                   `json:"serving_amount"`
	PriceRef      *billingceiling.PriceRef `json:"price_ref"`
}

func childSnapshot(t *testing.T, r *rig) (snapshotView, map[string]json.RawMessage) {
	t.Helper()
	children := r.attempts.providers()
	require.Len(t, children, 1)
	var view snapshotView
	require.NoError(t, json.Unmarshal(children[0].PricingSnapshot, &view))
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(children[0].PricingSnapshot, &raw))
	return view, raw
}

// TestOfferingsHoldCoversTheDearestOfferingAndSettlesAtTheServingOne pins the
// cutover's three money rules on one request. The serving offering sells at
// 3000/15000 µUSD per 1K (ceiling 0.06444, see fallback_test.go); a sibling
// the router may pick sells at 6000/30000:
//
//	1000 * 6000 / 1e9 + 4096 * 30000 / 1e9 = 0.006 + 0.12288 = 0.12888
//
// The model key is one the legacy catalog does not price at all, so the
// admission can only have come from the offering prices.
func TestOfferingsHoldCoversTheDearestOfferingAndSettlesAtTheServingOne(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	prices := &creditgate.OfferingPrices{
		Authoritative: true,
		Catalog:       sellCatalog(3000, 15000),
		Holds:         []pricing.Catalog{sellCatalog(3000, 15000), sellCatalog(6000, 30000)},
		Ref:           billingceiling.PriceRef{OfferingID: 42, SellVersionID: uintp(7), SellOverride: true, CostVersionID: uintp(9)},
	}
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(unpricedModel, prices), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, probe.err)
	require.NotNil(t, probe.ticket.Decision.Attempt.AuthorizedAmount)
	require.Equal(t, "0.12888", probe.ticket.Decision.Attempt.AuthorizedAmount.String(),
		"the hold covers the dearest offering the router may pick")

	snap, _ := childSnapshot(t, r)
	require.Equal(t, billingceiling.PricingVersionOf(prices.Catalog.Lines), snap.PricingVersion,
		"the pricing version stays the content hash of the serving offering's lines")
	require.Len(t, snap.Lines, 2)
	for _, l := range snap.Lines {
		switch domainmodel.PriceUnit(l.Unit) {
		case domainmodel.Per1KPromptTokens:
			require.EqualValues(t, 3000, l.Amount, "settlement rates at the serving offering's sell price")
		case domainmodel.Per1KCompletionTokens:
			require.EqualValues(t, 15000, l.Amount)
		default:
			require.Fail(t, "unexpected price unit", l.Unit)
		}
	}
	require.Equal(t, "0.064440000000", snap.ServingAmount, "the serving ceiling is recorded beside the raised hold")
	require.NotNil(t, snap.PriceRef)
	require.Equal(t, uint(42), snap.PriceRef.OfferingID)
	require.Equal(t, uint(7), *snap.PriceRef.SellVersionID)
	require.Equal(t, uint(9), *snap.PriceRef.CostVersionID)
	require.True(t, snap.PriceRef.SellOverride)
	_, pv := probe.ticket.RatingSnapshot()
	require.Equal(t, snap.PricingVersion, pv)
}

// TestOfferingsWithoutASellPriceNeverBorrowsTheKeysRate is the "not priced"
// rule: the legacy catalog prices the key (paidModel), but the serving
// offering has no sell price, so the request is unboundable and a
// credit-authorized admission is refused 422 rather than charged another
// offering's price.
func TestOfferingsWithoutASellPriceNeverBorrowsTheKeysRate(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	prices := &creditgate.OfferingPrices{
		Authoritative: true,
		Catalog:       pricing.Catalog{MaxCompletionTokens: 8192, ContextLength: 200000},
		Holds:         []pricing.Catalog{sellCatalog(6000, 30000)},
		Ref:           billingceiling.PriceRef{OfferingID: 42},
	}
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(paidModel, prices), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Empty(t, r.attempts.providers(), "no provider is contacted")
}

// TestOfferingsHoldIsRaisedAboveAFreeServingPrice:
// a free serving offering never lowers the hold below a priced sibling the
// router may pick; the snapshot keeps the serving (zero) lines.
func TestOfferingsHoldIsRaisedAboveAFreeServingPrice(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	prices := &creditgate.OfferingPrices{
		Authoritative: true,
		Catalog:       sellCatalog(0, 0),
		Holds:         []pricing.Catalog{sellCatalog(0, 0), sellCatalog(6000, 30000)},
	}
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(unpricedModel, prices), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.False(t, probe.ticket.Quote.Free())
	require.NotNil(t, probe.ticket.Decision.Attempt.AuthorizedAmount)
	require.Equal(t, "0.12888", probe.ticket.Decision.Attempt.AuthorizedAmount.String(),
		"the priced sibling's ceiling is held")
	snap, _ := childSnapshot(t, r)
	require.Equal(t, "0.000000000000", snap.ServingAmount)
	for _, l := range snap.Lines {
		require.Zero(t, l.Amount, "the snapshot keeps the free serving lines")
	}
}

// TestOfferingsHoldRatesEachCandidateAtItsOwnLimits: a sibling whose own max_completion_tokens is larger bounds a larger
// output, so its ceiling is computed at its own limits, not the serving
// row's. Serving: 3000/15000 at max 1024 output tokens; sibling: the same
// price at max 8192, so 1000*3000/1e9 + 8192*15000/1e9 = 0.003 + 0.12288.
func TestOfferingsHoldRatesEachCandidateAtItsOwnLimits(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	serving := sellCatalog(3000, 15000)
	serving.MaxCompletionTokens = 1024
	sibling := sellCatalog(3000, 15000)
	sibling.MaxCompletionTokens = 8192
	prices := &creditgate.OfferingPrices{Authoritative: true, Catalog: serving, Holds: []pricing.Catalog{serving, sibling}}
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(unpricedModel, prices), probe)

	build := withPrices(unpricedModel, prices)
	r.engine.POST("/chat-big", func(c *gin.Context) {
		setPrincipal(c)
		req := build(c)
		big := int64(8192)
		req.Units.MaxOutputTokens = &big
		probe.ticket, probe.err = r.gate.Admit(c.Request.Context(), c, req)
		require.NoError(t, probe.err)
		_ = r.gate.Dispatch(c.Request.Context(), probe.ticket, func(context.Context, uuid.UUID) error { return nil })
		c.JSON(http.StatusOK, gin.H{})
	})
	rec := r.post(t, "/chat-big")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "0.12588", probe.ticket.Decision.Attempt.AuthorizedAmount.String(),
		"the sibling's own output bound is held, not the serving row's 1024")
}

// TestOfferingsRaisedHoldCapturesAtTheServingPrice: the
// hold covers the dearest candidate, but the capture is the observed usage
// rated at the serving offering's sell price, never the hold's.
func TestOfferingsRaisedHoldCapturesAtTheServingPrice(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)
	prices := &creditgate.OfferingPrices{
		Authoritative: true,
		Catalog:       sellCatalog(3000, 15000),
		Holds:         []pricing.Catalog{sellCatalog(3000, 15000), sellCatalog(6000, 30000)},
		Ref:           billingceiling.PriceRef{OfferingID: 42, SellVersionID: uintp(7), CostVersionID: uintp(9)},
	}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)
	ticket, err := gate.Admit(c.Request.Context(), c, withPrices(unpricedModel, prices)(c))
	require.NoError(t, err)
	require.Equal(t, "0.12888", ticket.Decision.Attempt.AuthorizedAmount.String())
	require.NoError(t, gate.Dispatch(c.Request.Context(), ticket, func(context.Context, uuid.UUID) error { return nil }))

	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.True(t, report.Settled)
	// 100 * 3000 / 1e9 + 50 * 15000 / 1e9 = 0.0003 + 0.00075
	stored := stubs.resolutions[ticket.ExecutionID]
	require.Equal(t, "0.00105", stored.Money.RatedActual.String(), "rated at the serving sell price")
	require.Equal(t, "0.00105", stored.Money.CustomerCharge.String(), "and captured at it, not at the raised hold")
}

// TestShadowPricesAreQuotedButNeverAdmittedAt: under PRICE_SOURCE=shadow the
// legacy catalog admits (0.06444 for paidModel) and the offering quote is
// only counted, here as a difference of 0.12888 - 0.06444.
func TestShadowPricesAreQuotedButNeverAdmittedAt(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	prices := &creditgate.OfferingPrices{
		Catalog: sellCatalog(6000, 30000),
		Holds:   []pricing.Catalog{sellCatalog(6000, 30000)},
		Ref:     billingceiling.PriceRef{OfferingID: 42, SellVersionID: uintp(7)},
	}
	differs := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultDiffers)
	diffUSD := inferencemetrics.PriceShadowDiffUSD(inferencemetrics.PriceStageHold)
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(paidModel, prices), probe)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "0.06444", probe.ticket.Decision.Attempt.AuthorizedAmount.String(),
		"the legacy price admits the request")
	_, raw := childSnapshot(t, r)
	require.NotContains(t, raw, "price_ref", "a legacy snapshot carries no offering versions")
	require.NotContains(t, raw, "serving_amount")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultDiffers))
	require.InDelta(t, diffUSD+0.06444, inferencemetrics.PriceShadowDiffUSD(inferencemetrics.PriceStageHold), 1e-9)
}

// TestShadowCountsAMatchingHold: equal prices count a match, no difference.
func TestShadowCountsAMatchingHold(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	prices := &creditgate.OfferingPrices{Catalog: sellCatalog(3000, 15000), Holds: []pricing.Catalog{sellCatalog(3000, 15000)}}
	match := inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultMatch)
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(paidModel, prices), probe)
	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, match+1, inferencemetrics.PriceShadowCount(inferencemetrics.PriceStageHold, inferencemetrics.PriceResultMatch))
}

// TestOfferingPricesOf builds the gate's prices from a row the price source
// annotated, and nothing from a row it did not.
func TestOfferingPricesOf(t *testing.T) {
	require.Nil(t, creditgate.OfferingPricesOf(nil))
	require.Nil(t, creditgate.OfferingPricesOf(&domainmodel.ProviderModel{ID: 1}), "legacy mode carries no offering prices")

	sell := domainmodel.Pricing{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 3000)}}
	dear := domainmodel.Pricing{Lines: []domainmodel.PriceLine{line(domainmodel.Per1KPromptTokens, 9000)}}
	servingLimits := &domainmodel.TokenLimits{ContextLength: 1000, MaxCompletionTokens: 100}
	pm := &domainmodel.ProviderModel{ID: 5, TokenLimits: servingLimits,
		Offering: &domainmodel.OfferingPricing{Authoritative: true, Sell: sell, SellPriced: true, SellVersionID: uintp(3),
			CostVersionID: uintp(4), Holds: []domainmodel.OfferingHold{
				{OfferingID: 5, Sell: sell, SellPriced: true, TokenLimits: servingLimits},
				{OfferingID: 6, Sell: dear, SellPriced: true, TokenLimits: &domainmodel.TokenLimits{ContextLength: 4000, MaxCompletionTokens: 900}},
				{OfferingID: 7},
			}}}
	got := creditgate.OfferingPricesOf(pm)
	require.True(t, got.Authoritative)
	require.Equal(t, sell.Lines, got.Catalog.Lines)
	require.EqualValues(t, 1000, got.Catalog.ContextLength)
	require.EqualValues(t, 100, got.Catalog.MaxCompletionTokens)
	require.Len(t, got.Holds, 2, "a candidate with no sell price cannot be rated")
	require.Equal(t, dear.Lines, got.Holds[1].Lines)
	require.EqualValues(t, 900, got.Holds[1].MaxCompletionTokens, "each hold takes its own row's limits")
	require.EqualValues(t, 4000, got.Holds[1].ContextLength)
	require.Equal(t, billingceiling.PriceRef{OfferingID: 5, SellVersionID: uintp(3), CostVersionID: uintp(4)}, got.Ref)

	pm.Offering.SellPriced = false
	require.Empty(t, creditgate.OfferingPricesOf(pm).Catalog.Lines, "an offering with no sell price has no catalog lines")
}

// TestShadowComparesHoldsWithBillingDisabled: the
// shadow comparison does not depend on the request being charged, so a
// deployment with billing off (or an exempt request) still counts it.
func TestShadowComparesHoldsWithBillingDisabled(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	prices := &creditgate.OfferingPrices{
		Catalog: sellCatalog(6000, 30000),
		Holds:   []pricing.Catalog{sellCatalog(6000, 30000)},
	}
	stage := inferencemetrics.PriceStageHold
	total := func() float64 {
		sum := 0.0
		for _, result := range []string{inferencemetrics.PriceResultMatch, inferencemetrics.PriceResultDiffers,
			inferencemetrics.PriceResultOfferingUnpriced, inferencemetrics.PriceResultLegacyUnpriced} {
			sum += inferencemetrics.PriceShadowCount(stage, result)
		}
		return sum
	}
	before := total()
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(paidModel, prices), probe)
	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.True(t, probe.ticket.Bypassed(), "billing is off: nothing is held")
	require.Equal(t, before+1, total(), "but the hold is still compared")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
}

// TestShadowSettleComparesThroughTheGate (settle shadow)
// through the gate's own Settle: the charge is the legacy rating, and the
// difference to the offering rating is counted.
func TestShadowSettleComparesThroughTheGate(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)
	prices := &creditgate.OfferingPrices{Catalog: sellCatalog(6000, 30000), Holds: []pricing.Catalog{sellCatalog(6000, 30000)}}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)
	ticket, err := gate.Admit(c.Request.Context(), c, withPrices(paidModel, prices)(c))
	require.NoError(t, err)
	require.NoError(t, gate.Dispatch(c.Request.Context(), ticket, func(context.Context, uuid.UUID) error { return nil }))

	stage := inferencemetrics.PriceStageSettle
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	diff := inferencemetrics.PriceShadowDiffUSD(stage)
	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.True(t, report.Settled)
	// Legacy (paidModel, 3000/15000): 100*3000/1e9 + 50*15000/1e9 = 0.00105.
	// Offering: 100*6000/1e9 + 50*30000/1e9 = 0.0021.
	stored := stubs.resolutions[ticket.ExecutionID]
	require.Equal(t, "0.00105", stored.Money.CustomerCharge.String(), "the legacy price is charged")
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
	require.InDelta(t, diff+0.00105, inferencemetrics.PriceShadowDiffUSD(stage), 1e-12)
}
