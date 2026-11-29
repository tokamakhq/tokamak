package billingadmission_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingattempt"
)

// recoveryOpFor projects one authorization operation onto the reaper's
// vocabulary. Capture and Release are RESOLUTIONS: they need the fence and
// provider evidence, so they are the finalizer's work and the reaper's answer is
// "leave it alone".
func recoveryOpFor(op billingcontract.AuthorizationOp) (billingadmission.RecoveryOp, bool) {
	switch op {
	case billingcontract.OpCancel:
		return billingadmission.RecoveryCancel, true
	case billingcontract.OpStrand:
		return billingadmission.RecoveryStrand, true
	case billingcontract.OpCapture, billingcontract.OpRelease:
		return billingadmission.RecoveryFinalize, true
	default:
		return "", false
	}
}

// allowedRecoveriesByState derives, from the WHOLE lattice, the set of recovery
// ops the ADR sanctions for each attempt state.
//
// It is keyed on state rather than on crash point deliberately, and that is the
// faithful reading rather than a convenience. AT-33 requires the recovery to be
// derivable from the ROW, so every crash point that recovers at the same state
// must accept the same answer — and several states carry more than one crash
// point:
//
//   - LIMIT_RESERVED is K1 (nothing owed), K2 (Cancel), K12 (Cancel) and K13
//     (nothing owed, the hold is already a tombstone). The row cannot tell them
//     apart, which is why ADR-0002 K1's own note says the reaper "MAY send
//     Cancel harmlessly (creates a tombstone)". A Cancel is correct for all four.
//   - PROVIDER_ACCEPTED is K6/K7/K14 (a first resolution) and
//     K15-PROVIDER_ACCEPTED (Strand, then per resolution). AT-32a makes both
//     correct: STRANDED is ACTIVE with an alarm attached, not a different
//     financial state, so stranding is a precursor to the resolution rather than
//     an alternative to it.
//
// So the assertion is membership in the sanctioned set, plus the two hard
// invariants asserted separately below. A single expected value per crash point
// would be asserting something the ADR does not say.
func allowedRecoveriesByState(t *testing.T) map[billingcontract.AttemptState]map[billingadmission.RecoveryOp]bool {
	t.Helper()
	out := map[billingcontract.AttemptState]map[billingadmission.RecoveryOp]bool{}
	for _, cp := range billingcontract.CompensationLattice() {
		if cp.Recovered == billingcontract.AttemptAbsent {
			continue
		}
		if out[cp.Recovered] == nil {
			out[cp.Recovered] = map[billingadmission.RecoveryOp]bool{}
		}
		ops := cp.Compensations()
		if len(ops) == 0 {
			// Nothing is REQUIRED. RecoveryNone is obviously allowed; a Cancel is
			// too, when the state is one where non-contact is structural, because
			// Cancel over an absent or already-terminal authorization is a no-op
			// that returns the stored result (AZ-7, ADR-0002 K1's note).
			out[cp.Recovered][billingadmission.RecoveryNone] = true
			if !cp.Recovered.ProviderContactPossible() {
				out[cp.Recovered][billingadmission.RecoveryCancel] = true
			}
			continue
		}
		for _, op := range ops {
			mapped, ok := recoveryOpFor(op)
			require.True(t, ok, "crash point %s declares operation %q, which this test cannot "+
				"project onto a reaper action — the vocabulary has grown", cp.ID, op)
			out[cp.Recovered][mapped] = true
		}
	}
	return out
}

