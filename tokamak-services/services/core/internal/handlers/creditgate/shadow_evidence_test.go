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
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// ── PRICE_SOURCE=shadow evidence is explicit ────────

// TestShadowTwoUnpricedHoldsAreUnavailableNeverAMatch: neither the legacy
// catalog (unpricedModel) nor the offering (no sell lines) prices the
// request, so there is nothing to compare: counted unavailable, not match.
func TestShadowTwoUnpricedHoldsAreUnavailableNeverAMatch(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	prices := &creditgate.OfferingPrices{Catalog: pricing.Catalog{MaxCompletionTokens: 8192, ContextLength: 200000}}
	stage := inferencemetrics.PriceStageHold
	match := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch)
	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	probe := &admitProbe{}
	r.mountProbe("/chat", withPrices(unpricedModel, prices), probe)
	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, match, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultMatch), "two unpriced sides are no match")
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable))
}

// TestShadowAdmittedSettlementWithNoUsageIsUnavailable: an admitted,
// charged request whose usage was not reported has nothing to compare at
// settlement; it is counted unavailable rather than skipped.
func TestShadowAdmittedSettlementWithNoUsageIsUnavailable(t *testing.T) {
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
	require.False(t, ticket.Bypassed())

	stage := inferencemetrics.PriceStageSettle
	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	unknown := settleOutcome()
	unknown.UsageKnown = false
	_, _ = gate.Settle(context.Background(), ticket, unknown)
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable))
}

// TestShadowComparesTheSettlementOfABypassedRequest: with billing off the
// ticket is bypassed and has no rating snapshot, yet its settlement is
// compared at the snapshots admission kept (legacy 3000/15000 against the
// offering's 6000/30000), and nothing is charged. With no reported usage
// it is counted unavailable.
func TestShadowComparesTheSettlementOfABypassedRequest(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)
	prices := &creditgate.OfferingPrices{Catalog: sellCatalog(6000, 30000), Holds: []pricing.Catalog{sellCatalog(6000, 30000)}}
	admit := func() creditgate.Ticket {
		gin.SetMode(gin.TestMode)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
		setPrincipal(c)
		ticket, err := gate.Admit(c.Request.Context(), c, withPrices(paidModel, prices)(c))
		require.NoError(t, err)
		require.True(t, ticket.Bypassed(), "billing is off")
		return ticket
	}

	stage := inferencemetrics.PriceStageSettle
	differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
	diff := inferencemetrics.PriceShadowDiffUSD(stage)
	report, err := gate.Settle(context.Background(), admit(), settleOutcome())
	require.NoError(t, err)
	require.False(t, report.Settled, "a bypass is never charged")
	require.Empty(t, stubs.resolutions, "no settlement is written")
	// Legacy: 100*3000/1e9 + 50*15000/1e9 = 0.00105; offering: 0.0021.
	require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers))
	require.InDelta(t, diff+0.00105, inferencemetrics.PriceShadowDiffUSD(stage), 1e-12)

	unavailable := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable)
	unknown := settleOutcome()
	unknown.UsageKnown = false
	_, err = gate.Settle(context.Background(), admit(), unknown)
	require.NoError(t, err)
	require.Equal(t, unavailable+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultUnavailable),
		"no reported usage: no comparison, counted")
}
