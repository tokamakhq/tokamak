package billingadmission_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingroute"
)

func billingRouteChat() billingroute.Classification {
	return billingroute.MustLookup("POST", "/v1/chat/completions")
}

// TestAdmit_DisabledModeTouchesNothing is the safety property that lets all of
// C0 merge before the billing service exists.
//
// It is asserted as an EMPTY event log rather than as "no attempt row", because
// the guarantee needed is stronger than "no row": DISABLED must contact no peer,
// open no transaction, and reserve nothing, so a billing service that is not
// deployed cannot affect the request path at all.
func TestAdmit_DisabledModeTouchesNothing(t *testing.T) {
	h := newHarness(billingattempt.ModeDisabled)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.True(t, dec.Bypassed, "DISABLED must be distinguishable from 'billing said yes'")
	require.Nil(t, dec.Attempt)
	require.Empty(t, h.log.all(), "DISABLED mode must write nothing and contact nobody, got %v", h.log.all())
}

// TestAdmit_ShadowNeverAuthorizes covers plan §4.7 row 1 and AT-4: a shadow
// attempt is observed, never charged, and never even asks for a hold.
func TestAdmit_ShadowNeverAuthorizes(t *testing.T) {
	h := newHarness(billingattempt.ModeShadow)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.False(t, dec.Bypassed)
	require.NotNil(t, dec.Attempt)

	require.Equal(t, billingcontract.AdmissionShadow, dec.Attempt.AdmissionKind)
	require.Nil(t, dec.Attempt.ChargeEventID,
		"AT-3: charge_event_id is NULL unless CREDIT_AUTHORIZED")
	require.Nil(t, dec.Attempt.AuthorizedAmount,
		"a shadow attempt has no authorization, so it has no ceiling (AT-12)")
	require.Equal(t, billingcontract.AttemptAdmitted, dec.Attempt.State)

	for _, e := range h.log.all() {
		require.False(t, strings.HasPrefix(e, "billing:"),
			"a SHADOW admission must not reach the authorization endpoints (AT-22); log: %v", h.log.all())
	}
}

// TestAdmit_EnforcedHappyPath walks S1 through S4 and pins the ORDER of the
// steps as well as the frozen ceiling.
func TestAdmit_EnforcedHappyPath(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.NotNil(t, dec.Attempt)

	a := dec.Attempt
	require.Equal(t, billingcontract.AdmissionCreditAuthorized, a.AdmissionKind)
	require.NotNil(t, a.ChargeEventID)
	require.Equal(t, billingcontract.AttemptAdmitted, a.State)
	require.Equal(t, billingattempt.ModeEnforced, a.BillingMode)
	require.Equal(t, int64(7), a.ActivationEpoch, "the activation epoch is frozen on the row (AT-2)")

	require.NotNil(t, a.AuthorizedAmount)
	require.True(t, a.AuthorizedAmount.Equal(decimal.RequireFromString("5.000000000000")),
		"the ceiling every settlement is validated against (AT-20) is frozen on the row; got %s",
		a.AuthorizedAmount)

	// AT-6: the reservation and the insert are in ONE transaction, and it commits
	// before the authorize goes out (AT-31 forbids holding it across the call).
	events := h.log.all()
	require.Equal(t, []string{
		"tx:begin",
		`limits:reserve "grp-1"`,
		"attempt:insert LIMIT_RESERVED",
		"tx:commit",
		"billing:authorize ->ACTIVE 200 authorized",
		"attempt:ADMITTED",
	}, events)
}

// TestAdmit_NoLimitPolicyIsBornCREATED covers the other half of AT-6: both
// pre-admission resting states exist, and which one is committed depends on
// whether a usage-limit policy was in force.
func TestAdmit_NoLimitPolicyIsBornCREATED(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.limits.group = ""

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.Contains(t, h.log.all(), "attempt:insert CREATED")
	require.Nil(t, dec.Attempt.UsageLimitReservationGroupID)
}

// TestAdmit_RefusesAnUnusableGrant: the ceiling is
// validated on EVERY axis before it is frozen, not just for numeric equality.
//
// Every case below is one that costs money if it is accepted, and every one is
// compensated rather than merely refused — the hold this answer may have created
// has to be released, and the 503 has to be a 503 (AZ-31: a protocol violation is
// unavailability, never a statement about the customer's balance).
func TestAdmit_RefusesAnUnusableGrant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		granted  string
		currency string
		// wantDetail is the fragment that must reach the refusal, so a reader can
		// tell WHICH rule refused it rather than only that something did.
		wantDetail string
		why        string
	}{
		{
			name: "granted below the request", granted: "3.250000000000", currency: "USD",
			wantDetail: "partial authorization",
			why: "the ceiling no longer covers the route plan, so AT-28d caps the charge and " +
				"books the excess as platform loss on every such request",
		},
		{
			name: "granted above the request", granted: "7.000000000000", currency: "USD",
			wantDetail: "partial authorization",
			why: "more of the customer's credit is reserved than the request could consume, and " +
				"AT-36's exposure bound is inflated with it",
		},
		{
			name: "a zero ceiling", granted: "0", currency: "USD",
			wantDetail: "bounds nothing",
			why: "a zero ceiling can never lawfully capture, so whatever the provider costs " +
				"becomes platform loss (AZ-27, AT-28h). Numeric equality alone accepted it " +
				"whenever the request was zero too",
		},
		{
			name: "a negative ceiling", granted: "-1.000000000000", currency: "USD",
			wantDetail: "bounds nothing",
			why:        "a negative reservation is a sign error, not a credit",
		},
		{
			name: "a ceiling finer than the canonical scale", granted: "5.0000000000001", currency: "USD",
			wantDetail: "canonical scale",
			why: "numeric(24,12) on both sides cannot hold it, so core and billing would disagree " +
				"about the figure every settlement is validated against",
		},
		{
			name: "another currency", granted: "5.000000000000", currency: "EUR",
			wantDetail: "does not bound this request",
			why: "an amount without its own currency is not a money value: every comparison " +
				"against this ceiling would be arithmetic between two units",
		},
		{
			name: "no currency at all", granted: "5.000000000000", currency: "",
			wantDetail: "states no currency",
			why:        "a ceiling that cannot be checked cannot be relied on",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(billingattempt.ModeEnforced)
			h.billing.granted = decimal.RequireFromString(tc.granted)
			h.billing.currency = tc.currency

			dec, err := h.coord.Admit(context.Background(), h.admitRequest())
			require.NoError(t, err)
			require.False(t, dec.Proceed, "must not be dispatched against: %s", tc.why)
			require.Equal(t, 503, dec.Refusal.HTTPStatus,
				"a protocol violation is unavailability, not a statement about the balance (AZ-31)")
			require.Contains(t, dec.Refusal.Detail, tc.wantDetail, "why: %s", tc.why)

			// And the unusable hold is compensated, not left live.
			for _, st := range h.billing.state {
				require.Equal(t, billingcontract.AuthorizationCancelled, st,
					"the hold obtained under an unusable ceiling must be released")
			}
			for _, row := range h.repo.rows {
				require.Equal(t, billingcontract.AttemptCancelled, row.State)
			}
		})
	}
}

// TestAdmit_RefusesACeilingThatIsNotAUsableBound is the same validation applied
// to what core ASKS for, before the round trip.
//
// It matters because the grant must EQUAL the request: sending an unusable
// ceiling would produce a 503 whose reason named billing's answer rather than the
// request that was wrong, and it would obtain and then compensate a hold for
// nothing.
func TestAdmit_RefusesACeilingThatIsNotAUsableBound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		max        string
		wantDetail string
	}{
		{"zero bounds nothing", "0", "positive ceiling"},
		{"finer than the canonical scale", "5.0000000000001", "canonical scale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(billingattempt.ModeEnforced)
			req := h.admitRequest()
			req.MaxAmount = decimal.RequireFromString(tc.max)

			dec, err := h.coord.Admit(context.Background(), req)
			require.NoError(t, err)
			require.False(t, dec.Proceed)
			require.Equal(t, billingadmission.CodeNotSafelyBillable, dec.Refusal.Code,
				"the request shape is what is wrong, which is AZ-27's 422, not a 503")
			require.Contains(t, dec.Refusal.Detail, tc.wantDetail)
			require.Empty(t, h.repo.rows, "refused before any row (AZ-27's ordering)")
			require.Empty(t, h.billing.state, "and before any hold")
		})
	}
}