// TestRecoveryFor_MatchesTheContractLattice is the kill-matrix cross-check: for
// every crash point ADR-0002 §7 enumerates, the recovery this package derives
// from the attempt row must be one the ADR's own table sanctions for that row.
//
// Driving it from billingcontract.CompensationLattice() rather than from a local
// copy is what makes it a check instead of a restatement. If the ADR gains a
// crash point, or changes one's compensation, this test fails until the reaper is
// brought back into line — which is the only way a table in a document and a
// switch statement in Go stay the same thing.
//
// Each state is exercised at BOTH sides of its deadline, because staleness is
// part of the row (AT-9) and the two post-dispatch states legitimately answer
// differently on each side.
func TestRecoveryFor_MatchesTheContractLattice(t *testing.T) {
	allowed := allowedRecoveriesByState(t)
	require.NotEmpty(t, allowed, "the lattice must be non-empty or this test is vacuous")

	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	past := now.Add(-time.Minute)
	future := now.Add(time.Minute)

	var checked int
	for _, cp := range billingcontract.CompensationLattice() {
		if cp.Recovered == billingcontract.AttemptAbsent {
			// K0: the opening transaction never committed, so there is no row for
			// the reaper to read. Nothing to derive.
			continue
		}
		for _, phase := range []struct {
			name  string
			stale *time.Time
		}{
			{"stale", &past},
			{"in-flight", &future},
		} {
			t.Run(cp.ID+"/"+phase.name, func(t *testing.T) {
				a := &billingattempt.Attempt{
					State:         cp.Recovered,
					AdmissionKind: billingcontract.AdmissionCreditAuthorized,
					ChargeEventID: uuidPtr(),
					StaleAfter:    phase.stale,
				}
				rec, err := billingadmission.RecoveryFor(a, now)
				require.NoError(t, err,
					"every reachable attempt state must have a defined recovery (AT-33)")
				require.NotEmpty(t, rec.Why,
					"the reason is recorded on the row for the next operator")

				permitted := allowed[cp.Recovered]
				// RecoveryNone is always permitted for a row that is not yet due: the
				// reaper declining to act on a live request is not a compensation the
				// ADR forbids, it is the absence of one.
				if rec.Op == billingadmission.RecoveryNone {
					return
				}
				require.True(t, permitted[rec.Op],
					"crash point %s recovers at %s; the ADR sanctions %v for that state, so the "+
						"reaper must not do %q\n%s",
					cp.ID, cp.Recovered, sortedOps(permitted), rec.Op, cp.Note)
			})
		}
		checked++
	}
	require.GreaterOrEqual(t, checked, 15,
		"the lattice should cover every K-numbered crash point with a durable row; checked %d", checked)
}

func sortedOps(set map[billingadmission.RecoveryOp]bool) []string {
	out := make([]string, 0, len(set))
	for op := range set {
		out = append(out, string(op))
	}
	sort.Strings(out)
	return out
}

// TestRecoveryFor_CoversEveryContractState is the totality check plus the two
// hard invariants. AT-33 says the recovery must be derivable from the row alone,
// which is only true if every state the contract can produce has an answer.
func TestRecoveryFor_CoversEveryContractState(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	stale := now.Add(-time.Hour)

	for _, st := range billingcontract.AllAttemptStates() {
		for _, deadline := range []*time.Time{nil, &stale} {
			a := &billingattempt.Attempt{State: st, StaleAfter: deadline}
			rec, err := billingadmission.RecoveryFor(a, now)
			require.NoError(t, err, "state %s has no defined recovery", st)
			require.NotEmpty(t, rec.Op)

			// The pivot: a state where the provider may have been contacted must
			// never recover by cancelling (AT-8). This is the invariant a wrong
			// answer here would violate, and it is worth more than any single
			// crash-point comparison.
			if st.ProviderContactPossible() && !st.IsTerminal() {
				require.NotEqual(t, billingadmission.RecoveryCancel, rec.Op,
					"%s is post-dispatch: cancelling would assert non-contact nobody established", st)
			}
			if st.IsTerminal() {
				require.Equal(t, billingadmission.RecoveryNone, rec.Op,
					"%s is terminal and immutable (AT-I1)", st)
			}
			// And the converse: a pre-dispatch state must never strand, which would
			// retain a hold that is provably releasable.
			if !st.ProviderContactPossible() && !st.IsTerminal() {
				require.NotEqual(t, billingadmission.RecoveryStrand, rec.Op,
					"%s is pre-dispatch: stranding would retain a hold that can be released", st)
			}
		}
	}
}

