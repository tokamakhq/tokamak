package creditgate_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"errors"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingceiling"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/infra/billing"
)

// ── One test per plan §4.7 row ──────────────────────────────────────────────

// TestRow_EnforcedAuthorizationGranted: the happy path, and the assertions that
// make it meaningful — the provider IS contacted, the attempt is
// CREDIT_AUTHORIZED, and its frozen ceiling is exactly the figure that was asked
// for (ADR-0001 defines no partial authorization, and both directions of a
// mismatch cost money).
func TestRow_EnforcedAuthorizationGranted(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, contacted)
	require.Equal(t, 1, r.peer.authorizes)
	require.Zero(t, r.peer.cancels)

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	require.Equal(t, billingcontract.AdmissionCreditAuthorized, rows[0].AdmissionKind)
	require.NotNil(t, rows[0].ChargeEventID)
	require.NotNil(t, rows[0].AuthorizedAmount)
	// 1000 prompt tokens at $3/M plus the injected 4096-token default at $15/M.
	require.Equal(t, "0.064440000000", rows[0].AuthorizedAmount.StringFixed(12))
	require.Equal(t, billingattempt.ModeEnforced, rows[0].BillingMode)
	require.Equal(t, int64(7), rows[0].ActivationEpoch, "AT-2: the epoch is frozen on the row")
}

// TestRow_EnforcedInsufficientCreditIs402WithTheTopUpPointer.
//
// The nested-envelope handling is what this really exercises: the fake peer
// answers the way the billing service does, with the code under "error". A client
// that read only the top level would report 503 here, which is the AZ-31 accuracy
// failure — a customer who is genuinely out of credit told that billing is down.
func TestRow_EnforcedInsufficientCreditIs402WithTheTopUpPointer(t *testing.T) {
	peer := newPeer()
	peer.refuseStatus = http.StatusPaymentRequired
	peer.refuseCode = billingadmission.CodeInsufficientCredit
	r := buildRig(t, peer, billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusPaymentRequired, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted, "the provider must not be contacted on a refusal")

	env := decode(t, rec)
	require.Equal(t, billingadmission.CodeInsufficientCredit, env.Error)
	require.Equal(t, billingadmission.CodeInsufficientCredit, env.Billing.Code)
	require.False(t, env.Billing.Retryable, "402 is retryable only AFTER funding")
	// The pointers name paths the GATEWAY ACTUALLY ROUTES. `/v1/credits` — the
	// plan's spelling, which C1 took literally — is routed nowhere, so the one
	// response whose entire point is the remedy was handing customers a 404.
	require.Equal(t, "/v1/billing/credits", env.Billing.BalanceURL)
	require.Equal(t, "/v1/billing/deposits", env.Billing.TopUpURL)
	require.Empty(t, rec.Header().Get("Retry-After"),
		"a 402 must not advertise a retry: retrying without funding cannot succeed")

	// The attempt was compensated: CANCELLED asserts "compensated", and both
	// compensations succeeded.
	rows := r.attempts.all()
	require.Len(t, rows, 1)
	require.Equal(t, billingcontract.AttemptCancelled, rows[0].State)
	require.Equal(t, 1, r.peer.cancels)
}

// TestRow_EnforcedFrozenGetsTheFreezeResponse.
func TestRow_EnforcedFrozenGetsTheFreezeResponse(t *testing.T) {
	peer := newPeer()
	peer.refuseStatus = http.StatusForbidden
	peer.refuseCode = billingadmission.CodeBillingFrozen
	r := buildRig(t, peer, billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

	env := decode(t, rec)
	require.Equal(t, billingadmission.CodeBillingFrozen, env.Billing.Code)
	require.False(t, env.Billing.Retryable)
	require.Empty(t, env.Billing.TopUpURL,
		"a freeze is not fixed by adding funds, so it must not point at the top-up flow")
	require.Contains(t, env.Message, "frozen")
	require.Contains(t, env.Message, "deposits are accepted",
		"the documented freeze response says what IS still possible")
}

// TestRow_BillingUnreachableIs503WithRetryAfterAndNeverA402 is AZ-31, which the
// plan calls out as an accuracy failure rather than a UX nit. Both ways of being
// unreachable are covered: the status read and the authorize call.
func TestRow_BillingUnreachableIs503WithRetryAfterAndNeverA402(t *testing.T) {
	for name, script := range map[string]func(*billingPeer){
		"the status read fails":   func(p *billingPeer) { p.statusFails = true },
		"the authorize call dies": func(p *billingPeer) { p.authorizeFails = true },
	} {
		peer := newPeer()
		script(peer)
		r := buildRig(t, peer, billing.CeilingAuthority)
		contacted := false
		r.mount("/chat", chatRequest(paidModel), &contacted)

		rec := r.post(t, "/chat")
		require.Equalf(t, http.StatusServiceUnavailable, rec.Code, "%s: body %s", name, rec.Body.String())
		require.Falsef(t, contacted, "%s", name)

		env := decode(t, rec)
		require.Equalf(t, billingadmission.CodeBillingUnavailable, env.Billing.Code, "%s", name)
		require.Truef(t, env.Billing.Retryable, "%s", name)
		require.Equalf(t, "5", rec.Header().Get("Retry-After"), "%s", name)
		require.NotContainsf(t, strings.ToLower(env.Message), "add funds",
			"%s: a 503 must not tell a funded customer to buy credits", name)
		require.Containsf(t, env.Message, "not a statement about your balance", "%s", name)
	}
}

// TestRow_ActivationPastItsValidUntilFailsClosed is plan r4-1. The peer stops
// answering after the first read, so the second request has an expired entry and
// no way to verify — which must be 503, not a serve-stale.
func TestRow_ActivationPastItsValidUntilFailsClosed(t *testing.T) {
	peer := newPeer()
	peer.validFor = 10 * time.Millisecond
	r := buildRig(t, peer, billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)

	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)

	peer.statusFails = true
	time.Sleep(20 * time.Millisecond)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code,
		"past valid_until a replica verifies synchronously or fails closed; there is no serve-stale")
}

