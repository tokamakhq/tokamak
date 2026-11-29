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

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
	"tokamak/core/internal/responses/usagecost"
)

// ── What `usage.cost` says, per admission kind (ADR-0002 AT-30, AT-4) ───────
//
// The gate is the ONE place that turns four tagged money fields into the single
// public figure, so the semantics are asserted here rather than five times over
// in the producers. Three answers, and the middle two are the ones a careless
// reading collapses:
//
//	CREDIT_AUTHORIZED, settled   → "final",      cost = customer_charge
//	CREDIT_AUTHORIZED, unsettled → "pending",    NO cost at all
//	SHADOW / FREE / bypassed     → "not_billed", cost = 0 + a rated estimate
//
// Collapsing the second into `cost: 0` tells a customer they were charged nothing
// for a generation the finalizer is about to settle. Collapsing the third into
// "final" tells an org that is not enrolled that it was billed — and AT-4 says it
// never will be.

func costDetails(t *testing.T, c usagecost.Cost) map[string]any {
	t.Helper()
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func statusOf(t *testing.T, c usagecost.Cost) string {
	t.Helper()
	out := costDetails(t, c)
	details, ok := out["cost_details"].(map[string]any)
	require.True(t, ok, "every reported cost carries its interpretation: %v", out)
	return details["billing_status"].(string)
}

// TestASettledCaptureReportsTheCustomerCharge is the ordinary billable answer.
//
// The assertion is that the reported figure equals the RESOLUTION's
// customer_charge and not its rated_actual — the two diverge whenever a capture is
// capped at the authorized ceiling (AT-28d), and publishing the larger one would
// show a customer a figure bigger than the one they were debited.
func TestASettledCaptureReportsTheCustomerCharge(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)
	ticket := admitAndDispatch(t, r, gate)

	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, billingcontract.ResolutionCapture, report.Resolution)
	require.Equal(t, "final", statusOf(t, report.Cost))

	stored := stubs.resolutions[ticket.ExecutionID]
	require.Equal(t, usagecost.Amount(stored.Money.CustomerCharge), report.Cost.Cost,
		"AT-30: usage.cost is the customer charge and nothing else")
	require.True(t, stored.Money.CustomerCharge.IsPositive(),
		"the fixture must actually charge something, or this test proves nothing")

	// And the estimate member is absent: on a billable generation the rated figure
	// is not the customer's business, because it is not what they paid.
	require.NotContains(t, string(mustJSON(t, report.Cost)), "estimated_cost")
}

// TestAFailedSettlementReportsPendingWithNoFigure is the second answer. The
// charge is genuinely undecided — the fenced finalizer will decide it — so the
// response says so instead of publishing a zero that is about to become false.
func TestAFailedSettlementReportsPendingWithNoFigure(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)
	ticket := admitAndDispatch(t, r, gate)

	// A finalizer takes the fence and records nothing: the AT-24 case where this
	// handler's evidence is lost and no resolution exists.
	fenceOut(t, r, &ticket, 99)

	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.Error(t, err, "an unrecorded settlement must be reported as one")
	require.False(t, report.Settled)
	require.Equal(t, "pending", statusOf(t, report.Cost))

	out := costDetails(t, report.Cost)
	require.NotContains(t, out, "cost",
		"an undecided charge publishes no figure; a zero here would be a lie the "+
			"finalizer is about to contradict")
}

// TestAShadowAttemptIsNotBilledAndCarriesItsRatedEstimate is the third answer,
// and the one the plan calls out by name: an unenrolled or SHADOW org gets the
// rated estimate under a distinguishing member.
//
// The charge is published as a real zero because it IS zero and AT-4 makes that
// permanent — no backfill, no repair command, no reconciliation converts a shadow
// attempt into a debit.
func TestAShadowAttemptIsNotBilledAndCarriesItsRatedEstimate(t *testing.T) {
	peer := newPeer()
	peer.mode = billingattempt.ModeEnforced
	r := buildRig(t, peer, billing.CeilingShadow)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)

	ticket, err := gate.Admit(c.Request.Context(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)
	require.False(t, ticket.Bypassed(), "a SHADOW org still opens an observation attempt")
	require.Equal(t, billingcontract.AdmissionShadow,
		ticket.Decision.Attempt.AdmissionKind)
	require.NoError(t, gate.Dispatch(c.Request.Context(), ticket,
		func(context.Context, uuid.UUID) error { return nil }))

	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, billingcontract.ResolutionShadowObservation, report.Resolution)
	require.Equal(t, "not_billed", statusOf(t, report.Cost))

	out := costDetails(t, report.Cost)
	require.Equal(t, float64(0), out["cost"], "the charge is zero, permanently (AT-4)")

	details := out["cost_details"].(map[string]any)
	require.Contains(t, details, "estimated_cost",
		"a shadow org's whole question is what this would have cost")
	require.Greater(t, details["estimated_cost"], float64(0))
}