// TestAdmit_UnboundableIsRefusedBeforeAnyHold pins AZ-27's ORDERING, which is
// the part that matters: "MUST be refused 422 not_safely_billable at admission —
// before any hold, before any provider contact". A 422 raised after a hold
// existed would have reserved an amount nobody could justify.
func TestAdmit_UnboundableIsRefusedBeforeAnyHold(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	req := h.admitRequest()
	req.CostIsBoundable = false

	dec, err := h.coord.Admit(context.Background(), req)
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.NotNil(t, dec.Refusal)
	require.Equal(t, 422, dec.Refusal.HTTPStatus)
	require.Equal(t, billingadmission.CodeNotSafelyBillable, dec.Refusal.Code)
	require.Empty(t, h.log.all(),
		"a 422 must happen before the row, the reservation and any hold; got %v", h.log.all())
}

// TestAdmit_BillingUnavailableIs503AndCompensates is the distinction ADR-0001
// AZ-31 exists for. A generic error would surface as 402 "buy more credits" for
// a customer whose balance was never in question.
func TestAdmit_BillingUnavailableIs503AndCompensates(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.authorizeErr = fmt.Errorf("dial billing: %w", billingadmission.ErrBillingUnavailable)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.NotNil(t, dec.Refusal)
	require.Equal(t, 503, dec.Refusal.HTTPStatus, "unavailability is 503, never 402 (AZ-31)")
	require.Equal(t, billingadmission.CodeBillingUnavailable, dec.Refusal.Code)
	require.True(t, dec.Refusal.RetryAfter, "a 503 carries Retry-After (AZ-31)")

	// The compensation ran and the attempt is terminal.
	require.Contains(t, h.log.all(), `limits:cancel "grp-1"`)
	require.Contains(t, h.log.all(), "attempt:CANCELLED")
	require.Equal(t, []string{"grp-1"}, h.limits.cancelled)
}

// TestAdmit_LostAuthorizeResponseStillCancelsTheHold is crash point K2, and it
// is the reason the compensation Cancel is unconditional.
//
// The hold WAS created and only the response was lost. A reaper that skipped the
// Cancel because the row still said LIMIT_RESERVED would orphan exactly the
// holds that crashed mid-authorize — the ones most likely to exist.
func TestAdmit_LostAuthorizeResponseStillCancelsTheHold(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.authorizeErr = billingadmission.ErrBillingUnavailable
	h.billing.landsAnyway = true

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)

	// Exactly one authorization was created, and it is now CANCELLED rather than
	// left ACTIVE holding the customer's credit.
	require.Len(t, h.billing.state, 1)
	for id, st := range h.billing.state {
		require.Equal(t, billingcontract.AuthorizationCancelled, st,
			"the hold for %s must be cancelled, not left holding credit", id)
	}
	require.Contains(t, h.log.all(), "attempt:CANCELLED")
}

// TestAdmit_RefusalPassesItsCodeThroughUnchanged: a refusal is a DECISION, not a
// failure, and the differentiated code is the whole point of ADR-0001 §9. A
// coordinator that rewrote 402 as 503 (or the reverse) would break the plan's
// §4.7 truth table.
func TestAdmit_RefusalPassesItsCodeThroughUnchanged(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.refuse = &billingadmission.Refusal{
		HTTPStatus: 402,
		Code:       billingadmission.CodeInsufficientCredit,
		Detail:     "confirmed insufficient available credit",
	}

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 402, dec.Refusal.HTTPStatus)
	require.Equal(t, billingadmission.CodeInsufficientCredit, dec.Refusal.Code)
	require.Contains(t, h.log.all(), "attempt:CANCELLED")
}

// TestAdmit_LimitRefusalLeavesNoAttemptRow: the reservation is refused inside the
// opening transaction, so the transaction rolls back and no attempt survives. An
// attempt with no reservation and no admission would be a row the reaper has to
// compensate for a request that never ran.
func TestAdmit_LimitRefusalLeavesNoAttemptRow(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.limits.refuse = errors.New("usage limit exceeded for org policy 3")

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Nil(t, dec.Refusal, "a limit refusal is not a billing refusal")
	require.True(t, dec.LimitExceeded())
	require.Error(t, dec.Limit.Err)

	require.Equal(t, []string{"tx:begin", "limits:refused", "tx:rollback"}, h.log.all())
	require.Empty(t, h.repo.rows)
	require.Empty(t, h.billing.state, "no hold may be requested for a request that was never admitted")
}

// TestAdmit_ActivationFailuresFailClosed covers both halves of plan r4-1: an
// unresolvable activation state and an expired cache entry are each 503, and
// neither is allowed to become a silent DISABLED (which would un-bill an
// ENFORCED org) or a silent ENFORCED (which would 503 an unenrolled one).
func TestAdmit_ActivationFailuresFailClosed(t *testing.T) {
	t.Run("unresolvable", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		h.activation.err = errors.New("billing unreachable")

		dec, err := h.coord.Admit(context.Background(), h.admitRequest())
		require.NoError(t, err)
		require.False(t, dec.Proceed)
		require.False(t, dec.Bypassed, "an unresolvable state must NOT fall back to DISABLED")
		require.Equal(t, 503, dec.Refusal.HTTPStatus)
		require.Empty(t, h.log.all())
	})

	t.Run("expired cache entry", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		h.activation.act.ValidUntil = h.clock.Now().Add(-time.Second)

		dec, err := h.coord.Admit(context.Background(), h.admitRequest())
		require.NoError(t, err)
		require.False(t, dec.Proceed)
		require.Equal(t, 503, dec.Refusal.HTTPStatus)
		require.Contains(t, dec.Refusal.Detail, "valid_until")
	})

	t.Run("no valid_until at all", func(t *testing.T) {
		h := newHarness(billingattempt.ModeShadow)
		h.activation.act.ValidUntil = time.Time{}

		dec, err := h.coord.Admit(context.Background(), h.admitRequest())
		require.NoError(t, err)
		require.False(t, dec.Proceed,
			"a cache entry with no authority-issued expiry is what lets a partitioned replica "+
				"treat stale SHADOW as authoritative after a cutover (r4-1)")
	})
}

// TestAdmit_PausedClosedGrantsNoNewPaidAdmission covers the plan §4.7 rollback
// row: 503, because the customer's balance is not the reason.
func TestAdmit_PausedClosedGrantsNoNewPaidAdmission(t *testing.T) {
	h := newHarness(billingattempt.ModePausedClosed)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.Contains(t, dec.Refusal.Detail, "PAUSED_CLOSED")
	require.Empty(t, h.repo.rows, "a refused admission writes no attempt")
}

// TestAdmit_FreeModelWithoutAStatusLeaseIs503 pins AT-5. The tempting
// alternative — admit free models optimistically until the lease endpoint ships
// with B2 — is exactly the "optimistic free admission" AT-5 forbids: a frozen or
// in-debt org would keep serving free models on the strength of no information.
func TestAdmit_FreeModelWithoutAStatusLeaseIs503(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	req := h.admitRequest()
	req.FreeModel = true

	dec, err := h.coord.Admit(context.Background(), req)
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	// The harness's status source answers ErrNoStatusSource when no lease has been
	// scripted, which is what a build whose peer has no §10 surface reports. The
	// assertion is on the CODE and on the fact that nothing was authorized: the
	// wording of the detail is an operator-facing string, and pinning it would
	// make this test fail on a rephrasing rather than on a behaviour change.
	require.Equal(t, billingadmission.CodeBillingUnavailable, dec.Refusal.Code)
	require.Empty(t, h.billing.state)
	require.Empty(t, h.repo.rows, "a refused free admission writes no attempt either")
}