// TestRecoveryFor_LiveRequestsAreLeftAlone pins the staleness gate. Without it
// the reaper either strands healthy in-flight generations — the operator-queue
// flood AT-9 warns about — or never reaches the AT-9
// PROVIDER_ACCEPTED -> UNCERTAIN edge at all, leaving a wedged row holding a
// customer's credit with no alarm on it.
func TestRecoveryFor_LiveRequestsAreLeftAlone(t *testing.T) {
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Minute)
	past := now.Add(-time.Minute)

	// The two states ADR-0002 §2 conditions on "stale".
	for _, st := range []billingcontract.AttemptState{
		billingcontract.AttemptDispatching,
		billingcontract.AttemptProviderAccepted,
	} {
		live, err := billingadmission.RecoveryFor(
			&billingattempt.Attempt{State: st, StaleAfter: &future}, now)
		require.NoError(t, err)
		require.NotEqual(t, billingadmission.RecoveryStrand, live.Op,
			"%s inside its deadline is a running request, not a crash", st)

		dead, err := billingadmission.RecoveryFor(
			&billingattempt.Attempt{State: st, StaleAfter: &past}, now)
		require.NoError(t, err)
		require.Equal(t, billingadmission.RecoveryStrand, dead.Op,
			"%s past its AT-9 deadline must be stranded so it carries an alarm", st)
		require.Equal(t, billingcontract.AttemptUncertain, dead.Target)
	}

	// SETTLING is deliberately NOT in that list. Its UNCERTAIN edge is conditioned
	// on "finalizer could not determine an outcome" — a judgement only the fence
	// holder can make — and K11's recovery is a fence takeover, not an outside
	// write. Stranding it from the reaper would be the second unfenced writer
	// AT-I11 excludes.
	for _, deadline := range []*time.Time{&past, &future} {
		rec, err := billingadmission.RecoveryFor(
			&billingattempt.Attempt{State: billingcontract.AttemptSettling, StaleAfter: deadline}, now)
		require.NoError(t, err)
		require.Equal(t, billingadmission.RecoveryFinalize, rec.Op,
			"SETTLING recovers by fence takeover on either side of the deadline (AT-23a, K11)")
	}
}

// TestRecoveryFor_UnknownStateFailsClosed: guessing would mean choosing between
// releasing a live hold and holding a customer's credit for a request that never
// ran, and neither is a choice a default is entitled to make.
func TestRecoveryFor_UnknownStateFailsClosed(t *testing.T) {
	_, err := billingadmission.RecoveryFor(
		&billingattempt.Attempt{State: "INVENTED"}, time.Now())
	require.Error(t, err)
	require.Contains(t, err.Error(), "AT-33")
}

// TestReaper_CompensatesThePreDispatchBacklog covers K1/K2: attempts whose
// admission never completed are cancelled, releasing both the hold and the
// reservation. The reservation group is read off the ROW, which is exactly why
// AT-33 requires it to live there.
func TestReaper_CompensatesThePreDispatchBacklog(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	// Admit two attempts and leave them stranded pre-admission by making the
	// ADMITTED write fail without a compensation path (cancel also fails), so the
	// rows survive for the reaper.
	h.repo.failApplyTo = billingcontract.AttemptAdmitted
	h.billing.cancelErr = errors.New("billing down")
	_, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.Len(t, h.repo.rows, 1)

	// Billing comes back and the backoff elapses.
	h.billing.cancelErr = nil
	h.clock.advance(time.Hour)

	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Cancelled)
	require.Zero(t, res.Failed)

	for _, row := range h.repo.rows {
		require.Equal(t, billingcontract.AttemptCancelled, row.State)
	}
	for _, st := range h.billing.state {
		require.Equal(t, billingcontract.AuthorizationCancelled, st)
	}
	// The reservation is cancelled TWICE — once by the failed compensation during
	// Admit (the limit side succeeded; only the billing side failed) and once by
	// the reaper's retry. That is expected and it is why LimitReserver.Cancel is
	// documented as MUST-be-idempotent: the compensation retries as a whole rather
	// than tracking which half already landed, because per-side success flags on
	// the row would be two more pieces of state that can disagree with reality.
	require.Contains(t, h.limits.cancelled, "grp-1")
	require.Len(t, h.limits.cancelled, 2,
		"a retried compensation re-cancels the side that already succeeded; Cancel is idempotent")
}

// TestReaper_RespectsTheStoredBackoff: the schedule lives on the row so a
// restart cannot forget it, and a sweep that ignored it would hammer a peer that
// is already known to be failing.
func TestReaper_RespectsTheStoredBackoff(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.repo.failApplyTo = billingcontract.AttemptAdmitted
	h.billing.cancelErr = errors.New("billing down")
	_, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)

	h.billing.cancelErr = nil
	reaper := newTestReaper(h)

	// Still inside the backoff window: the row is not even listed.
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Cancelled)
	require.Zero(t, res.Failed)

	h.clock.advance(time.Hour)
	res, err = reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Cancelled)
}