// TestRow_ActivationWithNoValidUntilIsRefused. The expiry is authority-issued
// (r4-1) because only the authority knows the cutover's effective_at; a
// core-invented one is the stale-SHADOW hazard with a plausible timestamp.
func TestRow_ActivationWithNoValidUntilIsRefused(t *testing.T) {
	peer := newPeer()
	peer.omitValid = true
	r := buildRig(t, peer, billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)

	require.Equal(t, http.StatusServiceUnavailable, r.post(t, "/chat").Code)
}

// TestRow_FreeModelAtZeroIsAllowed_AndDeniedUnderDebt is the free column, both
// halves, and the pair is the point: the same model, the same request, two
// different peer statuses, two different differentiated answers.
func TestRow_FreeModelAtZeroIsAllowedAndDeniedUnderDebt(t *testing.T) {
	// Allowed: status OK means ledger_balance >= 0, no debt, not frozen.
	{
		r := buildRig(t, newPeer(), billing.CeilingAuthority)
		contacted := false
		r.mount("/chat", chatRequest(freeModel), &contacted)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
		require.True(t, contacted)
		require.Zero(t, r.peer.authorizes, "a free model takes no hold")

		rows := r.attempts.all()
		require.Len(t, rows, 1)
		require.Equal(t, billingcontract.AdmissionFreeStatusApproved, rows[0].AdmissionKind)
		require.Nil(t, rows[0].ChargeEventID, "AT-3/AT-I10: never debitable")
	}

	// Denied under debt: 402 for the FREE column too (plan §4.7 debt row,
	// OpenRouter parity).
	{
		peer := newPeer()
		peer.statusCode = billingcontract.SubjectStatusInDebt
		r := buildRig(t, peer, billing.CeilingAuthority)
		contacted := false
		r.mount("/chat", chatRequest(freeModel), &contacted)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusPaymentRequired, rec.Code, "body: %s", rec.Body.String())
		require.False(t, contacted)
		require.Equal(t, billingadmission.CodeInsufficientCredit, decode(t, rec).Billing.Code)
		require.Empty(t, r.attempts.all(), "a refused free admission writes no row")
	}

	// Frozen: the freeze response, in the free column as well as the paid one.
	{
		peer := newPeer()
		peer.statusCode = billingcontract.SubjectStatusFrozen
		r := buildRig(t, peer, billing.CeilingAuthority)
		r.mount("/chat", chatRequest(freeModel), nil)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Equal(t, billingadmission.CodeBillingFrozen, decode(t, rec).Billing.Code)
	}

	// No lease at all: 503, never an optimistic free admission (AT-5).
	{
		peer := newPeer()
		peer.omitLease = true
		r := buildRig(t, peer, billing.CeilingAuthority)
		r.mount("/chat", chatRequest(freeModel), nil)

		rec := r.post(t, "/chat")
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	}
}

// TestRow_UnenrolledIsLegacyBehaviourAndWritesAShadowAttempt is plan §4.7 row 1.
// The attempt row is what makes the soak measurable; the 200 is what makes it a
// soak rather than a rollout.
func TestRow_UnenrolledIsLegacyBehaviourAndWritesAShadowAttempt(t *testing.T) {
	peer := newPeer()
	// Billing reports the org as DISABLED — it is not enrolled.
	peer.mode = billingattempt.ModeDisabled
	r := buildRig(t, peer, billing.CeilingShadow)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, contacted)
	require.Zero(t, r.peer.authorizes)
	require.Empty(t, r.attempts.all(),
		"a DISABLED org writes no attempt at all — the ceiling never PROMOTES an org billing has not enrolled")

	// And an org billing reports as ENFORCED is capped at SHADOW by the process
	// ceiling, which IS the soak: an observation attempt, no hold, no charge.
	peer.mode = billingattempt.ModeEnforced
	r2 := buildRig(t, peer, billing.CeilingShadow)
	contacted2 := false
	r2.mount("/chat", chatRequest(paidModel), &contacted2)

	rec2 := r2.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec2.Code, "body: %s", rec2.Body.String())
	require.True(t, contacted2)
	require.Zero(t, r2.peer.authorizes, "SHADOW never takes a hold")

	rows := r2.attempts.all()
	require.Len(t, rows, 1, "SHADOW writes the observation attempt")
	require.Equal(t, billingcontract.AdmissionShadow, rows[0].AdmissionKind)
	require.Nil(t, rows[0].ChargeEventID)
	require.Equal(t, billingattempt.ModeShadow, rows[0].BillingMode,
		"the row records the mode it was ADMITTED under, not the one billing reported")
}

// TestRow_DisabledCeilingContactsNothingAtAll is the default deployment, and the
// p99 property that keeps billing free for everyone who has not enabled it.
func TestRow_DisabledCeilingContactsNothingAtAll(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingDisabled)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, contacted)
	require.Zero(t, r.peer.statuses, "no status read")
	require.Zero(t, r.peer.authorizes, "no authorize")
	require.Empty(t, r.attempts.all(), "no attempt row")

	// The execution id is minted ANYWAY. The schema drops the interim
	// proxy-request_id uniqueness guard on the strength of it being present on
	// every inference row, in every deployment.
	var body struct {
		ExecutionID string `json:"execution_id"`
	}
	require.NoError(t, decodeInto(rec.Body.Bytes(), &body))
	require.NotEmpty(t, body.ExecutionID)
	require.NotEqual(t, "00000000-0000-0000-0000-000000000000", body.ExecutionID)
}

// TestRow_UnbillableShapeIs422 is AZ-27, driven through a real request. The
// unpriced model is ABSENT from the catalog, which is what "nobody has priced
// this" looks like — as distinct from the free model, which is priced at zero.
func TestRow_UnbillableShapeIs422(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(unpricedModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted)
	require.Zero(t, r.peer.authorizes, "refused before any hold (AZ-27)")
	require.Empty(t, r.attempts.all(), "and before any row")

	env := decode(t, rec)
	require.Equal(t, billingcontract.CodeNotSafelyBillable, env.Billing.Code)
	require.False(t, env.Billing.Retryable)
	require.Empty(t, env.Billing.TopUpURL, "a 422 is not fixed by adding funds")
	require.Contains(t, env.Message, "cannot be safely priced")
	require.Contains(t, env.Message, "no usable price",
		"the 422 detail IS returned for this code: an unactionable 422 is a support ticket")
}