// TestCompensationFailureLeavesTheAttemptNonTerminal is the single most
// important negative test in this file.
//
// CANCELLED asserts "compensated; no provider work is attributed" (AT-8). If it
// were written while a hold might still be live, it would be a FALSE statement —
// and a terminal one, so the reaper would never look at the row again and the
// customer's credit would stay reserved forever.
func TestCompensationFailureLeavesTheAttemptNonTerminal(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.refuse = &billingadmission.Refusal{
		HTTPStatus: 402, Code: billingadmission.CodeInsufficientCredit,
	}
	h.billing.cancelErr = errors.New("billing unreachable during compensation")

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 402, dec.Refusal.HTTPStatus, "the client still gets its answer")

	require.Len(t, h.repo.rows, 1)
	for _, row := range h.repo.rows {
		require.NotEqual(t, billingcontract.AttemptCancelled, row.State,
			"CANCELLED must not be written while the hold may still be live")
		require.Equal(t, billingcontract.AttemptLimitReserved, row.State)
		require.Equal(t, 1, row.CompensationAttempts)
		require.NotNil(t, row.CompensationNextAt, "a failed compensation must be scheduled to retry")
		require.Contains(t, row.LastError, "cancel authorization")
	}
	require.NotContains(t, h.log.all(), "attempt:CANCELLED")
}

// TestCompensationFailureOnLimitsAlsoDefers covers the other compensating side.
// A released hold with a stuck reservation is still an incomplete compensation.
func TestCompensationFailureOnLimitsAlsoDefers(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.refuse = &billingadmission.Refusal{HTTPStatus: 402, Code: billingadmission.CodeInsufficientCredit}
	h.limits.cancelErr = errors.New("db down")

	_, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	for _, row := range h.repo.rows {
		require.NotEqual(t, billingcontract.AttemptCancelled, row.State)
		require.Contains(t, row.LastError, "cancel usage-limit reservation")
	}
}

// TestAdmit_AdmittedWriteFailureCompensates is crash point K3: the hold exists
// but the row does not know it. Non-contact is structurally proven (DISPATCHING
// was never reached), so cancelling is both safe and required.
func TestAdmit_AdmittedWriteFailureCompensates(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.repo.failApplyTo = billingcontract.AttemptAdmitted

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)

	for _, st := range h.billing.state {
		require.Equal(t, billingcontract.AuthorizationCancelled, st,
			"the hold must not be orphaned when the ADMITTED write fails")
	}
}

// TestAdmit_OpeningTransactionFailureLeavesNothing is crash point K0: the
// transaction never committed, so there is no row and no hold, and nothing to
// compensate.
func TestAdmit_OpeningTransactionFailureLeavesNothing(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.uow.failCommit = true

	_, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.Error(t, err, "an infrastructure failure is an error, not a refusal")
	require.Empty(t, h.billing.state)
}

// ── Reordering ──────────────────────────────────────────────────────────────

// TestReorder_CancelArrivingBeforeAuthorize is the message-reordering case the
// plan calls out explicitly ("the kill matrix explicitly includes authorize/cancel
// message reordering, not just crashes").
//
// A reaper's Cancel for a previous, timed-out attempt at the same charge event
// lands FIRST. ADR-0001 AZ-7 makes that create a terminal CANCELLED tombstone,
// and AZ-8 makes the later Authorize refuse over it — so the coordinator must not
// dispatch, and the client gets 503 (crash point K13). The alternative, a fresh
// hold over a compensated operation, is double-reserving a customer's credit.
//
// The outcome comes from billingcontract's own transition table, so this test
// proves the coordinator agrees with ADR-0001 rather than with the test author.
func TestReorder_CancelArrivingBeforeAuthorize(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	// The charge_event_id the coordinator is about to mint: the id source is
	// deterministic, and the first two ids are execution_id then charge_event_id.
	ids := &seqIDs{}
	_ = ids.NewUUID()
	chargeEventID := ids.NewUUID()

	// A late Cancel for that key arrives before anything else.
	require.NoError(t, h.billing.Cancel(context.Background(), billingadmission.CancelRequest{
		ChargeEventID: chargeEventID,
		Reason:        "reaper compensating a previous attempt",
	}))
	require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(chargeEventID))

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed, "AT-32 K13: core MUST NOT dispatch over a cancellation tombstone")
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(chargeEventID),
		"the tombstone must survive: a fresh ACTIVE hold here would double-reserve credit")

	for _, row := range h.repo.rows {
		require.Equal(t, billingcontract.AttemptCancelled, row.State)
	}
}

// TestReorder_DuplicateAuthorizeIsIdempotent: a retried Authorize over an
// existing ACTIVE hold returns the stored result rather than reserving twice.
func TestReorder_DuplicateAuthorizeIsIdempotent(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	chargeEventID := *dec.Attempt.ChargeEventID

	// The same operation again, as a transport retry would deliver it.
	res, err := h.billing.Authorize(context.Background(), billingadmission.AuthorizeRequest{
		ChargeEventID:    chargeEventID,
		BillingSubjectID: testSubject,
		MaxAmount:        decimal.RequireFromString("5"),
		Currency:         "USD",
		PricingVersion:   "pv-1",
	})
	require.NoError(t, err)
	require.True(t, res.Granted)
	require.Len(t, h.billing.state, 1, "a retry must not create a second authorization")
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID))
}

// TestReorder_StrandThenCancelIsRefused pins ADR-0001's answer for a Cancel
// arriving after the hold was stranded: 409 stranded_requires_resolution. A
// STRANDED hold is post-contact, and cancelling it would assert non-contact
// nobody established.
func TestReorder_StrandThenCancelIsRefused(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	id := *dec.Attempt.ChargeEventID

	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))
	require.NoError(t, h.coord.StrandAfterDispatch(context.Background(), dec.Attempt, "provider timeout"))
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(id))

	out, ok := billingcontract.TransitionAuthorization(
		billingcontract.AuthorizationStranded, billingcontract.OpCancel, billingcontract.PayloadNA)
	require.True(t, ok)
	require.Equal(t, 409, out.HTTPStatus)
	require.Equal(t, billingcontract.CodeStrandedNeedsResolution, out.Code)
	require.Equal(t, billingcontract.AuthorizationStranded, out.Next,
		"a refused Cancel must not mutate the state")
}

// ── Dispatch ordering ───────────────────────────────────────────────────────

// TestDispatch_CommitsDispatchingBeforeTheProviderCall is AT-7, asserted as an
// ordering rather than as a pair of facts.
//
// This transaction buys nothing except the ability to distinguish NEVER
// CONTACTED from UNKNOWN. Issuing the call first and recording afterwards makes
// every crash in the window look like a pre-contact crash, and therefore
// releasable, which is the leak the state exists to prevent.
func TestDispatch_CommitsDispatchingBeforeTheProviderCall(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)

	err = h.coord.Dispatch(context.Background(), dec, testPlan(), func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
		h.log.add("provider:call")
		return billingadmission.ProviderContact{
			ProviderKey: "anthropic",
			RequestID:   ptr("req_abc"),
		}, nil
	})
	require.NoError(t, err)

	dispatching := h.log.indexOf("attempt:DISPATCHING")
	call := h.log.indexOf("provider:call")
	accepted := h.log.indexOf("attempt:PROVIDER_ACCEPTED")
	require.NotEqual(t, -1, dispatching)
	require.NotEqual(t, -1, call)
	require.Less(t, dispatching, call,
		"DISPATCHING must be committed BEFORE the outbound call (AT-7); log: %v", h.log.all())
	require.Less(t, call, accepted)

	// AT-9: stale_after derives from the enforced maximum duration PLUS the skew
	// allowance, and must not be shorter.
	require.NotNil(t, dec.Attempt.StaleAfter)
	require.Equal(t, h.clock.Now().Add(2*time.Minute+30*time.Second), *dec.Attempt.StaleAfter)
	// AT-34: the evidence window starts at the transition into DISPATCHING.
	require.NotNil(t, dec.Attempt.EvidenceWindowUntil)
	require.Equal(t, h.clock.Now().Add(time.Hour), *dec.Attempt.EvidenceWindowUntil)
}