// TestABypassedRequestReportsTheAnalyticsEstimate covers the fourth shape, which
// has no attempt at all: billing off process-wide, or an org billing reports as
// DISABLED.
//
// The figure must be the SAME one `token_usage.estimated_cost_usd` receives.
// Deriving the customer-facing number from a different calculation would make the
// response and the analytics row disagree about a request whose entire point is
// that neither is a charge.
func TestABypassedRequestReportsTheAnalyticsEstimate(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	stubs := newSettleStubs()
	gate := settlingGate(t, r, stubs)

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)

	ticket, err := gate.Admit(c.Request.Context(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)
	require.True(t, ticket.Bypassed())

	report, err := gate.Settle(context.Background(), ticket, settleOutcome())
	require.NoError(t, err)
	require.Equal(t, "not_billed", statusOf(t, report.Cost))
	require.Equal(t, float64(0), costDetails(t, report.Cost)["cost"])
}

// TestAnUnmeasuredBypassedRequestPublishesNoEstimate keeps "we never priced it"
// distinct from "it priced to nothing": a provider that reported no usage leaves
// this path nothing to estimate from, and the pre-billing recorder wrote no row
// for it either.
func TestAnUnmeasuredBypassedRequestPublishesNoEstimate(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	gate := settlingGate(t, r, newSettleStubs())

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)

	ticket, err := gate.Admit(c.Request.Context(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)

	obs := settleOutcome()
	obs.UsageKnown = false
	obs.PromptTokens, obs.CompletionTokens = 0, 0

	report, err := gate.Settle(context.Background(), ticket, obs)
	require.NoError(t, err)
	require.Equal(t, "not_billed", statusOf(t, report.Cost))
	require.NotContains(t, string(mustJSON(t, report.Cost)), "estimated_cost")
}

// TestTheGenerationIDIsPublishedOnAdmission is plan §4.6's "returned in response
// metadata", asserted at the seam every producer shares — including the two that
// have no body member to carry it (passthrough, the direct Anthropic stream).
func TestTheGenerationIDIsPublishedOnAdmission(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	gate := settlingGate(t, r, newSettleStubs())

	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}"))
	setPrincipal(c)

	ticket, err := gate.Admit(c.Request.Context(), c, chatRequest(paidModel)(c))
	require.NoError(t, err)

	require.Equal(t, ticket.ExecutionID.String(), ticket.GenerationID())
	require.Equal(t, ticket.GenerationID(), rec.Header().Get(creditgate.GenerationIDHeader),
		"the header is set before any byte of the body, so a stream carries it from "+
			"the first frame and a passthrough forward carries it at all")
}

// TestAZeroTicketPublishesNoGenerationID — a rendered all-zeroes uuid looks
// exactly like an id, and a client that stored one would query a generation that
// can never exist.
func TestAZeroTicketPublishesNoGenerationID(t *testing.T) {
	require.Empty(t, creditgate.Ticket{}.GenerationID())
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

// TestReservationSettledByBillingFollowsAdmission: a bypassed ticket has no attempt, so no settlement will ever
// finalize its usage-limit reservation and the producer must; an admitted one is
// settled — by the tail, by the response path, or by the fenced finalizer — and a
// producer that finalized it at the admission estimate first made the finalizer's
// figure unwritable (FinalizeReservationGroup touches only `reserved` rows).
func TestReservationSettledByBillingFollowsAdmission(t *testing.T) {
	require.False(t, creditgate.Ticket{}.ReservationSettledByBilling(),
		"a ticket with no attempt is bypassed; the producer owns its reservation")
	admitted := creditgate.Ticket{Decision: billingadmission.Decision{Attempt: &billingattempt.Attempt{}}}
	require.True(t, admitted.ReservationSettledByBilling(),
		"an admitted attempt's reservation is finalized by whichever settlement commits it")
	bypassed := creditgate.Ticket{Decision: billingadmission.Decision{Bypassed: true, Attempt: &billingattempt.Attempt{}}}
	require.False(t, bypassed.ReservationSettledByBilling(),
		"an explicitly bypassed decision is the producer's even with an attempt on it")
}