// TestRow_UnboundPrincipal is plan §4.7's "legacy unbound key" row: free only,
// excluded from enrollment. A paid request nobody can be billed for is not
// admissible, and the code says what is true — the principal's provisioning is
// incomplete, and it is worth retrying.
//
// THE CEILING IS A COLUMN OF THE TABLE, because unattributable() documents three
// answers and the third is independent of free/paid: under the SHADOW ceiling a
// paid request from an unbound principal PROCEEDS, unbilled, with no attempt row
// and no hold. An observation soak must not become an outage — 503-ing every
// request from a user with no organization would take the deployment down in
// order to collect data about the outage. Without this row the table pinned only
// the AUTHORITY column, and the SHADOW answer could have drifted to a refusal
// with nothing failing.
func TestRow_UnboundPrincipal(t *testing.T) {
	for name, tc := range map[string]struct {
		ceiling    billing.ModeCeiling
		model      string
		wantStatus int
		wantCode   string
	}{
		"AUTHORITY: a paid model is refused 503 principal_provisioning": {
			billing.CeilingAuthority, paidModel, http.StatusServiceUnavailable, "principal_provisioning",
		},
		"AUTHORITY: a free model is served, unbilled": {
			billing.CeilingAuthority, freeModel, http.StatusOK, "",
		},
		"SHADOW: a paid model is served, unbilled — the soak is not an outage": {
			billing.CeilingShadow, paidModel, http.StatusOK, "",
		},
		"SHADOW: a free model is served, unbilled": {
			billing.CeilingShadow, freeModel, http.StatusOK, "",
		},
	} {
		r := buildRigUnbound(t, newPeer(), tc.ceiling)
		contacted := false
		r.mount("/chat", chatRequest(tc.model), &contacted)

		rec := r.post(t, "/chat")
		require.Equalf(t, tc.wantStatus, rec.Code, "%s: body %s", name, rec.Body.String())
		if tc.wantCode == "" {
			require.Truef(t, contacted, "%s", name)
			require.Emptyf(t, r.attempts.all(),
				"%s: there is no subject to attribute an attempt to", name)
			require.Zerof(t, r.peer.authorizes,
				"%s: unbilled means no hold was taken on the billing side either", name)
			continue
		}
		require.Falsef(t, contacted, "%s", name)
		require.Equalf(t, tc.wantCode, decode(t, rec).Billing.Code, "%s", name)
	}
}

// ── C1: the payer is the signed claim ──────────────────────────────────────

// TestC1_ThePayerIsTheSignedClaimNeverTheNumericOrg is the plan §3 C1 pin on the
// SPEND path (contract BS-3 / PB-8 / PB-9).
//
// # The identity being driven
//
// The unbound rows carry `organization_id = 42` and NO
// `tokamak.billing.subject_id`, which is not a contrived shape — it is exactly
// what auth emits once a user is no longer an admissible payer for their active
// org. `users.active_organization_id` is an ordinary FK with no membership
// invariant and survives the removal (membership_sync.go does not clear it), so
// auth's admissibility subquery answers an EMPTY SUBJECT and deliberately leaves
// the numeric claim alone: that claim is the RBAC/analytics scope, and narrowing
// it would change authorization rather than billing.
//
// # What the fallback did
//
// Core used to translate that numeric claim into a subject and debit the wallet
// it named, on the one path with no RBAC check to catch it — for every completion,
// indefinitely. Meanwhile the SAME credential on `GET /v1/billing/credits` was
// refused 503 `principal_provisioning` by billing's own resolver: the money
// service refused to name the payer while core charged it.
//
// # Why the free row is served rather than refused
//
// PB-3 and plan §4.7 make an unbound principal FREE-MODELS-ONLY, not unusable
// (`BindingAdmitsFreeInference(legacy_unbound)` is true, and `pending_org` is the
// state that is unusable — the two must not be conflated, PB-12). Nothing in
// either arm debits a wallet, which is the property that closes the hole; the
// difference between the arms is only whether an unattributable request is served
// for nothing or refused.
//
// The resolver is wired throughout this suite to answer a subject NOBODY's peer
// knows (fixedSubject / resolverSubject), so a regression that puts the
// translation back on the payer path fails here and in every other row.
func TestC1_ThePayerIsTheSignedClaimNeverTheNumericOrg(t *testing.T) {
	for name, tc := range map[string]struct {
		subjectClaim string
		model        string
		wantStatus   int
		wantCode     string
		wantContact  bool
		wantAttempt  bool
	}{
		// The defect, on the path that costs money: a paid completion from a
		// credential auth has ruled out as a payer.
		"an org id with no payer claim refuses a paid request": {
			subjectClaim: "", model: paidModel,
			wantStatus: http.StatusServiceUnavailable, wantCode: "principal_provisioning",
		},
		// A whitespace-only claim is not a claim. BS-2 makes the subject opaque and
		// case-sensitive, so the only legal normalisation is "trim, then require
		// non-empty" — anything else validates one string and bills another.
		"a whitespace payer claim refuses a paid request": {
			subjectClaim: "   ", model: paidModel,
			wantStatus: http.StatusServiceUnavailable, wantCode: "principal_provisioning",
		},
		"an org id with no payer claim still serves a free request, unbilled": {
			subjectClaim: "", model: freeModel,
			wantStatus: http.StatusOK, wantContact: true,
		},
		// The happy path, and it is the other half of the pin: the wallet that gets
		// charged is the one the CLAIM names.
		"a signed payer claim is charged": {
			subjectClaim: testSubject, model: paidModel,
			wantStatus: http.StatusOK, wantContact: true, wantAttempt: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := buildRig(t, newPeer(), billing.CeilingAuthority)
			contacted := false
			r.subjectClaim = tc.subjectClaim
			r.mount("/chat", chatRequest(tc.model), &contacted)

			rec := r.post(t, "/chat")
			require.Equal(t, tc.wantStatus, rec.Code, "body: %s", rec.Body.String())
			require.Equal(t, tc.wantContact, contacted,
				"whether the provider was contacted")
			if tc.wantCode != "" {
				require.Equal(t, tc.wantCode, decode(t, rec).Billing.Code,
					"503 principal_provisioning is the answer billing's own resolver already "+
						"gives this credential; it is deliberately not a 402 (AZ-31) — the "+
						"customer has no balance problem")
			}

			rows := r.attempts.all()
			if !tc.wantAttempt {
				require.Empty(t, rows,
					"there is no subject to attribute an attempt to, and Attempt.Validate "+
						"would refuse one without it")
				require.Zero(t, r.peer.authorizes,
					"NO WALLET IS TOUCHED. An unattributable request must not reach billing "+
						"under a subject core invented for it")
				return
			}
			require.Len(t, rows, 1)
			require.Equal(t, testSubject, rows[0].BillingSubjectID,
				"the attempt is keyed on the signed claim")
			require.NotEqual(t, resolverSubject, rows[0].BillingSubjectID,
				"the org-id -> subject translation decided the payer; that is the C1 defect")
		})
	}
}