// TestDispatch_CommitsTheProviderChildBeforeTheCall is AT-7's argument applied
// one level down, and the ordering is the assertion.
//
// The child used to be written only AFTER the provider replied. A crash in that
// window left core knowing the attempt was dispatched and holding no record of
// which provider was contacted or under what request identity — so the finalizer
// had something it must resolve and nothing to query with (AT-26).
func TestDispatch_CommitsTheProviderChildBeforeTheCall(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())

	var childAtCallTime []billingattempt.ProviderAttempt
	var keyAtCallTime billingadmission.ProviderRequestKey
	require.NoError(t, h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(ctx context.Context, key billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			// Read the children from INSIDE the call: this is the crash window.
			childAtCallTime, _ = h.repo.ListProviders(ctx, dec.Attempt.ExecutionID)
			keyAtCallTime = key
			h.log.add("provider:call")
			return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
		}))

	require.Len(t, childAtCallTime, 1,
		"the child must be durable BEFORE the provider is called, or a crash here leaves the "+
			"finalizer an attempt it must resolve and no handle to query")
	require.Equal(t, billingattempt.ProviderDispatching, childAtCallTime[0].State)
	require.NotNil(t, childAtCallTime[0].RequestKey,
		"core mints the request key before the call, as AZ-6 does for charge_event_id")
	require.Equal(t, *childAtCallTime[0].RequestKey, keyAtCallTime.Key,
		"the key handed to the caller is the one committed, so a crash-retry presents the same "+
			"value and a provider honouring request idempotency cannot bill twice")
	require.False(t, childAtCallTime[0].Billable,
		"a DISPATCHING child has no evidence yet, so it cannot be billable (AT-39)")

	// After acceptance the same child is ANNOTATED, not duplicated.
	kids, err := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1, "acceptance annotates the existing child; it does not append a second")
	require.Equal(t, billingattempt.ProviderAccepted, kids[0].State)
	require.Equal(t, "req_1", *kids[0].ProviderRequestID)
	require.Equal(t, "pv-1", kids[0].PricingVersion,
		"a child inherits the attempt's version when it declares none")
	require.Equal(t, billingcontract.EvidenceUnspecified, kids[0].EvidenceKind,
		"acceptance is not a usage report; claiming an evidence kind here would let a settlement "+
			"rest on a figure nobody has (AT-28l)")

	// A fallback APPENDS a child and does not mint a new execution_id (AT-13). It
	// has to SAY it is a fallback: the default is "retry", because minting a fresh
	// key while an interaction is outstanding is the one of the two mistakes that
	// costs the customer money.
	key2, err := h.coord.OpenProviderCall(context.Background(), dec.Attempt,
		billingadmission.ProviderPlan{ProviderKey: "openai", Fallback: true})
	require.NoError(t, err)
	require.Equal(t, 1, key2.ChildSeq)
	require.NoError(t, h.coord.MarkProviderAccepted(context.Background(), dec.Attempt, key2,
		billingadmission.ProviderContact{RequestID: ptr("req_2")}))

	kids, err = h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 2)
	require.Equal(t, "openai", kids[1].ProviderKey)
	require.NotEqual(t, *kids[0].RequestKey, *kids[1].RequestKey,
		"each provider interaction gets its own key, or two would be one interaction recorded twice")
	require.Len(t, h.repo.rows, 1, "a fallback must not create a second attempt")
}

// TestDispatch_MarksAFailedChildRatherThanDeletingIt. AT-14 makes a failed
// provider's cost platform loss rather than nothing, so the record is the
// evidence of what the platform absorbed — and it leaves the finalizer able to
// tell "tried and failed" from "never tried".
func TestDispatch_MarksAFailedChildRatherThanDeletingIt(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())

	callErr := errors.New("connection reset by peer")
	err := h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{}, callErr
		})
	require.ErrorIs(t, err, callErr)

	kids, listErr := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, listErr)
	require.Len(t, kids, 1, "the child survives a failed call: it is evidence, not litter")
	require.Equal(t, billingattempt.ProviderFailed, kids[0].State)
	require.NotEmpty(t, kids[0].Outcome, "the reason is recorded")
}

// TestDispatch_OnlyTheCallerThatAppliedDispatchingCallsTheProvider is a regression
// test for double dispatch.
//
// Everywhere else an already-at-target transition is idempotent success, which is
// what makes crashed steps retryable. DISPATCHING is the exception, because the
// action it authorises is not idempotent: two callers both told "already
// dispatching, carry on" both issue the outbound call, and one authorization then
// covers two provider interactions the customer is charged for once.
func TestDispatch_OnlyTheCallerThatAppliedDispatchingCallsTheProvider(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())

	// The winner.
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))

	// A second caller holding its own copy that still says ADMITTED.
	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted
	loserDec := dec
	loserDec.Attempt = &stale

	called := false
	err := h.coord.Dispatch(context.Background(), loserDec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			called = true
			return billingadmission.ProviderContact{}, nil
		})
	require.ErrorIs(t, err, billingadmission.ErrAlreadyDispatching)
	require.False(t, called,
		"the loser must not call the provider: one authorization would then cover two provider "+
			"interactions the customer is charged for once")

	// And the loser must NOT compensate — the winner is mid-flight, so cancelling
	// its hold is exactly the revenue loss the claim exists to prevent.
	require.Equal(t, billingcontract.AuthorizationActive,
		h.billing.stateOf(*dec.Attempt.ChargeEventID),
		"the winner's hold must survive the loser's refusal")
}

// TestDispatch_ARetryResumesTheCommittedRequestKey is the case that costs the customer money.
//
// OpenProviderCall used to decide "is this the first call?" from the caller's
// in-memory state and mint a new child and a NEW request key whenever that state
// was not ADMITTED. So a crash-retry from durable DISPATCHING called the provider
// under a fresh identity — and the key exists precisely so a provider that
// honours request idempotency cannot bill the generation twice (the AZ-6 argument
// applied to the provider). It also recorded two children for one interaction,
// which a settlement summing them would double-count.
func TestDispatch_ARetryResumesTheCommittedRequestKey(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec := h.admit(t)

	// The first caller opens the call and then dies: DISPATCHING is durable, the
	// child is durable, and nothing resolved it.
	first, err := h.coord.OpenProviderCall(context.Background(), dec.Attempt, testPlan())
	require.NoError(t, err)
	require.Equal(t, billingcontract.AttemptDispatching,
		h.repo.rows[dec.Attempt.ExecutionID].State)

	// Past the AT-9 bound no caller can still be waiting on that call, so a retry
	// may take it over. The clock is what says so — a crash is only
	// distinguishable from a live request by elapsed time.
	h.clock.advance(3 * time.Minute)

	var keyAtCallTime billingadmission.ProviderRequestKey
	require.NoError(t, h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(_ context.Context, key billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			keyAtCallTime = key
			return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
		}))

	require.Equal(t, first.Key, keyAtCallTime.Key,
		"a retry MUST present the key that was committed before the first call, or a provider "+
			"honouring request idempotency bills the generation twice")
	require.Equal(t, first.ChildSeq, keyAtCallTime.ChildSeq)

	kids, err := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1,
		"and it must resume the existing child rather than record a second interaction, which a "+
			"settlement summing the children would double-count")
	require.Equal(t, billingattempt.ProviderAccepted, kids[0].State)
	require.Equal(t, first.Key, *kids[0].RequestKey)
}