// TestReaper_StrandsStaleDispatchingAttempts covers K4/K5. It never cancels: a
// stale DISPATCHING row is a request the provider may well have served.
func TestReaper_StrandsStaleDispatchingAttempts(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))
	id := *dec.Attempt.ChargeEventID

	// Past stale_after (AT-9: max request duration plus the skew allowance).
	h.clock.advance(3 * time.Minute)

	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Stranded)
	require.Zero(t, res.Cancelled, "AT-8: a post-dispatch attempt is never cancelled")

	require.Equal(t, billingcontract.AttemptUncertain, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(id),
		"the hold is retained; STRANDED is ACTIVE with an alarm attached (AZ-1)")
}

// TestReaper_LeavesALiveProviderAcceptedAlone: inside its deadline a
// PROVIDER_ACCEPTED attempt is a running generation, and touching it would raise
// an alarm on a healthy request — and be a second unfenced writer on a row whose
// whole protection is that exactly one fence holder writes (AT-I11).
func TestReaper_LeavesALiveProviderAcceptedAlone(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.NoError(t, h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{ProviderKey: "anthropic", RequestID: ptr("r1")}, nil
		}))

	// Well inside stale_after (2m + 30s skew).
	h.clock.advance(30 * time.Second)

	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Stranded)
	require.Zero(t, res.Cancelled)
	require.Equal(t, billingcontract.AttemptProviderAccepted,
		h.repo.rows[dec.Attempt.ExecutionID].State, "the reaper must not move a live request")
}

// TestReaper_StrandsAStaleProviderAccepted is crash point K15-PROVIDER_ACCEPTED.
// Past the AT-9 deadline the hold is RETAINED and an alarm raised — the row moves
// to UNCERTAIN, which AT-11 says must carry an open alert until resolved. The
// finalizer still resolves it from the provider evidence the child record
// preserves; AT-32a is what makes stranding a precursor rather than an
// alternative.
func TestReaper_StrandsAStaleProviderAccepted(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.NoError(t, h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{ProviderKey: "anthropic", RequestID: ptr("r1")}, nil
		}))
	id := *dec.Attempt.ChargeEventID

	h.clock.advance(3 * time.Minute)

	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Stranded)
	require.Zero(t, res.Cancelled, "AT-8: post-dispatch is never cancelled")
	require.Equal(t, billingcontract.AttemptUncertain, h.repo.rows[dec.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(id))

	// The provider evidence survives the strand: it is what the finalizer
	// re-derives from (AT-13, AT-26).
	kids, err := h.repo.ListProviders(context.Background(), dec.Attempt.ExecutionID)
	require.NoError(t, err)
	require.Len(t, kids, 1)
	require.Equal(t, "r1", *kids[0].ProviderRequestID)
}

// TestReaper_UncertainIsNotSweptAgain: AT-34 gives UNCERTAIN exactly one
// resolution, and it belongs to the finalizer inside the evidence window. A
// reaper that re-stranded it would produce a second alarm for one hold.
func TestReaper_UncertainIsNotSweptAgain(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))
	require.NoError(t, h.coord.StrandAfterDispatch(context.Background(), dec.Attempt, "timeout"))

	h.clock.advance(time.Hour)
	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Stranded)
	require.Zero(t, res.Cancelled)

	rec, err := billingadmission.RecoveryFor(
		&billingattempt.Attempt{State: billingcontract.AttemptUncertain}, h.clock.Now())
	require.NoError(t, err)
	require.Equal(t, billingadmission.RecoveryFinalize, rec.Op)
}

