package billingadmission_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/usagelimits"
)

// insufficientCredit is the peer's confirmed-insufficiency refusal, built from
// the ADR-0001 §9 table so the test cannot disagree with the table about which
// status a code carries.
func insufficientCredit() *billingadmission.Refusal {
	for _, r := range billingcontract.AdmissionRefusals() {
		if r.Code == billingadmission.CodeInsufficientCredit {
			return &billingadmission.Refusal{
				HTTPStatus: r.HTTPStatus, Code: r.Code, RetryAfter: r.RetryAfter,
				Detail: "available credit cannot cover the requested ceiling",
			}
		}
	}
	panic("the ADR-0001 §9 table has no insufficient_credit row")
}

// ── The plan §4.7 truth table, free column ──────────────────────────────────
//
// One test per row, because the rows have DIFFERENT differentiated answers and a
// single "free models are refused" assertion would pass for all of them while
// telling a frozen customer to retry and an out-of-credit one that billing is
// down.

// okLease builds a lease that admits.
func okLease(h *harness, epoch int64) billingadmission.StatusLease {
	now := h.clock.Now()
	return billingadmission.StatusLease{
		StatusLease: billingcontract.StatusLease{
			LeaseID:          "lease_1",
			BillingSubjectID: testSubject,
			Status:           billingcontract.SubjectStatusOK,
			FreezeEpoch:      epoch,
			IssuedAtUnix:     now.Unix(),
			NotAfterUnix:     now.Add(30 * time.Second).Unix(),
		},
		ObservedAt: now,
		// The AZ-35 bound, stamped exactly as the real CachedActivationSource stamps
		// it. It is REQUIRED on every usable lease: without it the coordinator cannot
		// establish that the lease does not outlive its activation entry, and a bound
		// it cannot establish is one it must not admit on.
		ActivationValidUntil: now.Add(30 * time.Second),
	}
}

func freeRequest(h *harness) billingadmission.AdmitRequest {
	req := h.admitRequest()
	req.FreeModel = true
	// A free model has a zero ceiling by construction (billingceiling answers
	// OutcomeFree exactly when the priced total is zero), and the coordinator must
	// not apply the AZ-27 positive-ceiling rule to it.
	req.MaxAmount = decimal.Zero
	return req
}

// TestFreeModel_AdmittedOnAValidLease is the plan §4.7 free cell for an ENFORCED
// org in good standing: allowed at ledger_balance >= 0, no debt, not frozen.
func TestFreeModel_AdmittedOnAValidLease(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.status.lease = okLease(h, 4)

	dec, err := h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.NotNil(t, dec.Attempt)
	require.Equal(t, billingcontract.AdmissionFreeStatusApproved, dec.Attempt.AdmissionKind)
	require.Nil(t, dec.Attempt.ChargeEventID,
		"AT-3: a FREE attempt carries no charge event id — it must never be debitable")
	require.Nil(t, dec.Attempt.AuthorizedAmount,
		"AT-12: there is no ceiling to freeze on a free admission")
	require.Empty(t, h.billing.state, "no authorization is requested for a free model")
	require.NotEqual(t, uuid.Nil, dec.ExecutionID)
}

// TestFreeModel_FrozenGetsTheFreezeResponse. A 503 would tell the customer to
// retry something that will never succeed until the dispute is resolved.
func TestFreeModel_FrozenGetsTheFreezeResponse(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	lease := okLease(h, 4)
	lease.Status = billingcontract.SubjectStatusFrozen
	h.status.lease = lease

	dec, err := h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, billingadmission.CodeBillingFrozen, dec.Refusal.Code)
	require.Equal(t, 403, dec.Refusal.HTTPStatus)
	require.False(t, dec.Refusal.RetryAfter, "a freeze is not resolved by retrying")
	require.Empty(t, h.repo.rows)
}

// TestFreeModel_InDebtGets402 is the plan §4.7 debt row applied to the FREE
// column, which is the OpenRouter parity behaviour (§2.3: 402 on a non-positive
// balance, free models too). It is the ONLY place a free model produces a
// payment-required answer, and getting it wrong the other way would let an org
// that owes money keep consuming a real if unpriced cost.
func TestFreeModel_InDebtGets402(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	lease := okLease(h, 4)
	lease.Status = billingcontract.SubjectStatusInDebt
	h.status.lease = lease

	dec, err := h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, billingadmission.CodeInsufficientCredit, dec.Refusal.Code)
	require.Equal(t, 402, dec.Refusal.HTTPStatus)
}