// TestDispatch_TwoStaleRetriersRaceAndOnlyOneResumes covers two stale retriers racing: only one resumes.
//
// Resuming past the lease was still a READ-THEN-ACT: the caller compared the
// child's age, decided it was stale, and returned its committed key. Two retriers
// arriving after the bound therefore both decided they had won, and the schema's
// unique index cannot stop them because NEITHER APPENDS ANYTHING.
//
// Two consequences, and the second is the one that surprises:
//
//   - at a provider that does not honour request idempotency that is two real
//     generations billed against one credit authorization; and
//   - both then annotate the same child. RecordProviderOutcome requires it to
//     still be DISPATCHING, so the loser's write matches zero rows, Dispatch reads
//     that as "could not record PROVIDER_ACCEPTED" and STRANDS an attempt whose
//     provider answered — turning a successful request into an UNCERTAIN row
//     holding a customer's credit.
//
// The interleaving is FORCED with a barrier: both retriers are held at the claim
// itself, so they race the write rather than the read before it. That is the only
// arrangement in which a read-then-act implementation reliably loses.
func TestDispatch_TwoStaleRetriersRaceAndOnlyOneResumes(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec := h.admit(t)

	// The first caller opens the call and dies without resolving it.
	opened, err := h.coord.OpenProviderCall(context.Background(), dec.Attempt, testPlan())
	require.NoError(t, err)

	// Past the lease, so no caller can still be waiting on it and BOTH retriers are
	// entitled to try.
	h.clock.advance(3 * time.Minute)

	const retriers = 2
	var barrier sync.WaitGroup
	barrier.Add(retriers)
	h.repo.beforeClaimProviderCall = func() {
		barrier.Done()
		barrier.Wait() // both are here; now race the claim
	}

	var (
		providerCalls atomic.Int64
		mu            sync.Mutex
		keys          []billingadmission.ProviderRequestKey
		errs          = make([]error, retriers)
		wg            sync.WaitGroup
	)
	for i := 0; i < retriers; i++ {
		// Each retrier holds its OWN copy, as two handlers holding two Decisions
		// would: the coordinator mutates the *Attempt it is given.
		own := *dec.Attempt
		ownDec := dec
		ownDec.Attempt = &own

		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = h.coord.Dispatch(context.Background(), ownDec, testPlan(),
				func(_ context.Context, key billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
					providerCalls.Add(1)
					mu.Lock()
					keys = append(keys, key)
					mu.Unlock()
					return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
				})
		}(i)
	}
	wg.Wait()

	won, lost := 0, 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		lost++
		require.ErrorIs(t, err, billingadmission.ErrProviderCallInFlight,
			"the loser must be told the call is not its to issue, and it must be able to tell "+
				"that from a write failure: got %v", err)
	}
	require.Equal(t, 1, won, "exactly one retrier may resume the call")
	require.Equal(t, 1, lost)

	require.Equal(t, int64(1), providerCalls.Load(),
		"THE ASSERTION THAT MATTERS: one interaction, one outbound call. Two would be two "+
			"generations at any provider without request idempotency, billed against one hold")
	require.Len(t, keys, 1)
	require.Equal(t, opened.Key, keys[0].Key,
		"and the winner presents the key committed before the FIRST call, so a provider that "+
			"honours request idempotency cannot bill the generation twice")

	// The attempt must be PROVIDER_ACCEPTED, not UNCERTAIN. A losing retrier that
	// had also called the provider would have raced the annotation and stranded a
	// request that succeeded.
	require.Equal(t, billingcontract.AttemptProviderAccepted,
		h.repo.rows[dec.Attempt.ExecutionID].State,
		"a successful request must not be stranded by a duplicate retrier's failed annotation")

	kids, listErr := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, listErr)
	require.Len(t, kids, 1, "still one interaction, one child")
	require.Equal(t, billingattempt.ProviderAccepted, kids[0].State)

	// The winner refreshed the lease, which is what refused the loser and what
	// refuses the next retrier for another full bound.
	require.NotNil(t, kids[0].CallLeaseUntil)
	require.True(t, kids[0].CallLeaseUntil.After(h.clock.Now()),
		"the takeover must refresh the lease, or the call is immediately takeable again and "+
			"the exclusion means nothing")
	require.NotNil(t, kids[0].CallOwner)
}

// TestDispatch_ADuplicateWhileTheCallIsLiveIsRefused is the other half of the
// same discriminator.
//
// Resuming is right for a retry and wrong for a duplicate: two callers issuing
// the same request concurrently is two real generations at any provider that does
// not honour request idempotency, and the customer is charged for one. Inside the
// AT-9 bound a caller may still be waiting, so the winner keeps the call.
func TestDispatch_ADuplicateWhileTheCallIsLiveIsRefused(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec := h.admit(t)

	first, err := h.coord.OpenProviderCall(context.Background(), dec.Attempt, testPlan())
	require.NoError(t, err)

	called := false
	err = h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			called = true
			return billingadmission.ProviderContact{}, nil
		})
	require.ErrorIs(t, err, billingadmission.ErrProviderCallInFlight)
	require.False(t, called, "only the caller that opened the call may issue it")

	kids, listErr := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, listErr)
	require.Len(t, kids, 1, "no second identity may be minted for one interaction")
	require.Equal(t, first.Key, *kids[0].RequestKey)

	// And the refusal must NOT compensate: the winner's call is in flight, so
	// cancelling its hold is the revenue loss the refusal exists to prevent.
	require.Equal(t, billingcontract.AuthorizationActive,
		h.billing.stateOf(*dec.Attempt.ChargeEventID))
}

// TestOpenProviderCall_RefusesEveryStateThatOwesNoProviderCall is the durable
// parent-state gate.
//
// AppendProvider locked the parent and never looked at it, so a handler holding a
// stale ADMITTED copy could open a fresh provider call against an attempt that
// was UNCERTAIN (a hold the finalizer is resolving from the evidence it has
// already read), SETTLING (owned by a fence holder) or terminal (its single
// financial statement written). The state is read from the ROW, not from the
// caller's copy, because the caller's copy is exactly what is wrong in each case.
func TestOpenProviderCall_RefusesEveryStateThatOwesNoProviderCall(t *testing.T) {
	for _, state := range []billingcontract.AttemptState{
		billingcontract.AttemptUncertain,
		billingcontract.AttemptSettling,
		billingcontract.AttemptSettled,
		billingcontract.AttemptCancelled,
		billingcontract.AttemptLimitReserved,
	} {
		t.Run(string(state), func(t *testing.T) {
			h := newHarness(billingattempt.ModeEnforced)
			dec := h.admit(t)
			h.repo.forceState(dec.Attempt.ExecutionID, state)

			// The caller's copy still says ADMITTED, which is the whole hazard.
			stale := *dec.Attempt
			stale.State = billingcontract.AttemptAdmitted

			_, err := h.coord.OpenProviderCall(context.Background(), &stale, testPlan())
			require.ErrorIs(t, err, billingadmission.ErrProviderCallNotOpenable)
			require.Contains(t, err.Error(), string(state))

			kids, listErr := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
			require.NoError(t, listErr)
			require.Empty(t, kids, "no child may be recorded for a call that may not be made")
		})
	}
}

