package creditgate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// TestSettleRatesOneHourCacheWritesThroughARealGate is the same rule at the seam:
// a passthrough forward that wrote a 1h cache, settled through a real gate on a
// catalog with no 1h line (every catalog today), is charged for the 1h writes at
// the cache-creation rate, stays within its ceiling, and its usage row carries
// the 1h part.
func TestSettleRatesOneHourCacheWritesThroughARealGate(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
	setPrincipal(c)
	ticket, err := gate.Admit(c.Request.Context(), c, chatRequest(cachedModel)(c))
	require.NoError(t, err)
	require.False(t, ticket.Bypassed(), "the rig is an enforcing deployment")
	require.NoError(t, gate.Dispatch(c.Request.Context(), ticket,
		func(context.Context, uuid.UUID) error { return nil }))

	report, err := gate.Settle(context.Background(), ticket, creditgate.SettleOutcome{
		Outcome:            billingsettle.OutcomeProviderSuccess,
		ServingProvider:    "anthropic",
		UsageKnown:         true,
		PromptTokens:       4,
		CompletionTokens:   91,
		CacheWriteTokens:   8000,
		CacheWrite1hTokens: 6000,
	})
	require.NoError(t, err)
	require.True(t, report.Settled)
	require.Equal(t, billingcontract.ResolutionCapture, report.Resolution)

	snapshot, _ := ticket.RatingSnapshot()
	want, err := billingceiling.RateFromSnapshot(snapshot, billingceiling.Observed{
		PromptTokens: 4, CompletionTokens: 91, CacheWriteTokens: 8000, CacheWrite1hTokens: 6000, Requests: 1,
	})
	require.NoError(t, err)
	asFiveMinute, err := billingceiling.RateFromSnapshot(snapshot, billingceiling.Observed{
		PromptTokens: 4, CompletionTokens: 91, CacheWriteTokens: 8000, Requests: 1,
	})
	require.NoError(t, err)
	require.True(t, want.Equal(asFiveMinute),
		"with no 1h line the 1h writes cost what 5m writes do, never zero")

	stored := stubs.resolutions[ticket.ExecutionID]
	require.True(t, stored.Money.RatedActual.Equal(want), "rated %s, want %s", stored.Money.RatedActual, want)
	require.True(t, stored.Money.CustomerCharge.Equal(want),
		"the charge %s is the rated figure: the ceiling was not exceeded", stored.Money.CustomerCharge)

	require.Equal(t, 1, stubs.usage)
	require.Equal(t, 8000, stubs.lastUsage.CacheWriteTokens)
	require.Equal(t, 6000, stubs.lastUsage.CacheWrite1hTokens)
}