// TestFreeModel_UnknownOrExpiredStatusIs503 is AT-5. Each of these is a
// different way of not knowing, and none of them is "probably fine".
func TestFreeModel_UnknownOrExpiredStatusIs503(t *testing.T) {
	for name, mutate := range map[string]func(*harness){
		"no status source configured": func(h *harness) { /* the zero lease */ },
		"the source could not answer": func(h *harness) {
			h.status.err = errors.New("connection reset")
		},
		"status UNKNOWN": func(h *harness) {
			l := okLease(h, 4)
			l.Status = billingcontract.SubjectStatusUnknown
			h.status.lease = l
		},
		"the lease is past its not_after": func(h *harness) {
			l := okLease(h, 4)
			l.NotAfterUnix = h.clock.Now().Add(-time.Second).Unix()
			h.status.lease = l
		},
		"the lease outlives the AZ-35 bound": func(h *harness) {
			l := okLease(h, 4)
			// A lease that outlives the activation entry reintroduces the
			// stale-SHADOW hazard two-phase activation closes, so core refuses it
			// rather than trusting the peer's arithmetic.
			l.NotAfterUnix = h.clock.Now().Add(24 * time.Hour).Unix()
			h.status.lease = l
		},
		"the lease carries no AZ-35 bound at all": func(h *harness) {
			l := okLease(h, 4)
			// A MISSING bound is refused, not skipped, and the difference is the whole
			// value of the rule. Treating zero as "nothing to check" meant a source that
			// simply omitted the field bought an unbounded lease — AZ-35 not enforced
			// rather than enforced leniently. There is nothing to fall back to either:
			// the coordinator's separately-resolved activation is a different snapshot,
			// so its valid_until proves nothing about the entry THIS lease came with,
			// and it could be later.
			l.ActivationValidUntil = time.Time{}
			h.status.lease = l
		},
	} {
		h := newHarness(billingattempt.ModeEnforced)
		mutate(h)

		dec, err := h.coord.Admit(context.Background(), freeRequest(h))
		require.NoErrorf(t, err, "%s", name)
		require.Falsef(t, dec.Proceed, "%s", name)
		require.Equalf(t, billingadmission.CodeBillingUnavailable, dec.Refusal.Code, "%s", name)
		require.Equalf(t, 503, dec.Refusal.HTTPStatus, "%s", name)
		require.Truef(t, dec.Refusal.RetryAfter, "%s: 503 carries Retry-After (AZ-30)", name)
		require.Emptyf(t, h.repo.rows, "%s: a refused admission writes no attempt", name)
	}
}

// TestFreeModel_AStaleFreezeEpochIsRefusedForever is AZ-33/AZ-34 and the half of
// the lease mechanism that is easy to leave out.
//
// With only not_after, a freeze takes effect no sooner than the longest lease
// lifetime and a disputed wallet keeps being served free traffic for that whole
// window. The epoch closes it without billing having to reach the replicas
// holding leases — and the watermark is monotone, so once a replica has seen
// epoch N it never again admits on an older lease.
func TestFreeModel_AStaleFreezeEpochIsRefusedForever(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	ctx := context.Background()

	// A lease at epoch 7 admits and raises this replica's watermark to 7.
	h.status.lease = okLease(h, 7)
	dec, err := h.coord.Admit(ctx, freeRequest(h))
	require.NoError(t, err)
	require.True(t, dec.Proceed)

	// A later lease at epoch 6 — a stale read from a lagging billing replica, or
	// a rollback nobody announced — is refused, even though its not_after is fine.
	h.status.lease = okLease(h, 6)
	dec, err = h.coord.Admit(ctx, freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)

	// And a fresh lease at 7 works again: the watermark is a floor, not a ratchet
	// that breaks the subject.
	h.status.lease = okLease(h, 7)
	dec, err = h.coord.Admit(ctx, freeRequest(h))
	require.NoError(t, err)
	require.True(t, dec.Proceed)
}