// TestOpenProviderCall_FallbackMustBeDeclaredAndEarned covers the four fallback
// rules together, because they are one rule seen from four sides: a second child
// is only lawful when a first interaction FINISHED.
func TestOpenProviderCall_FallbackMustBeDeclaredAndEarned(t *testing.T) {
	ctx := context.Background()

	t.Run("a resolved interaction refuses an undeclared second call", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		require.NoError(t, h.coord.Dispatch(ctx, dec, testPlan(),
			func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
				return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
			}))

		_, err := h.coord.OpenProviderCall(ctx, dec.Attempt, testPlan())
		require.ErrorIs(t, err, billingadmission.ErrProviderCallResolved,
			"a further call needs a NEW key, so it must declare itself a fallback rather than "+
				"silently become one")
	})

	t.Run("a fallback while the call is in flight is refused", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		_, err := h.coord.OpenProviderCall(ctx, dec.Attempt, testPlan())
		require.NoError(t, err)

		_, err = h.coord.OpenProviderCall(ctx, dec.Attempt,
			billingadmission.ProviderPlan{ProviderKey: "openai", Fallback: true})
		require.ErrorIs(t, err, billingadmission.ErrProviderCallInFlight,
			"a fallback SUCCEEDS a finished interaction; alongside an unfinished one it is a "+
				"second simultaneous call under one authorization")
	})

	t.Run("a fallback with nothing to fall back from is refused", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)

		_, err := h.coord.OpenProviderCall(ctx, dec.Attempt,
			billingadmission.ProviderPlan{ProviderKey: "openai", Fallback: true})
		require.ErrorIs(t, err, billingadmission.ErrProviderCallNotOpenable)
		require.Equal(t, billingcontract.AttemptAdmitted,
			h.repo.rows[dec.Attempt.ExecutionID].State,
			"and it must not have moved the attempt: a fallback that skipped the DISPATCHING "+
				"transition would issue the call with no durable record that it was issued")
	})

	t.Run("a resume that names a different provider is refused", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		first, err := h.coord.OpenProviderCall(ctx, dec.Attempt, testPlan())
		require.NoError(t, err)
		h.clock.advance(3 * time.Minute) // past the resume bound

		_, err = h.coord.OpenProviderCall(ctx, dec.Attempt,
			billingadmission.ProviderPlan{ProviderKey: "openai"})
		require.ErrorIs(t, err, billingadmission.ErrProviderCallInFlight,
			"resuming would hand the caller a key committed for anthropic, and the annotation "+
				"afterwards would file openai's request id against anthropic's evidence")

		kids, listErr := h.repo.ListProviders(ctx, dec.Attempt.ExecutionID)
		require.NoError(t, listErr)
		require.Len(t, kids, 1)
		require.Equal(t, first.Key, *kids[0].RequestKey)
	})
}

// TestOpenProviderCall_ADispatchingAttemptWithNoChildBelongsToItsWinner closes
// the gap between the two S5 entry points.
//
// MarkDispatching moves the attempt without opening a call, so DISPATCHING alone
// does not mean a provider was contacted. A second caller must not read that as
// "nothing in flight, I may open the first call": the winner of the transition is
// the one entitled to issue it, which is the entire point of making DISPATCHING
// winner-only.
func TestOpenProviderCall_ADispatchingAttemptWithNoChildBelongsToItsWinner(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec := h.admit(t)
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))

	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted
	_, err := h.coord.OpenProviderCall(context.Background(), &stale, testPlan())
	require.ErrorIs(t, err, billingadmission.ErrAlreadyDispatching)

	kids, listErr := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, listErr)
	require.Empty(t, kids)
}

// TestDispatch_ProviderFailureStrandsAndNeverCancels is AT-8.
//
// A client-side error proves this process saw no response; it does not prove no
// byte reached the provider. TLS-established-then-reset,
// balancer-accepted-then-dropped and read-timeout-after-write are
// indistinguishable from here, so the hold stays.
func TestDispatch_ProviderFailureStrandsAndNeverCancels(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())
	id := *dec.Attempt.ChargeEventID

	callErr := errors.New("connection reset by peer")
	err := h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{}, callErr
		})
	require.ErrorIs(t, err, callErr, "the caller must see the provider's own error")

	require.Equal(t, billingcontract.AttemptUncertain, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(id),
		"the hold is RETAINED: STRANDED is ACTIVE with an alarm attached (AZ-1)")
	for _, e := range h.log.all() {
		require.NotContains(t, e, "billing:cancel",
			"AT-8: there is no cancellation path past DISPATCHING; log: %v", h.log.all())
	}
}

// TestDispatch_MarkDispatchingFailureDoesNotCallTheProvider: if the durable
// record cannot be written, proceeding anyway is precisely the leak AT-7
// prevents. The attempt is still pre-contact, so it compensates.
func TestDispatch_MarkDispatchingFailureDoesNotCallTheProvider(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())
	h.repo.failApplyTo = billingcontract.AttemptDispatching

	called := false
	err := h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			called = true
			return billingadmission.ProviderContact{ProviderKey: "x"}, nil
		})
	require.Error(t, err)
	require.False(t, called, "the provider must not be contacted without a durable DISPATCHING record")
	require.Equal(t, billingcontract.AttemptCancelled, h.repo.rows[dec.Attempt.ExecutionID].State)
}

// TestAbandonBeforeDispatch_RefusesPastTheDispatchBoundary: AT-8 has no
// post-dispatch cancellation path at all, so a caller that asks for one is
// refused rather than served.
func TestAbandonBeforeDispatch_RefusesPastTheDispatchBoundary(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))

	err := h.coord.AbandonBeforeDispatch(context.Background(), dec.Attempt, dec.Limit, "late policy rejection")
	require.Error(t, err)
	require.Contains(t, err.Error(), "AT-8")
	require.Equal(t, billingcontract.AttemptDispatching, h.repo.rows[dec.Attempt.ExecutionID].State)
}

// TestAbandonBeforeDispatch_CompensatesALocalRejection is the K12 local-
// post-authorize case: the handler decided not to dispatch after obtaining a
// hold.
func TestAbandonBeforeDispatch_CompensatesALocalRejection(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, _ := h.coord.Admit(context.Background(), h.admitRequest())
	id := *dec.Attempt.ChargeEventID

	require.NoError(t, h.coord.AbandonBeforeDispatch(context.Background(), dec.Attempt, dec.Limit, "model deny-list"))
	require.Equal(t, billingcontract.AttemptCancelled, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(id))
	require.Equal(t, []string{"grp-1"}, h.limits.cancelled)
}

// TestCompensationRefusesToReleaseALiveHoldPastDispatch is the money-leak test,
// and the specific interleaving matters — a nearby one passes for the wrong
// reason.
//
// The caller's *Attempt is a VALUE the coordinator handed back at admission time,
// and its in-memory State can be STALE. The compensation entry points guard on
// ProviderContactPossible(), which they evaluate against that copy: a stale
// ADMITTED reads as "pre-dispatch, safe to cancel" even when the row is durably
// DISPATCHING and the provider call is in flight.
//
// At that moment the authorization is ACTIVE, and ADR-0001's table says
// ACTIVE + Cancel -> CANCELLED, 200. So billing RELEASES the hold, for a request
// it has no way to know core already dispatched. That is the leak AT-8 removes
// the DISPATCHING->CANCELLED edge to prevent, arriving through a stale pointer
// instead of a state machine edge.
//
// Note what does NOT catch this: a variant where the row has already been
// STRANDED passes with or without the fix, because ADR-0001 answers
// STRANDED + Cancel with 409 stranded_requires_resolution and leaves the state
// alone. Relying on that would be relying on the PEER to refuse an operation core
// should never have sent — and the peer is a different codebase (B2).
func TestCompensationRefusesToReleaseALiveHoldPastDispatch(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	chargeEventID := *dec.Attempt.ChargeEventID

	// Commit DISPATCHING, as AT-7 requires before the outbound call. The hold is
	// ACTIVE and the provider call is notionally in flight.
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))
	require.Equal(t, billingcontract.AttemptDispatching, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID),
		"the hold is live, which is what makes a Cancel here actually release money")

	// A stale copy still claiming ADMITTED — what a handler holding the original
	// Decision has after another path moved the row.
	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted

	err = h.coord.AbandonBeforeDispatch(context.Background(), &stale, dec.Limit, "late policy rejection")
	require.Error(t, err, "compensation must refuse an attempt that is durably past DISPATCHING")
	require.Contains(t, err.Error(), "AT-8")

	// THE ASSERTION THAT MATTERS.
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID),
		"the hold must still be ACTIVE: releasing it would give away a request the provider "+
			"may be serving right now, and the later settlement would land on a released "+
			"authorization (ADR-0001 §11 platform-loss page)")
	require.Equal(t, billingcontract.AttemptDispatching, h.repo.rows[dec.Attempt.ExecutionID].State,
		"and the row must be left for the staleness sweeper to strand")
	for _, e := range h.log.all() {
		require.NotContains(t, e, "billing:cancel",
			"no Cancel may be sent at all; log: %v", h.log.all())
	}
}