// TestReaper_ReportsTheUncertainBacklogEveryPass discharges AT-11: UNCERTAIN is
// NOT terminal and "MUST carry an open alert until resolved".
//
// Each UNCERTAIN row is a customer's credit held on the billing side, and C0
// ships no finalizer to resolve them (that is C2). So the backlog is reported on
// EVERY pass, not only when the sweep moved something — a count that appeared
// once and then went quiet would let the backlog grow unwatched, which is the one
// outcome the number exists to prevent.
func TestReaper_ReportsTheUncertainBacklogEveryPass(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	reaper := newTestReaper(h)

	// Nothing uncertain yet.
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Uncertain)

	// Strand two attempts.
	for i := 0; i < 2; i++ {
		dec, admitErr := h.coord.Admit(context.Background(), h.admitRequest())
		require.NoError(t, admitErr)
		require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))
		require.NoError(t, h.coord.StrandAfterDispatch(context.Background(), dec.Attempt, "timeout"))
	}

	// Reported even though this pass moves nothing: the rows are UNCERTAIN, which
	// ListStale excludes, so a sweep-triggered count would never see them.
	res, err = reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Stranded)
	require.Zero(t, res.Cancelled)
	require.Equal(t, int64(2), res.Uncertain,
		"the standing UNCERTAIN backlog must be reported on every pass (AT-11)")
}

// TestStrandAfterDispatch_RefusesATerminalAttempt.
//
// ProviderContactPossible() is true for SETTLED and CANCELLED — correctly, both
// are past the dispatch boundary — so a contact check ALONE would let a settled
// attempt through and send a Strand for money already resolved. No caller can
// reach that today, which is exactly why the guard belongs in the method rather
// than in each call site.
func TestStrandAfterDispatch_RefusesATerminalAttempt(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	for _, state := range []billingcontract.AttemptState{
		billingcontract.AttemptSettled,
		billingcontract.AttemptCancelled,
	} {
		require.True(t, state.ProviderContactPossible(),
			"%s is past the dispatch boundary, so a contact check alone would admit it", state)

		a := &billingattempt.Attempt{
			ExecutionID:   uuid.New(),
			State:         state,
			AdmissionKind: billingcontract.AdmissionCreditAuthorized,
			ChargeEventID: uuidPtr(),
		}
		err := h.coord.StrandAfterDispatch(context.Background(), a, "late sweep")
		require.Error(t, err, "%s must be refused", state)
		require.Contains(t, err.Error(), "AT-I1")
		require.Empty(t, h.billing.state, "no Strand may be sent for a terminal attempt")
	}
}

// TestAbandonBeforeDispatch_RefusesATerminalAttempt: a terminal attempt has
// already been compensated or settled, and cancelling a SETTLED one would try to
// release a hold whose resolution is already recorded.
func TestAbandonBeforeDispatch_RefusesATerminalAttempt(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)

	a := &billingattempt.Attempt{
		ExecutionID:   uuid.New(),
		State:         billingcontract.AttemptSettled,
		AdmissionKind: billingcontract.AdmissionCreditAuthorized,
		ChargeEventID: uuidPtr(),
	}
	err := h.coord.AbandonBeforeDispatch(context.Background(), a,
		billingadmission.LimitReservation{}, "late rejection")
	require.Error(t, err)
	require.Contains(t, err.Error(), "AT-I1")
	require.Empty(t, h.billing.state)
}

// TestReaper_ClaimBlocksTheDispatcherRace is the interleaving that loses revenue.
//
// Compensation performs irreversible external calls — release the hold, release
// the reservation — and only then writes CANCELLED with a conditional update. A
// dispatcher can win ADMITTED -> DISPATCHING in between:
//
//	reaper:     reads ADMITTED
//	reaper:     Cancel -> the hold is RELEASED
//	dispatcher: ADMITTED -> DISPATCHING (wins)
//	dispatcher: calls the provider        <-- served with nothing reserved
//	reaper:     CANCELLED matches zero rows, gives up
//
// No ordering of the reaper's own steps fixes it: releasing last would instead
// write CANCELLED while the hold was still live, which AT-8 makes a false
// terminal statement. The fix is a claim committed BEFORE anything external, and
// a dispatcher that refuses a claimed attempt.
func TestReaper_ClaimBlocksTheDispatcherRace(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID

	// Age the attempt past the claim floor so it is genuinely eligible.
	h.clock.advance(20 * time.Minute)

	// The reaper claims and compensates it.
	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Cancelled)
	require.Equal(t, billingcontract.AuthorizationCancelled, h.billing.stateOf(chargeEventID))

	// Now a handler holding the original Decision tries to dispatch. Its in-memory
	// copy still says ADMITTED, so nothing in its own state stops it.
	stale := *dec.Attempt
	stale.State = billingcontract.AttemptAdmitted
	staleDec := dec
	staleDec.Attempt = &stale

	called := false
	err = h.coord.Dispatch(context.Background(), staleDec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			called = true
			return billingadmission.ProviderContact{}, nil
		})
	require.Error(t, err)
	require.False(t, called,
		"the provider MUST NOT be called: its hold was already released, so it would be served "+
			"with nothing reserved behind it")
}

// TestReaper_DoesNotClaimALiveAdmission is the other half of the same fix, and
// without it the claim would make things WORSE rather than better.
//
// A freshly-admitted attempt sits at ADMITTED for the microseconds between two
// writes, and its compensation_next_at is NULL — so a reaper with no minimum age
// treats every in-flight admission as abandoned, claims it, cancels its hold, and
// leaves the handler about to dispatch. A crash is only distinguishable from a
// live request by elapsed time, so elapsed time is what the claim keys on.
func TestReaper_DoesNotClaimALiveAdmission(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID

	// A reaper with the production floor: MaxRequestDuration + skew (2m30s here).
	reaper := billingadmission.NewReaper(h.coord, 10, "test-reaper", time.Minute, 0)

	// The attempt is seconds old. It is LIVE.
	h.clock.advance(2 * time.Second)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Cancelled, "a live in-flight admission must not be compensated")
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID))

	// The handler dispatches successfully, as it was always going to.
	require.NoError(t, h.coord.Dispatch(context.Background(), dec, testPlan(),
		func(context.Context, billingadmission.ProviderRequestKey) (billingadmission.ProviderContact, error) {
			return billingadmission.ProviderContact{RequestID: ptr("req_1")}, nil
		}))
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID))

	// Past the floor, an abandoned attempt IS claimed — the floor delays recovery,
	// it does not disable it.
	h.clock.advance(20 * time.Minute)
	other, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	h.clock.advance(20 * time.Minute)
	res, err = reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Cancelled)
	require.Equal(t, billingcontract.AuthorizationCancelled,
		h.billing.stateOf(*other.Attempt.ChargeEventID))
}

func TestReaperKeepsFifteenMinuteGenerationLive(t *testing.T) {
	h := newHarnessWithConfig(billingattempt.ModeEnforced, billingadmission.Config{
		MaxRequestDuration: time.Hour,
		ClockSkewAllowance: time.Minute,
		EvidenceWindow:     24 * time.Hour,
	})
	decision := h.admit(t)
	require.NoError(t, h.coord.MarkDispatching(context.Background(), decision.Attempt))
	reaper := billingadmission.NewReaper(h.coord, 10, "long-stream", time.Minute, 0)
	h.clock.advance(15 * time.Minute)
	result, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Zero(t, result.Cancelled)
	require.Equal(t, billingcontract.AttemptDispatching, h.repo.rows[decision.Attempt.ExecutionID].State)
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(*decision.Attempt.ChargeEventID))
	h.clock.advance(47 * time.Minute)
	_, err = reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, billingcontract.AttemptUncertain, h.repo.rows[decision.Attempt.ExecutionID].State)
}

// TestReaper_ExpiredClaimIsTakenOver: a compensator that crashed mid-cancel must
// not leave the attempt stuck. The lease expiring is what lets the next reaper
// re-run the idempotent cancels.
func TestReaper_ExpiredClaimIsTakenOver(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.billing.cancelErr = errors.New("billing down")
	_, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	h.clock.advance(20 * time.Minute)

	first := billingadmission.NewReaper(h.coord, 10, "reaper-a", time.Minute, time.Nanosecond)
	res, err := first.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Failed, "the cancel failed, so the compensation is still owed")
	for _, row := range h.repo.rows {
		require.True(t, row.CompensationClaimed(), "the claim survives a failed compensation")
		require.NotEqual(t, billingcontract.AttemptCancelled, row.State)
	}

	// Billing recovers, the lease expires, and a DIFFERENT worker takes over.
	h.billing.cancelErr = nil
	h.clock.advance(5 * time.Minute)

	second := billingadmission.NewReaper(h.coord, 10, "reaper-b", time.Minute, time.Nanosecond)
	res, err = second.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Cancelled, "an expired claim must be takeable, or the hold is stuck forever")
	for _, row := range h.repo.rows {
		require.Equal(t, billingcontract.AttemptCancelled, row.State)
	}
}