// TestC1_AnUnboundPrincipalStillTakesItsUsageLimitReservation.
//
// PB-3 exempts an unbound principal from BILLING, not from usage policy, and the
// exemption is the whole reason this needs its own assertion: an unattributable
// request writes no attempt row, so there is nothing in the money tables to show
// that a request happened at all. If the reservation were skipped with it,
// "arrange to have no payer claim" would be a documented way to bypass every
// usage limit in the deployment.
func TestC1_AnUnboundPrincipalStillTakesItsUsageLimitReservation(t *testing.T) {
	limits := &countingLimits{}
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority,
		rigOpts{Unbound: true, Limits: limits})
	contacted := false
	r.mount("/chat", chatRequest(freeModel), &contacted)

	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	require.True(t, contacted)
	require.Equal(t, 1, limits.reserves,
		"an unbound principal is exempt from BILLING, not from usage limits")
	require.Empty(t, r.attempts.all(), "and still writes no attempt row")
}

// ── Review fixes, each pinned by the sequence it broke ──────────

// TestReview_AnInjectedOutputBoundIsAPPLIEDToTheOutboundRequest.
//
// The defect: an absent max_tokens was priced at the injected 4096 default, but
// the flag producers branched on was true only for a CLAMP — so the request went
// upstream with no limit and the provider could generate up to its native maximum
// while the hold covered 4096. rated_actual then exceeds authorized_amount on
// essentially every such request.
func TestReview_AnInjectedOutputBoundIsAppliedToTheOutboundRequest(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	var applied int64
	var mustApply bool
	r.engine.POST("/chat", func(c *gin.Context) {
		setPrincipal(c)
		// The caller declares NO output limit, which is the case the injection
		// covers.
		req := chatRequest(paidModel)(c)
		req.Units.MaxOutputTokens = nil
		ticket, err := r.gate.Admit(c.Request.Context(), c, req)
		require.NoError(t, err)
		applied, mustApply = ticket.ClampMaxOutputTokens()
		c.Status(http.StatusOK)
	})

	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	require.True(t, mustApply,
		"an INJECTED bound must be applied to the outbound request; the ceiling was computed "+
			"for it, so not sending it lets the provider exceed the hold")
	require.Equal(t, int64(4096), applied)
}

// TestReview_ChoiceMultiplicityIsPricedAndClamped. `n` multiplies the billable
// output: one request, n completions, each up to max_tokens, all billed. Omitting
// it authorized one completion's worth for a request that could be rated for n.
func TestReview_ChoiceMultiplicityIsPricedAndClamped(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.engine.POST("/chat", func(c *gin.Context) {
		setPrincipal(c)
		req := chatRequest(paidModel)(c)
		req.Units.Choices = 4
		_, err := r.gate.Admit(c.Request.Context(), c, req)
		require.NoError(t, err)
		c.Status(http.StatusOK)
	})
	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	// One choice would be 0.06444 (1000 prompt at $3/M + 4096 output at $15/M).
	// Four choices multiply only the OUTPUT side: 0.003 + 4*0.06144 = 0.24876.
	require.Equal(t, "0.248760000000", rows[0].AuthorizedAmount.StringFixed(12))
}

// TestReview_AnAbsentPriceLineIsUnboundableNotFree.
//
// The defect: "at least one relevant line exists" was treated as sufficient, so a
// catalog with a completion line and no prompt line priced the whole input side at
// zero — and for a 200k-token context that is most of the bill, lost on every
// request. A model that is genuinely free carries explicit zero lines.
func TestReview_AnAbsentPriceLineIsUnboundableNotFree(t *testing.T) {
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{})
	r.gate = rebuildGateWithCatalog(t, r, memCatalog{entries: map[string]pricing.Catalog{
		paidModel: {
			// Output priced, INPUT not priced at all.
			Lines:               []domainmodel.PriceLine{line(domainmodel.Per1KCompletionTokens, 15000)},
			MaxCompletionTokens: 8192,
		},
	}})
	r.mount("/chat", chatRequest(paidModel), nil)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, decode(t, rec).Message, "per_1k_prompt_tokens")
	require.Empty(t, r.attempts.all())
}

// TestReview_ACatalogReadFailureIsRetryableNotA422.
//
// The defect: a database failure was indistinguishable from an unpriced model, so
// an outage answered a NON-retryable "your request shape is unbillable" — and
// cached it, so the outage outlived itself.
func TestReview_ACatalogReadFailureIsRetryableNotA422(t *testing.T) {
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{})
	r.gate = rebuildGateWithCatalog(t, r, memCatalog{err: errors.New("statement timeout")})
	r.mount("/chat", chatRequest(paidModel), nil)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	env := decode(t, rec)
	require.Equal(t, billingadmission.CodeBillingUnavailable, env.Billing.Code)
	require.True(t, env.Billing.Retryable)
}

// TestReview_AnUnenrolledOrgStillReservesItsUsageLimit.
//
// The defect: the coordinator's per-org DISABLED branch returns before it opens
// its transaction, so it reserves nothing — and the gate's own bypass only ran
// when billing was off PROCESS-wide. An enabled deployment serving an org billing
// reported as DISABLED fell between the two, silently disabling usage limits for
// every unenrolled org, which in a staged rollout is most of them.
func TestReview_AnUnenrolledOrgStillReservesItsUsageLimit(t *testing.T) {
	peer := newPeer()
	peer.mode = billingattempt.ModeDisabled
	limits := &countingLimits{}
	r := buildRigWith(t, peer, billing.CeilingAuthority, rigOpts{Limits: limits})
	r.mount("/chat", chatRequest(paidModel), nil)

	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	require.Equal(t, 1, limits.reserves,
		"an org billing has not enrolled is exempt from BILLING, not from usage limits")
	require.Empty(t, r.attempts.all(), "and still writes no attempt row")
}

// TestReview_AMissingIdentityIsNotAnUnboundPrincipal.
//
// The defect this row guards against, in its original form: every
// subject-resolution failure took the plan §4.7 "legacy unbound key: free only"
// exemption, so a transient organization-store error served a free request
// without ever consulting the status lease — and the principal may have been
// perfectly well bound to a frozen or indebted org.
//
// After C1 the payer is read from the signed claim, so a lookup failure cannot
// happen on that path at all. The distinction the gate must still not collapse is
// the surviving one: a request with NO VERIFIED PRINCIPAL is a wiring or
// middleware failure, not a statement about a credential, and it must fail closed
// with `billing_unavailable` rather than borrow the free-models-only exemption.
func TestReview_AMissingIdentityIsNotAnUnboundPrincipal(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	contacted := false
	// Deliberately NO contract.SetAuthorizedRequest: the producer runs without the
	// gateway-JWT middleware ever having populated an identity.
	r.engine.POST("/chat", func(c *gin.Context) {
		_, err := r.gate.Admit(c.Request.Context(), c, chatRequest(freeModel)(c))
		require.Error(t, err)
		if creditgate.WriteAdmissionRefusal(c, err) {
			return
		}
		contacted = true
		c.Status(http.StatusOK)
	})

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted,
		"a free request with no verified principal must not be served: the caller may be "+
			"bound to a frozen or indebted subject")
	require.Equal(t, billingadmission.CodeBillingUnavailable, decode(t, rec).Billing.Code,
		"a missing identity is an unknown, and an unknown is never the PB-3 exemption")
}

// TestReview_AGateInfrastructureFailureIs503NotASyntheticSuccess.
//
// The defect: the producers' error ladders have no branch for "the gate failed",
// and what they do with an unrecognised error is worse than dropping it — the chat
// route answers 200 with a synthetic assistant message and the messages route
// returns having written nothing. A database failure while inserting the attempt
// row would have been delivered to the customer as model output.
func TestReview_AGateInfrastructureFailureIs503NotASyntheticSuccess(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.engine.POST("/chat", func(c *gin.Context) {
		setPrincipal(c)
		// A request with NO classification is an internal error, not a refusal —
		// exactly the shape that used to escape as a bare error.
		req := chatRequest(paidModel)(c)
		req.Classification = billingroute.Classification{}
		_, err := r.gate.Admit(c.Request.Context(), c, req)
		require.Error(t, err)
		refusal, ok := creditgate.Refused(err)
		require.True(t, ok,
			"every error leaving Admit must be renderable, or a producer's ladder turns it "+
				"into a fabricated success")
		require.Equal(t, http.StatusServiceUnavailable, refusal.HTTPStatus)
		creditgate.WriteAdmissionRefusal(c, err)
	})

	require.Equal(t, http.StatusServiceUnavailable, r.post(t, "/chat").Code)
}

// TestReview_PausedClosedIsNotPromotedToShadowByTheCeiling.
//
// The defect: CeilingShadow mapped every non-DISABLED mode to SHADOW, including
// PAUSED_CLOSED — so an operator who pulled the rollback brake would find paid
// traffic still flowing, and flowing for free.
func TestReview_PausedClosedIsNotPromotedToShadowByTheCeiling(t *testing.T) {
	peer := newPeer()
	peer.mode = billingattempt.ModePausedClosed
	r := buildRig(t, peer, billing.CeilingShadow)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted, "the rollback state refuses new paid admission in every ceiling")
}

// TestReview_AStatusAnswerAboutAnotherSubjectIsRefused.
//
// The defect: the response's billing_subject_id was ignored and the lease's
// subject overwritten with the requested one, so any misrouting turned into an
// authorization — org A's request answered with org B's OK status.
func TestReview_AStatusAnswerAboutAnotherSubjectIsRefused(t *testing.T) {
	peer := newPeer()
	peer.answerAboutSubject = "org_00000000000000ff"
	r := buildRig(t, peer, billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(freeModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted)
}

// TestRow_PausedClosedDrainsRatherThanServes is the rollback state: no new paid
// admission, and free traffic tolerated on the last-known non-frozen status so a
// rollback does not become a second outage.
func TestRow_PausedClosedDrainsRatherThanServes(t *testing.T) {
	peer := newPeer()
	peer.mode = billingattempt.ModePausedClosed
	r := buildRig(t, peer, billing.CeilingAuthority)
	r.mount("/chat", chatRequest(paidModel), nil)
	r.mount("/chat-free", chatRequest(freeModel), nil)

	paid := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, paid.Code,
		"no new paid admission while draining, and 503 rather than 402 because the balance is not the reason")
	require.Contains(t, decode(t, paid).Billing.Code, "billing_unavailable")

	free := r.post(t, "/chat-free")
	require.Equal(t, http.StatusOK, free.Code,
		"free traffic keeps flowing on a valid lease")
}

// TestRow_BreakerTrippedRefusesAdmission drives the AZ-29 breaker through the
// gate rather than through the coordinator's port directly, so the whole chain —
// the trip API, the durable state, the adapter, the coordinator, the writer —
// is what is asserted.
func TestRow_BreakerTrippedRefusesAdmission(t *testing.T) {
	r := buildRigWithBreaker(t, newPeer(), billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	// Not tripped: served.
	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	require.True(t, contacted)

	// The C2 caller trips it. In C1 the trip is exercised through the same API C2
	// will call from the settlement path, which is what makes the mechanism live
	// rather than latent.
	pricingVersion := r.attempts.all()[0].PricingVersion
	_, err := r.breaker.Trip(context.Background(), breakerKeyFor(pricingVersion),
		mustDecimal("0.25"), "rated 0.31 against a 0.06 ceiling")
	require.NoError(t, err)

	contacted = false
	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	require.False(t, contacted, "a tripped pricing version must fail closed")
	require.Contains(t, decode(t, rec).Message, "not a statement about your balance")

	// A review clears it and admissions resume.
	cleared, err := r.breaker.Clear(context.Background(), breakerKeyFor(pricingVersion), "ops@example.com")
	require.NoError(t, err)
	require.True(t, cleared)
	r.breaker.Invalidate()

	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
}

// TestRow_ExposureCapsRefuseWith503 drives both per-subject caps through a real
// request.
func TestRow_ExposureCapsRefuseWith503(t *testing.T) {
	r := buildRigWithCaps(t, newPeer(), billingadmission.Config{
		MaxRequestDuration:     2 * time.Minute,
		ClockSkewAllowance:     30 * time.Second,
		EvidenceWindow:         time.Hour,
		StatusLeaseMaxLifetime: time.Minute,
		MaxInFlightPerSubject:  2,
	})
	r.mount("/chat", chatRequest(paidModel), nil)

	// Two admissions fill the cap; the third is refused. The exposure is read from
	// the ROWS, so the cap is filled by real un-settled attempts rather than by a
	// counter a test poked.
	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)
	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, decode(t, rec).Billing.Code, "billing_unavailable")
	require.Equal(t, "5", rec.Header().Get("Retry-After"),
		"the cap clears by itself as attempts settle, so the client is told to retry")
}

// TestRow_TheGrantMustBeUsableOrTheAdmissionFailsClosed. A grant core cannot
// check is not a grant: every settlement is validated against the frozen ceiling
// (AT-20), so proceeding on an unverifiable one would validate against a figure
// nobody agreed on.
func TestRow_TheGrantMustBeUsableOrTheAdmissionFailsClosed(t *testing.T) {
	for name, script := range map[string]func(*billingPeer){
		// The requirement C0 declared on the peer and B2 does not yet satisfy.
		"no currency on the grant": func(p *billingPeer) { p.omitCurrency = true },
	} {
		peer := newPeer()
		script(peer)
		r := buildRig(t, peer, billing.CeilingAuthority)
		contacted := false
		r.mount("/chat", chatRequest(paidModel), &contacted)

		rec := r.post(t, "/chat")
		require.Equalf(t, http.StatusServiceUnavailable, rec.Code, "%s: body %s", name, rec.Body.String())
		require.Falsef(t, contacted, "%s", name)
		require.Equalf(t, 1, r.peer.cancels,
			"%s: the hold this answer may have created is released", name)
	}
}

// TestRow_TheGrantMayArriveAsReservedRatherThanAuthorizedAmount is the other half
// of the B2 reconciliation: the billing service reports the ceiling it reserved as
// `reserved`, and a client that read only `authorized_amount` would refuse every
// grant as unusable and 503 every ENFORCED admission.
func TestRow_TheGrantMayArriveAsReservedRatherThanAuthorizedAmount(t *testing.T) {
	peer := newPeer()
	peer.reserveOnly = true
	r := buildRig(t, peer, billing.CeilingAuthority)
	contacted := false
	r.mount("/chat", chatRequest(paidModel), &contacted)

	rec := r.post(t, "/chat")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, contacted)
	require.Zero(t, r.peer.cancels)
}

// ── The five producers ──────────────────────────────────────────────────────

// TestEveryProducerIsClassifiedAndGatesUnderItsOwnProducerKey.
//
// The four dialect routes plus passthrough and image, each driven through its OWN
// classification and dialect. A producer wired with another's classification
// fails here: the attempt row records route_producer, and the assertion is that
// each request lands on its own.
func TestEveryProducerIsClassifiedAndGatesUnderItsOwnProducerKey(t *testing.T) {
	type producer struct {
		name  string
		build func(*gin.Context) creditgate.Request
		want  billingroute.Producer
	}
	producers := []producer{
		{"chat", chatRequest(paidModel), billingroute.ProducerChatCompletions},
		{"messages", dialectRequest("POST", "/v1/messages",
			billingceiling.DialectAnthropicMessages, paidModel), billingroute.ProducerMessages},
		{"responses", dialectRequest("POST", "/v1/responses",
			billingceiling.DialectOpenAIResponses, paidModel), billingroute.ProducerResponses},
		{"passthrough", producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel), billingroute.ProducerPassthrough},
		{"image generations", imageRequest(billingroute.ProducerImageGeneration),
			billingroute.ProducerImageGeneration},
		{"image edits", imageRequest(billingroute.ProducerImageEdit),
			billingroute.ProducerImageEdit},
	}

	for _, p := range producers {
		r := buildRig(t, newPeer(), billing.CeilingAuthority)
		contacted := false
		r.mount("/p", p.build, &contacted)

		rec := r.post(t, "/p")
		require.Equalf(t, http.StatusOK, rec.Code, "%s: body %s", p.name, rec.Body.String())
		require.Truef(t, contacted, "%s", p.name)

		rows := r.attempts.all()
		require.Lenf(t, rows, 1, "%s", p.name)
		require.Equalf(t, p.want, rows[0].RouteProducer,
			"%s must admit under its own producer key, not another's", p.name)
		require.Equalf(t, billingcontract.AdmissionCreditAuthorized, rows[0].AdmissionKind, "%s", p.name)
		require.NotNilf(t, rows[0].AuthorizedAmount, "%s", p.name)
		require.Truef(t, rows[0].AuthorizedAmount.IsPositive(),
			"%s: a ceiling that bounds nothing must never be frozen", p.name)
	}
}

// TestPassthroughCannotBeAdmittedWithoutACatalogCap. Passthrough is the one
// dialect that may not have a limit injected, so a model with no declared
// max_completion_tokens is 422 rather than admitted unbounded.
func TestPassthroughCannotBeAdmittedWithoutACatalogCap(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, imageModel)(nil)
		return req
	}, nil)

	rec := r.post(t, "/p")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
}

// TestChoicesAreClampedWhereTheRequestCanBeRewritten.
//
// The translating dialects build their own outbound request, so an over-large `n`
// is reduced to the cap and the ceiling is computed on the reduced number. The
// caller gets fewer completions than they asked for, which is a result they can
// act on; the ceiling and the outbound request agree, which is what AZ-27 needs.
func TestChoicesAreClampedWhereTheRequestCanBeRewritten(t *testing.T) {
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{MaxChoices: 2})

	var applied int64
	r.engine.POST("/chat", func(c *gin.Context) {
		setPrincipal(c)
		req := chatRequest(paidModel)(c)
		req.Units.Choices = 40
		ticket, err := r.gate.Admit(c.Request.Context(), c, req)
		require.NoError(t, err)
		clamped, ok := ticket.ClampChoices()
		require.True(t, ok, "an ENFORCED admission must report the count it priced")
		applied = clamped
		c.Status(http.StatusOK)
	})
	require.Equal(t, http.StatusOK, r.post(t, "/chat").Code)

	// The clamp has to reach the OUTBOUND request, not just the price: a ceiling
	// for 2 completions on a request that still asks for 40 is the overage this
	// whole mechanism exists to prevent.
	require.Equal(t, int64(2), applied)

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	// 0.003 prompt + 2 * 0.06144 output.
	require.Equal(t, "0.125880000000", rows[0].AuthorizedAmount.StringFixed(12))
}

// TestPassthroughChoicesOverTheCapAreRefusedRatherThanClamped.
//
// Passthrough is the one producer that cannot reduce `n`: the bytes are the
// customer's and go out unchanged, so clamping the ceiling while forwarding the
// original count would authorize 2 completions for a request that returns 40.
// Pricing all 40 is the unbounded cost AZ-27 forbids. The only honest answer left
// is 422 — and it must be the SAME refusal envelope as any other unbillable shape.
func TestPassthroughChoicesOverTheCapAreRefusedRatherThanClamped(t *testing.T) {
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{MaxChoices: 2})
	contacted := false
	r.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel)(nil)
		req.Units.Choices = 40
		req.RefuseChoicesAboveCap = true
		return req
	}, &contacted)

	rec := r.post(t, "/p")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), billingcontract.CodeNotSafelyBillable)
	require.False(t, contacted, "a refused request must never reach the provider")
	// Refused BEFORE any attempt row: there is no admission to compensate, and no
	// authorization was asked for.
	require.Empty(t, r.attempts.all())
	require.Zero(t, r.peer.authorizes)
}

// TestPassthroughChoicesOverTheCapStillServeAnUnchargedOrg.
//
// The over-cap `n` is reported as an unboundable QUOTE rather than refused in the
// gate, and this is the row that difference exists for. A SHADOW or unenrolled org
// is observed and never charged, so there is nothing for a bound to protect —
// refusing it would turn a billing-side cap into an outage for the orgs billing
// has explicitly not switched on, which is precisely what plan §9's soak forbids.
func TestPassthroughChoicesOverTheCapStillServeAnUnchargedOrg(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    billingattempt.Mode
		ceiling billing.ModeCeiling
	}{
		{"unenrolled", billingattempt.ModeDisabled, billing.CeilingShadow},
		{"shadow", billingattempt.ModeEnforced, billing.CeilingShadow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newPeer()
			peer.mode = tc.mode
			r := buildRigWith(t, peer, tc.ceiling, rigOpts{MaxChoices: 2})
			contacted := false
			r.mount("/p", func(*gin.Context) creditgate.Request {
				req := producerRequest(billingroute.ProducerPassthrough,
					billingceiling.DialectPassthrough, paidModel)(nil)
				req.Units.Choices = 40
				req.RefuseChoicesAboveCap = true
				return req
			}, &contacted)

			rec := r.post(t, "/p")
			require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
			require.True(t, contacted)
			require.Zero(t, r.peer.authorizes, "an unbounded shape must never take a hold")
		})
	}
}

// TestPassthroughChoicesAtOrUnderTheCapAreAdmittedAndPricedInFull. The refusal is
// a bound, not a ban: at the cap the request is served, and the ceiling covers
// every completion it can return — because passthrough cannot reduce the count,
// pricing one completion's worth would be the under-bound the refusal exists to
// avoid.
func TestPassthroughChoicesAtOrUnderTheCapAreAdmittedAndPricedInFull(t *testing.T) {
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{MaxChoices: 2})
	contacted := false
	r.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel)(nil)
		req.Units.Choices = 2
		req.RefuseChoicesAboveCap = true
		return req
	}, &contacted)

	rec := r.post(t, "/p")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, contacted)

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	// EXACT, not merely positive. Passthrough may inject nothing, so its output
	// bound is the catalog's own max_completion_tokens (8192 for paidModel), and the
	// prompt is the 1000 tokens producerRequest declares. At $3/M prompt and $15/M
	// completion: 0.003 + 2 * (8192 * 15/1e6) = 0.003 + 0.24576 = 0.24876.
	//
	// The multiplication is the assertion. A ceiling that validated the count
	// against the cap but priced one completion would be 0.12588 — the exact
	// under-bound this row exists to catch — and "is positive" would not tell them
	// apart.
	require.Equal(t, "0.248760000000", rows[0].AuthorizedAmount.StringFixed(12))

	// One completion, same everything else: exactly the single-completion figure.
	r2 := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{MaxChoices: 2})
	r2.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel)(nil)
		req.Units.Choices = 1
		req.RefuseChoicesAboveCap = true
		return req
	}, nil)
	require.Equal(t, http.StatusOK, r2.post(t, "/p").Code)
	require.Equal(t, "0.125880000000", r2.attempts.all()[0].AuthorizedAmount.StringFixed(12))
}