// TestCompensationRefusesToReleaseAStrandedHold is the same guard one state
// later. It would pass without the guard too — the contract refuses
// STRANDED + Cancel — so it is here to pin that core does not even ATTEMPT the
// call, rather than to prove the hold survives.
func TestCompensationRefusesToReleaseAStrandedHold(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID

	callErr := errors.New("connection reset by peer")
	_ = h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{}, callErr
		})
	require.Equal(t, billingcontract.AttemptUncertain, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(chargeEventID))

	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted
	err = h.coord.AbandonBeforeDispatch(context.Background(), &stale, dec.Limit, "retry loop")
	require.Error(t, err)

	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(chargeEventID),
		"the hold stays retained for a single evidence-based resolution (AT-34)")
	for _, e := range h.log.all() {
		require.NotContains(t, e, "billing:cancel",
			"core must not send a Cancel it knows is unlawful, even though the peer would refuse it")
	}
}

// TestCompensationNeverCancelsWithoutItsClaim covers the two answers only a
// DISAGREEING repository can give.
//
// Neither is reachable through a correct implementation — the claim's predicate is
// exactly the pre-dispatch set — and that is precisely why they are worth pinning.
// The cancels below them are irreversible, so "the claim was refused but the row
// looks claimable" and "no claim, no row, no error" must both stop the
// compensation rather than being read as permission to continue. A nil row is also
// the shape that would panic rather than refuse.
func TestCompensationNeverCancelsWithoutItsClaim(t *testing.T) {
	t.Run("a refusal on a row the predicate should have granted", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		h.repo.claimOneOverride = func(row *billingattempt.Attempt) (*billingattempt.Attempt, bool, error) {
			return row, false, nil // ADMITTED, yet refused
		}

		err := h.coord.AbandonBeforeDispatch(context.Background(), dec.Attempt, dec.Limit, "policy rejection")
		require.Error(t, err)
		require.Contains(t, err.Error(), "without a claim")
		require.Equal(t, billingcontract.AuthorizationActive,
			h.billing.stateOf(*dec.Attempt.ChargeEventID),
			"no hold may be released without the claim that makes releasing it safe")
		require.Empty(t, h.limits.cancelled)
	})

	t.Run("no claim, no row and no error", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		h.repo.claimOneOverride = func(*billingattempt.Attempt) (*billingattempt.Attempt, bool, error) {
			return nil, false, nil
		}

		err := h.coord.AbandonBeforeDispatch(context.Background(), dec.Attempt, dec.Limit, "policy rejection")
		require.Error(t, err, "an answer that says nothing is not a state to compensate from")
		require.Contains(t, err.Error(), "no state to decide from")
		require.Equal(t, billingcontract.AuthorizationActive,
			h.billing.stateOf(*dec.Attempt.ChargeEventID))
		require.NotEqual(t, billingcontract.AttemptCancelled,
			h.repo.rows[dec.Attempt.ExecutionID].State)
	})
}

// TestAbandonVersusDispatchRace: the compensation
// claim now precedes EVERY external cancellation, not just the reaper's.
//
// AbandonBeforeDispatch read the state and then called billing, so a dispatcher
// could win ADMITTED -> DISPATCHING in between:
//
//	abandon:    reads ADMITTED
//	abandon:    Cancel -> the customer's hold is RELEASED
//	dispatcher: wins ADMITTED -> DISPATCHING
//	dispatcher: calls the provider          <-- served with nothing reserved
//	abandon:    CANCELLED matches zero rows and gives up
//
// No ordering of the compensator's own steps fixes it, because releasing last
// would write CANCELLED while the hold was live — a false terminal statement
// under AT-8. Only a claim committed before anything external does.
//
// Both orderings are FORCED rather than hoped for, and each one blocks the loser
// at the exact instant that used to be unprotected.
func TestAbandonVersusDispatchRace(t *testing.T) {
	t.Run("the claim lands first: the dispatcher is refused", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		chargeEventID := *dec.Attempt.ChargeEventID

		// The dispatcher runs at the instant the compensation is about to release the
		// hold: the claim is committed, nothing external has happened yet.
		claimCommitted := make(chan struct{})
		dispatcherDone := make(chan struct{})
		var dispatchErr error
		providerCalled := false

		// A handler holding the original Decision. Nothing in its own copy says
		// anything is wrong. The copy is made BEFORE the goroutine starts because the
		// coordinator mutates the *Attempt it is given — two concurrent callers each
		// hold their own, exactly as two handlers holding two Decisions would.
		stale := *dec.Attempt
		stale.State = billingcontract.AttemptAdmitted
		staleDec := dec
		staleDec.Attempt = &stale

		// The hook is deliberately NOT reentrant: if the dispatcher ever starts
		// compensating an attempt the claim-holder owns, this panics on the second
		// Cancel rather than quietly passing.
		h.billing.beforeCancel = func() {
			close(claimCommitted)
			<-dispatcherDone // hold the compensator here until the dispatcher has tried
		}

		go func() {
			defer close(dispatcherDone)
			<-claimCommitted
			dispatchErr = h.coord.Dispatch(context.Background(), staleDec, testPlan(),
				func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
					providerCalled = true
					return billingadmission.ProviderContact{}, nil
				})
		}()

		require.NoError(t, h.coord.AbandonBeforeDispatch(context.Background(),
			dec.Attempt, dec.Limit, "late policy rejection"))

		require.Error(t, dispatchErr)
		require.ErrorIs(t, dispatchErr, billingattempt.ErrStateConflict)
		require.Contains(t, dispatchErr.Error(), "claimed for compensation")
		require.False(t, providerCalled,
			"THE ASSERTION THAT MATTERS: the provider must not be served a request whose hold "+
				"this compensation has already decided to release")
		require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(chargeEventID))
		require.Equal(t, billingcontract.AttemptCancelled, h.repo.rows[dec.Attempt.ExecutionID].State)
	})

	t.Run("the dispatch lands first: the compensation is refused", func(t *testing.T) {
		h := newHarness(billingattempt.ModeEnforced)
		dec := h.admit(t)
		chargeEventID := *dec.Attempt.ChargeEventID

		dispatched := make(chan struct{})
		providerCalled := false
		var dispatchErr error

		// The compensator's own copy, made before the goroutine starts: the
		// coordinator mutates the *Attempt it is given, so the two callers must not
		// share one — as two handlers holding two Decisions would not.
		stale := *dec.Attempt
		stale.State = billingcontract.AttemptAdmitted

		// The compensator is held on its way to the claim, so the dispatcher wins the
		// transition and issues the call first.
		h.repo.beforeClaimOne = func() { <-dispatched }

		go func() {
			defer close(dispatched)
			dispatchErr = h.coord.Dispatch(context.Background(), dec, testPlan(),
				func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
					providerCalled = true
					return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
				})
		}()

		err := h.coord.AbandonBeforeDispatch(context.Background(), &stale, dec.Limit, "late policy rejection")

		require.NoError(t, dispatchErr)
		require.True(t, providerCalled, "the dispatcher won, so the request was served")
		require.Error(t, err, "the compensation must be refused once the row has moved")
		require.Contains(t, err.Error(), "AT-8")

		require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID),
			"the hold must survive: releasing it would give away a request the provider served")
		for _, e := range h.log.all() {
			require.NotContains(t, e, "billing:cancel",
				"and no Cancel may be attempted at all; log: %v", h.log.all())
		}
	})
}