// TestShadow_AllowsBothColumnsAndWritesAnObservationAttempt is plan §4.7 row 1:
// an unenrolled org is served exactly as before billing existed, and the SHADOW
// attempt is the observation that makes the soak measurable.
//
// The free column is deliberately NOT routed through the status lease here: an
// unenrolled org's free traffic was never conditional on a balance, and making it
// conditional on a lease would refuse requests the pre-billing system served —
// for a wallet that may not exist.
func TestShadow_AllowsBothColumnsAndWritesAnObservationAttempt(t *testing.T) {
	for name, req := range map[string]func(*harness) billingadmission.AdmitRequest{
		"paid model": (*harness).admitRequest,
		"free model": freeRequest,
	} {
		h := newHarness(billingattempt.ModeShadow)
		dec, err := h.coord.Admit(context.Background(), req(h))
		require.NoErrorf(t, err, "%s", name)
		require.Truef(t, dec.Proceed, "%s", name)
		require.False(t, dec.Bypassed, "%s: SHADOW writes a row; it is not a bypass", name)
		require.NotNilf(t, dec.Attempt, "%s", name)
		require.Equalf(t, billingcontract.AdmissionShadow, dec.Attempt.AdmissionKind, "%s", name)
		require.Nilf(t, dec.Attempt.ChargeEventID,
			"%s: AT-3/AT-I10 — a shadow attempt must carry no money key", name)
		require.Emptyf(t, h.billing.state, "%s: SHADOW contacts no billing peer", name)
		require.Zerof(t, h.status.calls, "%s: SHADOW asks for no status lease", name)
		require.Equalf(t, dec.Attempt.ExecutionID, dec.ExecutionID, "%s", name)
	}
}

// TestDisabled_BypassesButStillMintsTheExecutionID.
//
// The mint is not cosmetic. execution_id is the usage key (A0 EX-3) and migration
// the schema drops the interim uniqueness guard on the proxy request_id namespace on
// the strength of it being populated on EVERY inference row — including the rows
// of a deployment that has never enabled billing.
func TestDisabled_BypassesButStillMintsTheExecutionID(t *testing.T) {
	h := newHarness(billingattempt.ModeDisabled)

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
	require.True(t, dec.Bypassed)
	require.Nil(t, dec.Attempt, "DISABLED writes no attempt row")
	require.Empty(t, h.repo.rows)
	require.NotEqual(t, uuid.Nil, dec.ExecutionID,
		"the single minter runs in both modes; the index drop depends on it")
	require.NotNil(t, dec.UsageExecutionID())
}

// ── The AZ-29 breaker at admission ──────────────────────────────────────────

// TestBreaker_TrippedTripleRefusesAdmissionBeforeAnyRowOrHold.
//
// Refusing BEFORE the row matters: refusing after it exists would open and
// compensate an attempt on every request through a tripped route, turning a
// pricing defect into a write-amplified one.
func TestBreaker_TrippedTripleRefusesAdmissionBeforeAnyRowOrHold(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	req := h.admitRequest()
	h.breaker.trip(billingadmission.BreakerKey{
		Producer:       string(req.Classification.Producer),
		Provider:       req.ProviderKey,
		PricingVersion: req.PricingVersion,
	})

	dec, err := h.coord.Admit(context.Background(), req)
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	// 503 + Retry-After, not 402 (the balance is irrelevant, AZ-31) and not 422
	// (the client cannot fix a mispriced catalog by changing their body).
	require.Equal(t, billingadmission.CodeBillingUnavailable, dec.Refusal.Code)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.True(t, dec.Refusal.RetryAfter)
	require.Contains(t, dec.Refusal.Detail, "circuit breaker")
	require.Empty(t, h.repo.rows, "no attempt row")
	require.Empty(t, h.billing.state, "no hold")
}

// TestBreaker_ADifferentPricingVersionIsUnaffected. The version is
// content-addressed over the price lines, so correcting the mispriced row
// produces a triple the breaker has not tripped — which is the honest reading of
// AZ-29's "until reviewed".
func TestBreaker_ADifferentPricingVersionIsUnaffected(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	req := h.admitRequest()
	h.breaker.trip(billingadmission.BreakerKey{
		Producer:       string(req.Classification.Producer),
		Provider:       req.ProviderKey,
		PricingVersion: "pv-old",
	})

	dec, err := h.coord.Admit(context.Background(), req)
	require.NoError(t, err)
	require.True(t, dec.Proceed, "pv-1 is a different triple")
}