// TestPassthroughUnboundableReasonRefusesACreditAuthorizedAdmission.
//
// The producer sometimes knows something the ceiling cannot see. Passthrough
// reads cost-bearing fields out of a body the gate never receives, and a field
// that is PRESENT but undecodable — `"max_tokens": "512"`, which some clients
// send — is positive evidence that the request declares a bound this layer cannot
// compute, while the bytes carrying it go out unchanged. Treating that as "no
// limit declared" priced it at the catalog cap and hoped.
func TestPassthroughUnboundableReasonRefusesACreditAuthorizedAdmission(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	contacted := false
	r.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel)(nil)
		req.UnboundableReason = "the request's \"max_tokens\" field could not be read as a number"
		return req
	}, &contacted)

	rec := r.post(t, "/p")
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, "body: %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), billingcontract.CodeNotSafelyBillable)
	require.False(t, contacted)
	require.Zero(t, r.peer.authorizes)

	// And it is a QUOTE, not a gate refusal, so an org that is never charged is
	// still served — same reasoning as the over-cap choice count.
	peer := newPeer()
	peer.mode = billingattempt.ModeShadow
	shadow := buildRig(t, peer, billing.CeilingShadow)
	shadowContacted := false
	shadow.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, paidModel)(nil)
		req.UnboundableReason = "the request's \"n\" field could not be read as a number"
		return req
	}, &shadowContacted)
	require.Equal(t, http.StatusOK, shadow.post(t, "/p").Code)
	require.True(t, shadowContacted)
}

// TestAFreeCatalogIsNotMadeUnboundableByACap.
//
// The three-way quote outcome earning its keep. When the catalog prices every
// unit this request consumes at ZERO, there is no amount for a bound to bound —
// so a cap on the billable count has nothing to protect, and overriding the quote
// would turn a genuinely free row into a 422. "Priced at zero" and "priced by
// nobody" produce the same number and must not produce the same decision.
func TestAFreeCatalogIsNotMadeUnboundableByACap(t *testing.T) {
	// freeModel is priced at explicit ZEROS in the shared catalog — that is what
	// makes it free rather than unpriced.
	r := buildRigWith(t, newPeer(), billing.CeilingAuthority, rigOpts{MaxChoices: 2})
	contacted := false
	r.mount("/p", func(*gin.Context) creditgate.Request {
		req := producerRequest(billingroute.ProducerPassthrough,
			billingceiling.DialectPassthrough, freeModel)(nil)
		req.Units.Choices = 40
		req.RefuseChoicesAboveCap = true
		return req
	}, &contacted)

	rec := r.post(t, "/p")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	require.True(t, contacted)

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	require.Equal(t, billingcontract.AdmissionFreeStatusApproved, rows[0].AdmissionKind,
		"a catalog that prices every consumed unit at zero admits free, cap or no cap")
	require.Nil(t, rows[0].AuthorizedAmount, "AT-12: a free admission freezes no ceiling")
	require.Zero(t, r.peer.authorizes, "AT-4: a free admission is never debited")
}

// TestImageCountIsClampedRatherThanRefused. /v1/images/* validates nothing about
// `n` today, so an over-large count is a caller mistake rather than an attack —
// and serving the capped number is a result they can act on, where a 422 would
// tell them their request shape is unbillable when the fix is one integer.
func TestImageCountIsClampedRatherThanRefused(t *testing.T) {
	r := buildRig(t, newPeer(), billing.CeilingAuthority)
	r.mount("/img", func(*gin.Context) creditgate.Request {
		req := imageRequest(billingroute.ProducerImageGeneration)(nil)
		req.Units.Images = 500
		return req
	}, nil)

	rec := r.post(t, "/img")
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())

	rows := r.attempts.all()
	require.Len(t, rows, 1)
	// 10 images (the cap) at $0.04 each.
	require.Equal(t, "0.400000000000", rows[0].AuthorizedAmount.StringFixed(12))
}

// ── Streaming ───────────────────────────────────────────────────────────────

// TestStreamingRefusalIsWrittenBeforeTheFirstByte.
//
// The Responses streaming path gates in CreateResponse precisely because
// PrepareSSE has not run yet: a 402 written after the SSE headers are committed
// would be appended to a stream the client is already parsing, and its status
// line would be 200. This asserts the property the ordering exists to guarantee —
// that a refusal is a complete JSON response with the right status and no stream
// bytes at all.
func TestStreamingRefusalIsWrittenBeforeTheFirstByte(t *testing.T) {
	peer := newPeer()
	peer.refuseStatus = http.StatusPaymentRequired
	peer.refuseCode = billingadmission.CodeInsufficientCredit
	r := buildRig(t, peer, billing.CeilingAuthority)

	streamStarted := false
	r.engine.POST("/responses-stream", func(c *gin.Context) {
		setPrincipal(c)
		// Exactly the ordering CreateResponse uses: admit, and only then open the
		// stream.
		ticket, err := r.gate.Admit(c.Request.Context(), c,
			dialectRequest("POST", "/v1/responses",
				billingceiling.DialectOpenAIResponses, paidModel)(c))
		if err != nil {
			if creditgate.WriteAdmissionRefusal(c, err) {
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		// Past this line nothing can be written but stream frames.
		streamStarted = true
		c.Header("Content-Type", "text/event-stream")
		c.Status(http.StatusOK)
		_, _ = c.Writer.WriteString("event: response.created\ndata: {}\n\n")
		c.Writer.Flush()
		_ = ticket
	})

	rec := r.post(t, "/responses-stream")
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	require.False(t, streamStarted, "the refusal must precede the first byte")
	require.NotContains(t, rec.Body.String(), "event:", "no stream frames were emitted")
	require.NotContains(t, rec.Header().Get("Content-Type"), "event-stream")
	require.Equal(t, billingadmission.CodeInsufficientCredit, decode(t, rec).Billing.Code)
}