// TestCompensationDecidesFromTheDurableRowNotTheCaller'sCopy covers the same
// mechanism from the other direction: a stale copy that claims a state the row
// has already LEFT for a terminal one must not produce a second compensation.
func TestCompensationIgnoresAStaleCopyOfATerminalAttempt(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID

	// Compensate once, legitimately.
	require.NoError(t, h.coord.AbandonBeforeDispatch(context.Background(),
		dec.Attempt, dec.Limit, "policy rejection"))
	require.Equal(t, billingcontract.AttemptCancelled, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(chargeEventID))
	cancelledOnce := len(h.limits.cancelled)

	// A stale copy still claiming ADMITTED.
	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted
	err = h.coord.AbandonBeforeDispatch(context.Background(), &stale, dec.Limit, "again")
	require.NoError(t, err, "a terminal attempt owes nothing; this is a no-op, not a failure")
	require.Len(t, h.limits.cancelled, cancelledOnce,
		"no second reservation release for an already-compensated attempt")
}

// TestCompensationDefersWhenTheDurableStateCannotBeRead. Without the durable
// state there is no safe action — cancelling might release a served request's
// hold, doing nothing might orphan one — so the honest answer is to defer to the
// reaper, which retries from the row.
func TestCompensationDefersWhenTheDurableStateCannotBeRead(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID

	h.repo.failGet = errors.New("db down")
	err = h.coord.AbandonBeforeDispatch(context.Background(), dec.Attempt, dec.Limit, "policy rejection")
	require.Error(t, err)
	require.Contains(t, err.Error(), "durable state")

	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID),
		"no Cancel may be issued on a guess")
	require.NotEqual(t, billingcontract.AttemptCancelled,
		h.repo.rows[dec.Attempt.ExecutionID].State,
		"and CANCELLED must not be written without knowing the hold was released")
}

// TestAdmit_RefusesToRunInsideATransaction enforces AT-31, and the failure it
// prevents is the worst outcome in the saga — worse than any crash point, because
// every one of those leaves either a row or no hold.
//
// The unit of work reuses an ambient transaction FLATLY (no savepoint), so a
// coordinator running inside somebody else's transaction would not commit the
// attempt row when its opening unit of work returned — the commit belongs to the
// outer owner — and would then issue the Authorize anyway. An outer rollback
// after that leaves billing holding an ACTIVE authorization for an attempt row
// that never existed: no durable charge_event_id, no row for the reaper to find,
// and a customer's credit orphaned with nothing on either side able to release it.
func TestAdmit_RefusesToRunInsideATransaction(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	// A context that already carries a transaction, as a caller that wrapped Admit
	// in its own unit of work would produce.
	var inner error
	require.NoError(t, h.uow.Within(context.Background(), func(txCtx context.Context) error {
		_, inner = h.coord.Admit(txCtx, h.admitRequest())
		return nil
	}))

	require.Error(t, inner)
	require.ErrorIs(t, inner, billingadmission.ErrAmbientTransaction,
		"the refusal must be recognisable mechanically, not by matching an error string")
	require.Contains(t, inner.Error(), "AT-31")
	require.Empty(t, h.repo.rows, "no attempt row may be written")
	require.Empty(t, h.billing.state,
		"and above all no authorization may be requested: an ACTIVE hold with no committed "+
			"attempt row is orphaned credit nothing can release")
}

// TestAmbientTransactionIsRefusedAtEveryExternalBoundary pins the case its name states.
//
// The Admit-side rejection was correctly placed but it was not enough. A handler
// can admit outside a transaction and then open one around the provider call —
// a handler that writes its own request log, say. The unit of work reuses an
// ambient transaction FLATLY (no savepoint), so inside one DISPATCHING and the
// provider child are NOT durable when the outbound call is issued. An outer
// rollback then restores durable ADMITTED after the provider was served, and
// from the row alone non-contact looks structural — so the reaper is entitled to
// cancel the hold for a request that was answered. That is the leak DISPATCHING
// costs a transaction to prevent, arriving through the transaction itself.
//
// Every boundary that performs an irreversible external action is covered, and
// each one asserts the sentinel rather than an error string: a caller has to be
// able to tell this refusal from a state conflict.
func TestAmbientTransactionIsRefusedAtEveryExternalBoundary(t *testing.T) {
	// The attempt used by the post-admission boundaries is admitted OUTSIDE any
	// transaction, so each subtest exercises only its own boundary.
	admitted := func(t *testing.T) *harness {
		t.Helper()
		h := newHarness(billingattempt.ModeEnforced)
		h.admit(t)
		return h
	}

	for _, tc := range []struct {
		name string
		run  func(t *testing.T, h *harness, txCtx context.Context) error
		harn func(t *testing.T) *harness
	}{
		{
			name: "Admit",
			harn: func(*testing.T) *harness { return newHarness(billingattempt.ModeEnforced) },
			run: func(_ *testing.T, h *harness, txCtx context.Context) error {
				_, err := h.coord.Admit(txCtx, h.admitRequest())
				return err
			},
		},
		{
			name: "Dispatch",
			harn: admitted,
			run: func(t *testing.T, h *harness, txCtx context.Context) error {
				dec := h.decisionFor(t)
				return h.coord.Dispatch(txCtx, dec, testPlan(),
					func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
						t.Error("the provider must not be contacted from inside a caller's transaction")
						return billingadmission.ProviderContact{}, nil
					})
			},
		},
		{
			name: "Dispatch in DISABLED mode",
			harn: func(*testing.T) *harness { return newHarness(billingattempt.ModeDisabled) },
			run: func(t *testing.T, h *harness, txCtx context.Context) error {
				// Mode DISABLED writes no bookkeeping, so the rejection buys nothing
				// here — but a guard that only exists once billing is switched on is a
				// guard nobody has run.
				return h.coord.Dispatch(txCtx, billingadmission.Decision{Proceed: true, Bypassed: true},
					testPlan(),
					func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
						t.Error("even the bypass path must not call a provider inside a transaction")
						return billingadmission.ProviderContact{}, nil
					})
			},
		},
		{
			name: "OpenProviderCall",
			harn: admitted,
			run: func(t *testing.T, h *harness, txCtx context.Context) error {
				_, err := h.coord.OpenProviderCall(txCtx, h.decisionFor(t).Attempt, testPlan())
				return err
			},
		},
		{
			name: "AbandonBeforeDispatch",
			harn: admitted,
			run: func(t *testing.T, h *harness, txCtx context.Context) error {
				dec := h.decisionFor(t)
				return h.coord.AbandonBeforeDispatch(txCtx, dec.Attempt, dec.Limit, "policy rejection")
			},
		},
		{
			name: "StrandAfterDispatch",
			harn: func(t *testing.T) *harness {
				h := admitted(t)
				require.NoError(t, h.coord.MarkDispatching(context.Background(), h.decisionFor(t).Attempt))
				return h
			},
			run: func(t *testing.T, h *harness, txCtx context.Context) error {
				return h.coord.StrandAfterDispatch(txCtx, h.decisionFor(t).Attempt, "lost the response")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.harn(t)
			holdsBefore := len(h.billing.state)
			billingCallsBefore := len(h.log.all())

			var inner error
			require.NoError(t, h.uow.Within(context.Background(), func(txCtx context.Context) error {
				inner = tc.run(t, h, txCtx)
				return nil
			}))

			require.Error(t, inner)
			require.ErrorIs(t, inner, billingadmission.ErrAmbientTransaction)
			require.Contains(t, inner.Error(), "AT-31")
			require.Len(t, h.billing.state, holdsBefore,
				"no authorization state may change from inside a caller's transaction")
			// Nothing may have been sent to billing either: the events after the
			// transaction opened are only the begin/commit of the fake's own log.
			for _, e := range h.log.all()[billingCallsBefore:] {
				require.NotContains(t, e, "billing:", "log: %v", h.log.all())
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }
