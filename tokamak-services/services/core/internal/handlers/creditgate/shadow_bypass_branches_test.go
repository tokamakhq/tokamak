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
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// TestShadowSettlesEveryBypassBranch: every
// successful ticket admission returns carries the shadow state (one shared
// step), so a bypassed request is compared at settlement whichever branch
// bypassed it: the organization's own key (charge-exempt), an organization
// billing has not enrolled (the coordinator's DISABLED answer) and an
// unbound principal (unattributable). The legacy and offering rates differ,
// so each settlement counts differs with its delta, and nothing is charged.
func TestShadowSettlesEveryBypassBranch(t *testing.T) {
	offering := &creditgate.OfferingPrices{Catalog: sellCatalog(6000, 30000), Holds: []pricing.Catalog{sellCatalog(6000, 30000)}}
	for name, tc := range map[string]struct {
		mode      billingattempt.Mode
		model     string
		exempt    bool
		subject   string
		wantDelta float64
	}{
		// Legacy 100*3000/1e9 + 50*15000/1e9 = 0.00105; offering 0.0021.
		"charge-exempt (the organization's own key)": {billingattempt.ModeEnforced, paidModel, true, testSubject, 0.00105},
		"per-organization unenrolled (DISABLED)":     {billingattempt.ModeDisabled, paidModel, false, testSubject, 0.00105},
		// Legacy 0 (a free model); offering 0.0021.
		"unattributable (unbound principal)": {billingattempt.ModeEnforced, freeModel, false, "", 0.0021},
	} {
		t.Run(name, func(t *testing.T) {
			peer := newPeer()
			peer.mode = tc.mode
			r := buildRig(t, peer, billing.CeilingAuthority)
			stubs := newSettleStubs()
			gate := settlingGate(t, r, stubs)

			gin.SetMode(gin.TestMode)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
			setPrincipalWithSubject(c, tc.subject)
			req := withPrices(tc.model, offering)(c)
			req.ChargeExempt = tc.exempt
			ticket, err := gate.Admit(c.Request.Context(), c, req)
			require.NoError(t, err)
			require.True(t, ticket.Bypassed(), "the branch under test bypasses billing")

			stage := inferencemetrics.PriceStageSettle
			differs := inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers)
			diff := inferencemetrics.PriceShadowDiffUSD(stage)
			report, err := gate.Settle(context.Background(), ticket, settleOutcome())
			require.NoError(t, err)
			require.Equal(t, differs+1, inferencemetrics.PriceShadowCount(stage, inferencemetrics.PriceResultDiffers),
				"the settlement is compared")
			require.InDelta(t, diff+tc.wantDelta, inferencemetrics.PriceShadowDiffUSD(stage), 1e-12)
			require.False(t, report.Settled, "a bypass is never charged")
			require.Empty(t, stubs.resolutions, "no settlement is written")
			require.Zero(t, r.peer.authorizes, "no hold was taken")
		})
	}
}