// TestReaper_RetriesAnUnacknowledgedStrand.
//
// The local UNCERTAIN transition and the billing-side alarm are two different
// facts, and the first succeeding does not make the second true. An UNCERTAIN
// attempt whose Strand never landed is a hold billing still believes is ordinary
// ACTIVE — no alarm, nothing in its operator queue, nothing to distinguish it
// from a healthy reservation. And the reaper's recovery for an UNCERTAIN row is
// "finalize", never "strand again", so before this fix nothing would ever retry.
func TestReaper_RetriesAnUnacknowledgedStrand(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	chargeEventID := *dec.Attempt.ChargeEventID
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))

	// The Strand call fails.
	h.billing.strandErr = errors.New("billing unreachable")
	require.NoError(t, h.coord.StrandAfterDispatch(context.Background(), dec.Attempt, "provider timeout"))

	row := h.repo.rows[dec.Attempt.ExecutionID]
	require.Equal(t, billingcontract.AttemptUncertain, row.State,
		"the local transition still happens: leaving it DISPATCHING would hide it")
	require.True(t, row.StrandPending, "but the obligation is RECORDED, not just logged")
	require.Equal(t, billingcontract.AuthorizationActive, h.billing.stateOf(chargeEventID),
		"billing still thinks this hold is ordinary ACTIVE — that is the gap")

	// Billing recovers. The reaper retries.
	h.billing.strandErr = nil
	h.clock.advance(time.Minute)

	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.StrandsRetried)
	require.Equal(t, billingcontract.AuthorizationStranded, h.billing.stateOf(chargeEventID),
		"the hold now carries the alarm AZ-1 requires")
	require.False(t, h.repo.rows[dec.Attempt.ExecutionID].StrandPending,
		"and the obligation is discharged, so it is not retried forever")
}

// TestReaper_StrandRetryKeepsTryingUntilAcknowledged: a retry that fails again
// must leave the obligation in place. Discharging it on failure would be the
// original bug with extra steps.
func TestReaper_StrandRetryKeepsTryingUntilAcknowledged(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	dec, err := h.coord.Admit(context.Background(), h.admitRequest())
	require.NoError(t, err)
	require.NoError(t, h.coord.MarkDispatching(context.Background(), dec.Attempt))

	h.billing.strandErr = errors.New("still down")
	require.NoError(t, h.coord.StrandAfterDispatch(context.Background(), dec.Attempt, "timeout"))

	reaper := newTestReaper(h)
	for i := 0; i < 3; i++ {
		h.clock.advance(10 * time.Minute)
		res, sweepErr := reaper.Sweep(context.Background())
		require.NoError(t, sweepErr)
		require.Zero(t, res.StrandsRetried)
		require.GreaterOrEqual(t, res.Failed, 1)
		require.True(t, h.repo.rows[dec.Attempt.ExecutionID].StrandPending,
			"the obligation must survive a failed retry")
	}

	h.billing.strandErr = nil
	h.clock.advance(10 * time.Minute)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.StrandsRetried)
}

// TestReaper_OneWedgedAttemptDoesNotStopThePass: per-attempt failures are
// recorded on the attempt and the sweep continues, because one stuck row must
// not stop every other hold from being released.
func TestReaper_OneWedgedAttemptDoesNotStopThePass(t *testing.T) {
	h := newHarness(billingattempt.ModeEnforced)
	h.repo.failApplyTo = billingcontract.AttemptAdmitted
	h.billing.cancelErr = errors.New("billing down")
	for i := 0; i < 3; i++ {
		_, err := h.coord.Admit(context.Background(), h.admitRequest())
		require.NoError(t, err)
	}
	require.Len(t, h.repo.rows, 3)

	h.clock.advance(time.Hour)
	reaper := newTestReaper(h)
	res, err := reaper.Sweep(context.Background())
	require.NoError(t, err, "a per-attempt failure must not abort the pass")
	require.Equal(t, 3, res.Failed)
	require.Zero(t, res.Cancelled)

	for _, row := range h.repo.rows {
		require.NotEqual(t, billingcontract.AttemptCancelled, row.State)
		require.GreaterOrEqual(t, row.CompensationAttempts, 1)
	}
}

func uuidPtr() *uuid.UUID {
	v := seqIDs{}
	id := v.NewUUID()
	return &id
}