// TestBreaker_ACreditAdmissionMustNameItsProvider. A breaker key with no provider
// is not a wildcard; admitting without one would make the AZ-29 check silently
// pass for every request, which is the failure it exists to prevent.
func TestBreaker_ACreditAdmissionMustNameItsProvider(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	req := h.admitRequest()
	req.ProviderKey = ""

	dec, err := h.coord.Admit(context.Background(), req)
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.Contains(t, dec.Refusal.Detail, "provider")
}

// ── The per-subject exposure caps (plan §4.3) ───────────────────────────────

// TestExposure_InFlightCountCapRefusesWith503AndNoRow.
//
// Both caps answer 503 + Retry-After rather than 402 or 429: the condition is the
// platform's, not the customer's, and it clears by itself as the subject's
// in-flight attempts settle. A 402 would tell a fully funded customer to buy
// credits for sending requests quickly; a 429 would be indistinguishable from the
// usage-limit envelope, which carries rate-limit headers this condition has no
// values for.
func TestExposure_InFlightCountCapRefusesWith503AndNoRow(t *testing.T) {
	h := newHarnessWithConfig(billingattempt.ModeEnforced, billingadmission.Config{
		MaxRequestDuration:    2 * time.Minute,
		ClockSkewAllowance:    30 * time.Second,
		EvidenceWindow:        time.Hour,
		MaxInFlightPerSubject: 3,
	})
	h.exposure.snap = billingadmission.Exposure{Count: 3, Authorized: decimal.RequireFromString("1")}

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.True(t, dec.Refusal.RetryAfter)
	require.Contains(t, dec.Refusal.Detail, "in-flight cap")
	require.Empty(t, h.repo.rows)
	require.Empty(t, h.billing.state)

	// One below the cap is admitted: the bound is on CONCURRENT exposure, not a
	// rate.
	h.exposure.snap.Count = 2
	dec, err = h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
}

// TestExposure_AmountCapCountsTheREQUESTToo. The projected total is what matters:
// a subject just under the cap must not be admitted for a request that takes it
// past, or the cap would be exceeded by exactly one ceiling every time.
func TestExposure_AmountCapCountsTheRequestToo(t *testing.T) {
	h := newHarnessWithConfig(billingattempt.ModeEnforced, billingadmission.Config{
		MaxRequestDuration:    2 * time.Minute,
		ClockSkewAllowance:    30 * time.Second,
		EvidenceWindow:        time.Hour,
		MaxExposurePerSubject: decimal.RequireFromString("10"),
	})
	// 6 outstanding plus this request's 5 = 11, past the cap of 10.
	h.exposure.snap = billingadmission.Exposure{Count: 2, Authorized: decimal.RequireFromString("6")}

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.Contains(t, dec.Refusal.Detail, "exposure")

	// 4 outstanding plus 5 = 9, inside the cap.
	h.exposure.snap.Authorized = decimal.RequireFromString("4")
	dec, err = h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
}

// TestExposure_AnUnreadableExposureFailsClosedWhenACapIsConfigured.
//
// An earlier version admitted here, reasoning that the caps bound platform risk
// rather than protecting a customer so a read failure should not become an outage.
// That is the wrong trade for a cap an operator explicitly SET: the whole value of
// a bound is that it holds, and one that silently lifts itself whenever the query
// is slow is not a bound. It also disagreed with every other unknown in the
// coordinator, all of which refuse.
//
// The cap being UNSET is a different thing and still admits — there is nothing to
// evaluate, so the read never happens.
func TestExposure_AnUnreadableExposureFailsClosedWhenACapIsConfigured(t *testing.T) {
	h := newHarnessWithConfig(billingattempt.ModeEnforced, billingadmission.Config{
		MaxRequestDuration:    2 * time.Minute,
		ClockSkewAllowance:    30 * time.Second,
		EvidenceWindow:        time.Hour,
		MaxInFlightPerSubject: 1,
	})
	h.exposure.err = errors.New("statement timeout")

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed, "a configured cap that cannot be evaluated must refuse")
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.True(t, dec.Refusal.RetryAfter)
	require.Empty(t, h.repo.rows)
	require.Empty(t, h.billing.state)

	// With NO cap configured the reader is never consulted, so the same failing
	// exposure source is irrelevant.
	noCaps := newHarness(billingattempt.ModeEnforced)
	noCaps.exposure.err = errors.New("statement timeout")
	dec, err = noCaps.coord.Admit(context.Background(), noCaps.admitRequest())
	require.NoError(t, err)
	require.True(t, dec.Proceed)
}

// TestBreaker_AnUnreadableBreakerFailsClosed is the same rule for the AZ-29
// check: "not tripped" and "I could not find out" are different answers, and
// only the first may admit.
func TestBreaker_AnUnreadableBreakerFailsClosed(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.breaker.err = errors.New("connection reset")

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, 503, dec.Refusal.HTTPStatus)
	require.Contains(t, dec.Refusal.Detail, "could not be established")
	require.Empty(t, h.repo.rows, "refused before any row")
	require.Empty(t, h.billing.state, "and before any hold")
}

// ── AZ-27 at the coordinator ────────────────────────────────────────────────

// TestUnboundableAndZeroCeilingsAreRefused422 pins the two shapes the coordinator
// itself refuses, both BEFORE any row and any hold.
func TestUnboundableAndZeroCeilingsAreRefused422(t *testing.T) {
	for name, mutate := range map[string]func(*billingadmission.AdmitRequest){
		"the request shape cannot be bounded": func(r *billingadmission.AdmitRequest) {
			r.CostIsBoundable = false
		},
		"a zero ceiling bounds nothing": func(r *billingadmission.AdmitRequest) {
			r.MaxAmount = decimal.Zero
		},
		"more precision than the wire carries": func(r *billingadmission.AdmitRequest) {
			r.MaxAmount = decimal.RequireFromString("0.0000000000001")
		},
	} {
		h := newHarness(billingattempt.ModeEnforced)
		req := h.admitRequest()
		mutate(&req)

		dec, err := h.coord.Admit(context.Background(), req)
		require.NoErrorf(t, err, "%s", name)
		require.Falsef(t, dec.Proceed, "%s", name)
		require.Equalf(t, billingcontract.CodeNotSafelyBillable, dec.Refusal.Code, "%s", name)
		require.Equalf(t, 422, dec.Refusal.HTTPStatus, "%s", name)
		require.Falsef(t, dec.Refusal.RetryAfter, "%s: a 422 is not retryable", name)
		require.Emptyf(t, h.repo.rows, "%s", name)
		require.Emptyf(t, h.billing.state, "%s", name)
	}
}

// ── Compensation and reordering (ADR-0001 client semantics) ─────────────────

// TestCompensation_ARefusedAuthorizeCancelsAndLeavesNoLiveState.
//
// Crash points K12/K13: a refusal is a DECISION, not a failure. The attempt is
// compensated — the Cancel is unconditional for a CREDIT_AUTHORIZED attempt
// because over an absent row it tombstones (AZ-7) and over an ACTIVE one it
// releases — and the differentiated code passes through unchanged.
func TestCompensation_ARefusedAuthorizeCancelsAndLeavesNoLiveState(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.refuse = insufficientCredit()

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.Equal(t, billingadmission.CodeInsufficientCredit, dec.Refusal.Code,
		"the peer's differentiated code must reach the client unchanged")
	require.Equal(t, 402, dec.Refusal.HTTPStatus)

	require.Len(t, h.repo.rows, 1)
	for _, row := range h.repo.rows {
		require.Equal(t, billingcontract.AttemptCancelled, row.State,
			"CANCELLED asserts 'compensated', and both compensations succeeded")
	}
	require.Equal(t, []string{"grp-1"}, h.limits.cancelled,
		"the reservation is released too")
}

// TestCompensation_ABillingCancelFailureAfterAReservationReleaseLeavesTheAttempt
// NonTerminal.
//
// This is the ordering property that matters most in the whole lattice. CANCELLED
// asserts "compensated; no provider work is attributed" (AT-8), so writing it
// while a hold may still be live would be a FALSE terminal statement — and worse,
// one that stops the reaper looking again. On any compensation failure the row
// keeps its pre-admission state and records the reason.
func TestCompensation_ABillingCancelFailureLeavesTheAttemptNonTerminal(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.refuse = insufficientCredit()
	h.billing.cancelErr = errors.New("billing unreachable")

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)

	require.Len(t, h.repo.rows, 1)
	for _, row := range h.repo.rows {
		require.NotEqual(t, billingcontract.AttemptCancelled, row.State,
			"a failed Cancel must NOT be recorded as compensated")
		require.True(t, billingattempt.IsBornState(row.State),
			"the row keeps its pre-admission state for the reaper (AT-33)")
		require.NotEmpty(t, row.LastError, "the reason travels with the row")
		require.NotNil(t, row.CompensationNextAt, "and so does the backoff")
	}
}

// TestCompensation_AFailedLimitReservationWritesNoRowAndNoHold.
//
// AT-6 puts the reservation and the attempt row in ONE transaction, so a refused
// reservation rolls the row back: an attempt with no reservation and no admission
// is a row the reaper would have to compensate for a request that never ran. And
// because it happens before S3, no billing call is made at all — there is nothing
// to cancel.
func TestCompensation_AFailedLimitReservationWritesNoRowAndNoHold(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.limits.refuse = &usagelimits.LimitExceededError{Result: &usagelimits.CheckResult{Allowed: false}}

	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.False(t, dec.Proceed)
	require.True(t, dec.LimitExceeded(),
		"a usage-limit breach is reported as the existing typed 429, not a billing refusal")
	require.Nil(t, dec.Refusal, "it is NOT a billing refusal")
	require.Empty(t, h.repo.rows, "AT-6: the transaction rolled back")
	require.Empty(t, h.billing.state,
		"no Authorize was sent, and no Cancel either — there is nothing to compensate")
}

// TestReorder_AuthorizeArrivingAfterItsOwnCancelIsRefused503.
//
// ADR-0001 rows 5 and 7 from the CLIENT's side. A cancel with no existing row
// creates a terminal CANCELLED tombstone (AZ-7), and an Authorize over a
// tombstone is refused 409 authorization_cancelled — which the client turns into
// 503, never 402: a tombstone is a compensated operation being replayed, not a
// statement about the customer's balance.
func TestReorder_AuthorizeArrivingAfterItsOwnCancelIsRefused503(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	ctx := context.Background()

	// The reaper's speculative compensation lands first: a tombstone for a charge
	// event whose Authorize is still in flight.
	chargeEvent := uuid.New()
	require.NoError(t, h.billing.Cancel(ctx, billingadmission.CancelRequest{
		ChargeEventID:   chargeEvent,
		Reason:          "speculative compensation of crash point K2",
		NonContactProof: "attempt never left CREATED",
	}))

	// The Authorize now arrives for the same charge event.
	res, err := h.billing.Authorize(ctx, billingadmission.AuthorizeRequest{
		ChargeEventID:    chargeEvent,
		BillingSubjectID: testSubject,
		MaxAmount:        decimal.RequireFromString("5.000000000000"),
		Currency:         "USD",
		PricingVersion:   "pv-1",
	})
	require.NoError(t, err, "a refusal is a decision, not a transport failure")
	require.False(t, res.Granted, "AZ-8: authorize never resurrects a tombstone")
	require.NotNil(t, res.Refusal)
	require.Equal(t, billingadmission.CodeBillingUnavailable, res.Refusal.Code,
		"AZ-31: a tombstone is not a 402")
	require.Equal(t, 503, res.Refusal.HTTPStatus)
}

// TestReorder_CancelIsIdempotentAndTotal is what lets one unconditional call
// compensate crash point K2 — "the Authorize was sent and we do not know whether
// it landed".
func TestReorder_CancelIsIdempotentAndTotal(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	ctx := context.Background()
	chargeEvent := uuid.New()

	cancel := billingadmission.CancelRequest{
		ChargeEventID:   chargeEvent,
		Reason:          "compensation",
		NonContactProof: "attempt never left CREATED",
	}
	// Over an absent row: tombstones.
	require.NoError(t, h.billing.Cancel(ctx, cancel))
	// Over the tombstone it just created: the stored terminal result.
	require.NoError(t, h.billing.Cancel(ctx, cancel))
	require.NoError(t, h.billing.Cancel(ctx, cancel))
}

// TestFreeModel_AMalformedLeaseStillRecordsAFreeze is the review finding that a
// structurally invalid lease threw away the one fact that matters most.
//
// The three AZ-35 checks refuse a lease whose PACKAGING is wrong. None of them is
// evidence the status VALUE is untrue — it arrived from billing over the same
// authenticated channel either way — but recording only after they passed meant a
// lease that truthfully said FROZEN was discarded, leaving the watermark on a
// stale OK. PAUSED_CLOSED then read that OK and served the frozen subject.
//
// Each case below is a different way for the packaging to be wrong, and every one
// of them must still leave the freeze recorded.
func TestFreeModel_AMalformedLeaseStillRecordsAFreeze(t *testing.T) {
	for name, breakIt := range map[string]func(*harness, *billingadmission.StatusLease){
		"the lease carries no AZ-35 bound at all": func(h *harness, l *billingadmission.StatusLease) {
			l.ActivationValidUntil = time.Time{}
		},
		"the lease outlives its activation entry": func(h *harness, l *billingadmission.StatusLease) {
			l.NotAfterUnix = h.clock.Now().Add(24 * time.Hour).Unix()
		},
		"the lease outlives the configured lifetime bound": func(h *harness, l *billingadmission.StatusLease) {
			l.ActivationValidUntil = h.clock.Now().Add(24 * time.Hour)
			l.NotAfterUnix = h.clock.Now().Add(23 * time.Hour).Unix()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(billingattempt.ModeEnforced)

			// STEP 1, and the test is worthless without it: a well-formed OK lands
			// first, so there IS a stale watermark for the freeze to have to displace.
			// Skipping this step makes both the fixed and the unfixed code refuse at
			// the end — the unfixed one only because it never recorded anything at all,
			// which is the right answer for the wrong reason.
			h.status.lease = okLease(h, 4)
			dec, err := h.coord.Admit(context.Background(), freeRequest(h))
			require.NoError(t, err)
			require.True(t, dec.Proceed, "a well-formed OK lease admits a free model")

			// STEP 2: a REAL freeze arrives, on a lease core cannot structurally
			// validate.
			h.clock.advance(time.Second)
			l := okLease(h, 4)
			l.Status = billingcontract.SubjectStatusFrozen
			breakIt(h, &l)
			h.status.lease = l

			dec, err = h.coord.Admit(context.Background(), freeRequest(h))
			require.NoError(t, err)
			require.False(t, dec.Proceed, "a lease that fails AZ-35 cannot admit")

			// Now billing goes away and the org rolls back to PAUSED_CLOSED. The
			// fallback consults the watermark, and the freeze observed above has to be
			// what it finds.
			h.activation.act.Mode = billingattempt.ModePausedClosed
			h.status.err = errors.New("connection reset")
			h.status.lease = billingadmission.StatusLease{}

			dec, err = h.coord.Admit(context.Background(), freeRequest(h))
			require.NoError(t, err)
			require.False(t, dec.Proceed,
				"PAUSED_CLOSED must refuse a subject whose last observed status was FROZEN, "+
					"even though the lease carrying that freeze was structurally invalid")
		})
	}
}

// TestFreeModel_AMalformedLeaseDoesNotRefreshAnOK is the other half of the rule,
// and it is why the fix is asymmetric rather than a blanket move of the Record
// call to the top of the function.
//
// Record is monotonic in TIME alone. If an OK on an unvalidatable lease were
// recorded, it would overwrite a FROZEN observed a moment earlier — the same
// defect in the other direction, and a worse one, because it manufactures
// permission out of a lease core just refused. Bad news is always kept; good news
// has to arrive on a lease that checks out.
func TestFreeModel_AMalformedLeaseDoesNotRefreshAnOK(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	// A genuine freeze lands first, on a well-formed lease.
	frozen := okLease(h, 4)
	frozen.Status = billingcontract.SubjectStatusFrozen
	h.status.lease = frozen
	dec, err := h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed)

	// Then an OK arrives on a lease core cannot validate. It must NOT displace the
	// freeze, however much later it is.
	h.clock.advance(time.Second)
	stale := okLease(h, 4)
	stale.ActivationValidUntil = time.Time{}
	h.status.lease = stale
	dec, err = h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed)

	h.activation.act.Mode = billingattempt.ModePausedClosed
	h.status.err = errors.New("connection reset")
	h.status.lease = billingadmission.StatusLease{}

	dec, err = h.coord.Admit(context.Background(), freeRequest(h))
	require.NoError(t, err)
	require.False(t, dec.Proceed,
		"an OK core could not validate must not overwrite a freeze it could")
}
