package billingcontract

import "testing"

// TestAdmissionKindIsOrthogonalToLifecycle pins AT-1. Any admission kind may
// occupy any lifecycle state; nothing in the type system or the tables may
// couple them. Coupling them is what made "a shadow attempt that reached
// PROVIDER_ACCEPTED" inexpressible in the earlier draft.
func TestAdmissionKindIsOrthogonalToLifecycle(t *testing.T) {
	if len(AllAdmissionKinds()) != 3 {
		t.Fatalf("admission kinds = %v, want exactly three", AllAdmissionKinds())
	}
	if len(AllAttemptStates()) != 9 {
		t.Fatalf("attempt states = %v, want exactly nine", AllAttemptStates())
	}
	// AT-3, enforced as a table CHECK in C0.
	for _, k := range AllAdmissionKinds() {
		want := k == AdmissionCreditAuthorized
		if k.RequiresChargeEventID() != want {
			t.Errorf("%q.RequiresChargeEventID() = %v, want %v", k, !want, want)
		}
	}
}

// TestProviderContactPivot pins AT-7/AT-8: DISPATCHING is the boundary past
// which non-contact is not provable. If a state on the wrong side of this
// pivot ever flips, a hold can be released for a request the provider served.
func TestProviderContactPivot(t *testing.T) {
	preContact := map[AttemptState]bool{
		AttemptCreated:       true,
		AttemptLimitReserved: true,
		AttemptAdmitted:      true,
	}
	for _, s := range AllAttemptStates() {
		want := !preContact[s]
		if s.ProviderContactPossible() != want {
			t.Errorf("%q.ProviderContactPossible() = %v, want %v", s, !want, want)
		}
	}
}

// TestNoCancellationAfterContactIsPossible pins AT-8 for v1: there is NO edge
// into CANCELLED from any state where the provider may already have been
// contacted. Not a guarded edge, not an edge with a prose precondition — no
// edge at all.
//
// The earlier form of this test only checked that such an edge carried a
// non-empty `Requires` string, which is exactly the assertion a
// documentation-shaped test can pass while the hole stays open: prose is not a
// precondition. The v1 answer is structural, so the test is structural.
func TestNoCancellationAfterContactIsPossible(t *testing.T) {
	for _, tr := range AttemptTransitions() {
		if tr.To != AttemptCancelled {
			continue
		}
		if tr.From.ProviderContactPossible() {
			t.Errorf("%q -> CANCELLED exists, but provider contact was possible from %q; "+
				"v1 requires every attempt at or beyond DISPATCHING to strand and resolve through evidence (AT-8)",
				tr.From, tr.From)
		}
	}

	// Spelled out for the specific states, so a future edge cannot slip in by
	// changing ProviderContactPossible instead.
	for _, from := range []AttemptState{
		AttemptDispatching, AttemptProviderAccepted, AttemptSettling, AttemptUncertain,
	} {
		if _, ok := AllowAttemptTransition(from, AttemptCancelled); ok {
			t.Errorf("%q -> CANCELLED is legal; v1 forbids it (AT-8, AT-10)", from)
		}
	}

	// The pre-contact states DO reach CANCELLED — otherwise a refused
	// admission would have nowhere to go.
	for _, from := range []AttemptState{AttemptCreated, AttemptLimitReserved, AttemptAdmitted} {
		if _, ok := AllowAttemptTransition(from, AttemptCancelled); !ok {
			t.Errorf("%q -> CANCELLED is missing; a refused admission must be able to compensate", from)
		}
	}

	if _, ok := AllowAttemptTransition(AttemptSettled, AttemptCancelled); ok {
		t.Error("SETTLED is terminal (AT-11)")
	}
}

// TestUncertainResolvesOnlyToSettled pins the single-final-resolution rule
// (AT-34): once uncertain, the only exit is SETTLED with one resolution.
func TestUncertainResolvesOnlyToSettled(t *testing.T) {
	var exits []AttemptState
	for _, tr := range AttemptTransitions() {
		if tr.From == AttemptUncertain {
			exits = append(exits, tr.To)
		}
	}
	if len(exits) != 1 || exits[0] != AttemptSettled {
		t.Fatalf("UNCERTAIN exits = %v, want exactly [SETTLED]", exits)
	}
}

// TestTerminalStatesHaveNoOutEdges pins AT-11 and AT-38.
func TestTerminalStatesHaveNoOutEdges(t *testing.T) {
	for _, tr := range AttemptTransitions() {
		if tr.From.IsTerminal() {
			t.Errorf("terminal state %q has an out edge to %q", tr.From, tr.To)
		}
	}
}

// TestEveryStateIsReachableAndSettles asserts the graph has no orphan state and
// no dead end other than the two terminals. A state nothing can reach is a
// documentation error; a non-terminal state with no exit is an attempt that
// hangs forever holding a customer's credit.
func TestEveryStateIsReachableAndSettles(t *testing.T) {
	inbound := map[AttemptState]int{}
	outbound := map[AttemptState]int{}
	for _, tr := range AttemptTransitions() {
		inbound[tr.To]++
		outbound[tr.From]++
	}
	for _, s := range AllAttemptStates() {
		// CREATED and LIMIT_RESERVED are both written by the opening
		// transaction (AT-6), so they legitimately have no inbound edge.
		if inbound[s] == 0 && s != AttemptCreated && s != AttemptLimitReserved {
			t.Errorf("state %q is unreachable", s)
		}
		if outbound[s] == 0 && !s.IsTerminal() {
			t.Errorf("non-terminal state %q has no exit", s)
		}
	}
}

// TestResolutionMatchesAdmissionKind pins AT-18 and AT-I10: a shadow or free
// attempt can never carry a CAPTURE, at any point in its life.
func TestResolutionMatchesAdmissionKind(t *testing.T) {
	cases := []struct {
		kind AdmissionKind
		res  SettlementResolution
		want bool
	}{
		{AdmissionCreditAuthorized, ResolutionCapture, true},
		{AdmissionCreditAuthorized, ResolutionRelease, true},
		{AdmissionCreditAuthorized, ResolutionShadowObservation, false},
		{AdmissionShadow, ResolutionShadowObservation, true},
		{AdmissionShadow, ResolutionCapture, false},
		{AdmissionShadow, ResolutionRelease, false},
		{AdmissionFreeStatusApproved, ResolutionShadowObservation, true},
		{AdmissionFreeStatusApproved, ResolutionCapture, false},
		{AdmissionFreeStatusApproved, ResolutionRelease, false},
	}
	for _, tc := range cases {
		if got := ResolutionAllowedFor(tc.kind, tc.res); got != tc.want {
			t.Errorf("ResolutionAllowedFor(%q, %q) = %v, want %v", tc.kind, tc.res, got, tc.want)
		}
	}
}

// TestLossKindsDoNotAggregate pins AT-28/AT-29. Only REALIZED loss is
// financial-statement eligible; an evidence-free ceiling reported as realized
// loss would make one outage look like a nine-figure event.
func TestLossKindsDoNotAggregate(t *testing.T) {
	eligible := map[LossKind]bool{LossRealized: true}
	for _, k := range []LossKind{LossNone, LossRealized, LossEstimated, LossExposureOnly} {
		if k.FinancialStatementEligible() != eligible[k] {
			t.Errorf("%q.FinancialStatementEligible() = %v, want %v",
				k, k.FinancialStatementEligible(), eligible[k])
		}
	}
}

func TestSettlementMoneyValidate(t *testing.T) {
	cases := []struct {
		name  string
		money SettlementMoney
		res   SettlementResolution
		ok    bool
	}{
		{
			name:  "capture under the ceiling",
			money: SettlementMoney{RatedActualKnown: true, RatedActual: Cents(40), CustomerCharge: Cents(40), AuthorizedAmount: USD(2), LossKind: LossNone},
			res:   ResolutionCapture, ok: true,
		},
		{
			name:  "capture above the ceiling is impossible",
			money: SettlementMoney{RatedActualKnown: true, RatedActual: USD(3), CustomerCharge: USD(3), AuthorizedAmount: USD(2), LossKind: LossRealized, LossAmount: USD(1)},
			res:   ResolutionCapture, ok: false,
		},
		{
			name:  "capped capture records the overage as realized loss",
			money: SettlementMoney{RatedActualKnown: true, RatedActual: USD(3), CustomerCharge: USD(2), AuthorizedAmount: USD(2), LossKind: LossRealized, LossAmount: USD(1)},
			res:   ResolutionCapture, ok: true,
		},
		{
			name:  "release must not charge",
			money: SettlementMoney{RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative, CustomerCharge: Cents(1), AuthorizedAmount: USD(2), LossKind: LossNone},
			res:   ResolutionRelease, ok: false,
		},
		{
			name:  "evidence-free release records exposure only",
			money: SettlementMoney{EvidenceKind: EvidenceAbsent, AuthorizedAmount: USD(2), LossKind: LossExposureOnly, ExposureBound: USD(2)},
			res:   ResolutionRelease, ok: true,
		},
		{
			name:  "exposure_bound must equal the ceiling",
			money: SettlementMoney{EvidenceKind: EvidenceAbsent, AuthorizedAmount: USD(2), LossKind: LossExposureOnly, ExposureBound: USD(1)},
			res:   ResolutionRelease, ok: false,
		},
		{
			name:  "estimated loss must not populate loss_amount",
			money: SettlementMoney{EvidenceKind: EvidencePartial, AuthorizedAmount: USD(2), LossKind: LossEstimated, LossAmount: USD(1)},
			res:   ResolutionRelease, ok: false,
		},
		// A CAPTURE carrying an ESTIMATED loss. The review that asked for these
		// found the CAPTURE branch bounding `loss_amount` on an overage and
		// saying nothing about `loss_estimate` — so a capture under the ceiling
		// could persist an arbitrary estimate and return it through the internal
		// API. The bound is resolution-agnostic rather than a CAPTURE branch,
		// and AT-28l makes `rated_actual_known` true for every capture, so the
		// evidenced rated cost is always the ceiling that applies here.
		{
			name:  "capture with an estimated loss inside the rated cost",
			money: SettlementMoney{RatedActualKnown: true, EvidenceKind: EvidencePartial, RatedActual: USD(1), CustomerCharge: USD(1), AuthorizedAmount: USD(2), LossKind: LossEstimated, LossEstimate: Cents(40)},
			res:   ResolutionCapture, ok: true,
		},
		{
			name:  "capture cannot estimate a loss larger than the rated cost",
			money: SettlementMoney{RatedActualKnown: true, EvidenceKind: EvidencePartial, RatedActual: USD(1), CustomerCharge: USD(1), AuthorizedAmount: USD(2), LossKind: LossEstimated, LossEstimate: USD(999)},
			res:   ResolutionCapture, ok: false,
		},
		{
			name:  "capture cannot estimate a loss against a known-zero rated cost",
			money: SettlementMoney{RatedActualKnown: true, EvidenceKind: EvidencePartial, RatedActual: 0, CustomerCharge: 0, AuthorizedAmount: USD(2), LossKind: LossEstimated, LossEstimate: Cents(1)},
			res:   ResolutionCapture, ok: false,
		},
		{
			name:  "loss_kind NONE must leave every loss amount zero",
			money: SettlementMoney{RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative, AuthorizedAmount: USD(2), LossKind: LossNone, ExposureBound: USD(2)},
			res:   ResolutionRelease, ok: false,
		},
		{
			name:  "shadow observation charges nothing",
			money: SettlementMoney{LossKind: LossNone},
			res:   ResolutionShadowObservation, ok: true,
		},
	}
	for _, tc := range cases {
		problem, ok := tc.money.Validate(tc.res)
		if ok != tc.ok {
			t.Errorf("%s: Validate = %v (%s), want %v", tc.name, ok, problem, tc.ok)
		}
	}
}

// TestCompensationLatticeIsComplete pins AT-32/AT-33: every crash point names
// one recovery action derivable from the attempt row alone, and the
// compensation is legal for every authorization state possible at that point.
func TestCompensationLatticeIsComplete(t *testing.T) {
	lattice := CompensationLattice()
	if len(lattice) < 15 {
		t.Fatalf("compensation lattice has %d crash points; ADR-0002 §7 enumerates 15 (K1..K15)", len(lattice))
	}

	seen := map[string]bool{}
	for _, cp := range lattice {
		if seen[cp.ID] {
			t.Errorf("duplicate crash point %s", cp.ID)
		}
		seen[cp.ID] = true

		if len(cp.Actions) == 0 {
			t.Errorf("%s: no recovery action enumerated", cp.ID)
		}
		for _, a := range cp.Actions {
			if len(a.AuthorizationStates) == 0 {
				t.Errorf("%s: action %q enumerates no authorization states", cp.ID, a.Op)
			}
		}
		if cp.Note == "" {
			t.Errorf("%s: no rationale recorded", cp.ID)
		}

		// The recovery action must reach the attempt state it claims.
		if cp.Recovered != cp.Resolves {
			if _, ok := AllowAttemptTransition(cp.Recovered, cp.Resolves); !ok {
				t.Errorf("%s: %q -> %q is not a legal attempt transition", cp.ID, cp.Recovered, cp.Resolves)
			}
		}

		// AT-8: a compensation that cancels must only be issued from a state
		// where non-contact is provable.
		for _, op := range cp.Compensations() {
			if op == OpCancel && cp.Recovered.ProviderContactPossible() {
				t.Errorf("%s: recovery cancels from %q where provider contact was possible (AT-8)",
					cp.ID, cp.Recovered)
			}
		}

		// Each action must be defined and safe against every authorization
		// state it claims to cover. A compensation retry is by definition the
		// same operation, so the payload relation is PayloadEqual.
		for _, a := range cp.Actions {
			if a.Op == "" {
				continue
			}
			for _, as := range a.AuthorizationStates {
				out, ok := TransitionAuthorization(as, a.Op, PayloadEqual)
				if !ok {
					t.Errorf("%s: action %q undefined for authorization state %q", cp.ID, a.Op, as)
					continue
				}
				// Redelivering against an already-terminal authorization must
				// return the stored result, not a conflict — otherwise the
				// dispatcher's redrive path pages on every lost ack (AZ-12).
				if as.IsTerminal() && out.HTTPStatus >= 400 {
					t.Errorf("%s: redelivering %q against terminal %q answers %d %q; a lost ack must be idempotent",
						cp.ID, a.Op, as, out.HTTPStatus, out.Code)
				}
				// AZ-I2: no recovery path may move money twice.
				if out.MovesMoney && as.IsTerminal() {
					t.Errorf("%s: redelivering %q against terminal %q moved money again", cp.ID, a.Op, as)
				}
			}
		}
	}
}

// TestFencingIsMonotoneAndExclusive pins AT-23/AT-24.
func TestFencingIsMonotoneAndExclusive(t *testing.T) {
	const now = 1_700_000_000
	held := FenceClaim{HeldToken: 7, LeaseUntilSec: now + 30, OwnerID: "f1"}

	if MayClaimFence(AttemptDispatching, held, 8, now) {
		t.Error("claimed a live lease; AT-23 requires the lease to have expired")
	}
	if MayClaimFence(AttemptDispatching, held, 7, now+31) {
		t.Error("claimed with a non-increasing token; AT-23 requires strict monotonicity")
	}
	if !MayClaimFence(AttemptDispatching, held, 8, now+31) {
		t.Error("could not claim an expired lease with a higher token")
	}
	if !FenceWriteAllowed(held, 7) {
		t.Error("the fence holder cannot write")
	}
	if FenceWriteAllowed(held, 6) {
		t.Error("a stale token was allowed to write; AT-24 requires zero rows")
	}
}

// TestSettlingLeaseIsTakeoverable pins the K11 recoverability fix (AT-23a).
//
// The claim predicate previously listed only DISPATCHING, PROVIDER_ACCEPTED and
// UNCERTAIN, while the crash lattice's K11 says a finalizer that died holding
// the fence during SETTLING is replaced once its lease expires. Those two
// statements were incompatible: with SETTLING unclaimable, K11 was
// UNRECOVERABLE — the attempt would sit in SETTLING forever with a dead owner,
// holding the customer's credit, and no worker able to take it. SETTLING is the
// state a worker occupies precisely while doing out-of-process provider work,
// so it is the state most likely to be interrupted.
func TestSettlingLeaseIsTakeoverable(t *testing.T) {
	const now = 1_700_000_000

	if !IsFenceClaimable(AttemptSettling) {
		t.Fatal("SETTLING must be claimable, or K11 has no recovery path (AT-23a)")
	}

	// Every state the lattice recovers from by claiming a fence must be
	// claimable — derived from the lattice rather than hardcoded.
	for _, cp := range CompensationLattice() {
		if cp.Resolves != AttemptSettled || cp.Recovered == AttemptSettled {
			continue
		}
		if !IsFenceClaimable(cp.Recovered) {
			t.Errorf("%s recovers from %q by settling, but that state is not fence-claimable",
				cp.ID, cp.Recovered)
		}
	}

	// The full K11 sequence: f1 claims from PROVIDER_ACCEPTED, moves to
	// SETTLING, dies; f2 takes over after the lease expires.
	f1 := FenceClaim{HeldToken: 0}
	if !MayClaimFence(AttemptProviderAccepted, f1, 1, now) {
		t.Fatal("f1 could not make the initial claim")
	}
	f1 = FenceClaim{HeldToken: 1, LeaseUntilSec: now + 30, OwnerID: "f1"}

	// f1 is now in SETTLING and dies. Before its lease expires, nobody may
	// take over.
	if MayClaimFence(AttemptSettling, f1, 2, now+5) {
		t.Error("took over a SETTLING attempt whose lease was still live")
	}
	// After expiry, f2 takes over with a higher token.
	if !MayClaimFence(AttemptSettling, f1, 2, now+31) {
		t.Fatal("f2 could not take over an expired SETTLING lease (AT-23a) — K11 is unrecoverable")
	}
	f2 := FenceClaim{HeldToken: 2, LeaseUntilSec: now + 61, OwnerID: "f2"}

	// f1, if it wakes up, writes nothing and cannot commit a resolution.
	if FenceWriteAllowed(f2, 1) {
		t.Error("the dead owner was allowed to write after takeover")
	}
	if _, ok := MayCommitResolution(f2, 1, false); ok {
		t.Error("the dead owner was allowed to commit a resolution after takeover (AT-19a)")
	}
	if _, ok := MayCommitResolution(f2, 2, false); !ok {
		t.Error("the new owner could not commit its resolution")
	}

	// Terminal and pre-dispatch states are NOT claimable: a settled attempt
	// must never be re-opened, and a pre-dispatch one has no provider work to
	// finalize.
	for _, s := range []AttemptState{
		AttemptAbsent, AttemptCreated, AttemptLimitReserved, AttemptAdmitted,
		AttemptSettled, AttemptCancelled,
	} {
		if IsFenceClaimable(s) {
			t.Errorf("%q must not be fence-claimable", s)
		}
	}
}

func TestResolutionEnvelopeValidate(t *testing.T) {
	good := ResolutionEnvelope{
		Version:       1,
		ChargeEventID: "ce-1",
		Resolution:    ResolutionCapture,
		Money: SettlementMoney{
			RatedActualKnown: true,
			RatedActual:      Cents(40), CustomerCharge: Cents(40),
			AuthorizedAmount: USD(2), LossKind: LossNone,
		},
		Currency:                "USD",
		ExecutionID:             "exec-1",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		FenceToken:              3,
	}
	if problem, ok := good.Validate(AdmissionCreditAuthorized); !ok {
		t.Fatalf("valid envelope rejected: %s", problem)
	}

	noExec := good
	noExec.ExecutionID = ""
	if _, ok := noExec.Validate(AdmissionCreditAuthorized); ok {
		t.Error("envelope without execution_id accepted (A0 EX-3)")
	}

	noFence := good
	noFence.FenceToken = 0
	if _, ok := noFence.Validate(AdmissionCreditAuthorized); ok {
		t.Error("CAPTURE without a fence token accepted (AT-19)")
	}

	shadowWithCharge := good
	shadowWithCharge.Resolution = ResolutionShadowObservation
	if _, ok := shadowWithCharge.Validate(AdmissionShadow); ok {
		t.Error("a shadow envelope carrying a charge_event_id was accepted (AT-3)")
	}

	shadow := ResolutionEnvelope{
		Version:     1,
		Resolution:  ResolutionShadowObservation,
		Money:       SettlementMoney{LossKind: LossNone},
		Currency:    "USD",
		ExecutionID: "exec-2",
	}
	if problem, ok := shadow.Validate(AdmissionShadow); !ok {
		t.Fatalf("valid shadow envelope rejected: %s", problem)
	}
	if _, ok := shadow.Validate(AdmissionCreditAuthorized); ok {
		t.Error("a CREDIT_AUTHORIZED envelope without a charge_event_id was accepted (AT-3)")
	}
}

// TestBillabilityMatrixShape asserts the AT-39 default rule holds across the
// table: every zero-charge outcome resolves to RELEASE, and the only
// EXPOSURE_ONLY row is the evidence-free one.
func TestBillabilityMatrixShape(t *testing.T) {
	exposureRows := 0
	for _, row := range BillabilityMatrix() {
		if row.Outcome == "" || row.Charge == "" {
			t.Errorf("incomplete billability row: %+v", row)
		}
		if row.Charge == "0" && row.Resolution != ResolutionRelease {
			t.Errorf("zero-charge outcome %q resolves to %q, want RELEASE (AT-39)", row.Outcome, row.Resolution)
		}
		if row.Loss == LossExposureOnly {
			exposureRows++
			if row.Charge != "0" {
				t.Errorf("EXPOSURE_ONLY row %q charges %q; an evidence-free outcome charges nothing", row.Outcome, row.Charge)
			}
		}
	}
	if exposureRows != 1 {
		t.Errorf("billability matrix has %d EXPOSURE_ONLY rows, want exactly one (the evidence-window expiry)", exposureRows)
	}
}

// TestCompensationStatesAreDerivedNotDeclared is the anti-tautology check on
// the lattice. Rather than trusting each crash point's declared authorization
// states, it REPLAYS the coordinator saga up to that crash point and derives
// which authorization states are actually reachable there — then asserts the
// declared set covers them.
//
// A lattice that merely declares its own inputs proves nothing; this catches a
// crash point that forgot a state the saga can genuinely produce.
func TestCompensationStatesAreDerivedNotDeclared(t *testing.T) {
	for _, cp := range CompensationLattice() {
		if cp.SagaStep < 1 || cp.SagaStep > 10 {
			t.Errorf("%s: saga step %d is outside S1..S10", cp.ID, cp.SagaStep)
			continue
		}
		// ReachableAuthorizationStates reads only the saga step, the delivery
		// phase and the attempt state — never the declared action sets. The two
		// are computed independently and then compared.
		states := ReachableAuthorizationStates(cp.SagaStep, cp.Delivery, cp.Recovered)

		declared := map[AuthorizationState]bool{}
		for _, a := range cp.Actions {
			for _, s := range a.AuthorizationStates {
				declared[s] = true
			}
		}

		// The tombstone crash points are the ones whose authorization state is
		// NOT derived from the saga's normal progression: a cancel raced ahead
		// of the authorize.
		if cp.ID == "K13" || cp.ID == "K13-CREATED" {
			if !declared[AuthorizationCancelled] {
				t.Errorf("%s must cover the tombstone state", cp.ID)
			}
			continue
		}

		for _, s := range states {
			if !declared[s] {
				t.Errorf("%s (step S%d, delivery %s, attempt %q): authorization state %q is reachable but no recovery action covers it",
					cp.ID, cp.SagaStep, cp.Delivery, cp.Recovered, s)
			}
		}
		// Nothing may be declared that the saga cannot produce.
		for s := range declared {
			var found bool
			for _, r := range states {
				if r == s {
					found = true
				}
			}
			if !found {
				t.Errorf("%s (step S%d, delivery %s, attempt %q): declares authorization state %q, which the saga cannot reach there",
					cp.ID, cp.SagaStep, cp.Delivery, cp.Recovered, s)
			}
		}
	}
}

// TestSettledCrashPointReachabilityIsPrecise pins the K8/K9/K10 distinction.
// All three sit at SETTLED with saga step S10, so a lattice keyed on the attempt
// state alone would give them identical oracles — and that coarse oracle is
// wrong for two of the three.
//
//	K8  envelope committed, never sent  -> live holds ONLY. A terminal here
//	                                       would claim billing acted on a
//	                                       message it never received.
//	K9  delivered, ack lost             -> the MATCHING terminal ONLY. A live
//	                                       hold here would mean billing acked
//	                                       without committing.
//	K10 delivery in flight              -> live OR the matching terminal.
func TestSettledCrashPointReachabilityIsPrecise(t *testing.T) {
	byID := map[string]CrashPoint{}
	for _, cp := range CompensationLattice() {
		byID[cp.ID] = cp
	}

	cases := []struct {
		id            string
		wantDelivery  DeliveryPhase
		wantReachable []AuthorizationState
	}{
		{"K8", DeliveryNotStarted, []AuthorizationState{AuthorizationActive, AuthorizationStranded}},
		{"K9", DeliveryAcked, []AuthorizationState{AuthorizationCaptured, AuthorizationReleased}},
		{"K10", DeliveryInFlight, []AuthorizationState{
			AuthorizationActive, AuthorizationStranded,
			AuthorizationCaptured, AuthorizationReleased,
		}},
	}

	for _, tc := range cases {
		cp, ok := byID[tc.id]
		if !ok {
			t.Errorf("%s missing from the lattice", tc.id)
			continue
		}
		if cp.Delivery != tc.wantDelivery {
			t.Errorf("%s delivery phase = %q, want %q", tc.id, cp.Delivery, tc.wantDelivery)
		}
		got := ReachableAuthorizationStates(cp.SagaStep, cp.Delivery, cp.Recovered)
		if len(got) != len(tc.wantReachable) {
			t.Errorf("%s reachable = %v, want %v", tc.id, got, tc.wantReachable)
			continue
		}
		want := map[AuthorizationState]bool{}
		for _, s := range tc.wantReachable {
			want[s] = true
		}
		for _, s := range got {
			if !want[s] {
				t.Errorf("%s: %q is not reachable there", tc.id, s)
			}
		}
	}

	// K8 must declare no terminal at all.
	for _, a := range byID["K8"].Actions {
		for _, s := range a.AuthorizationStates {
			if s.IsTerminal() {
				t.Errorf("K8 declares terminal state %q, but the envelope was never sent", s)
			}
		}
	}
	// K9 must declare no live hold, and each branch only its own terminal.
	for _, a := range byID["K9"].Actions {
		for _, s := range a.AuthorizationStates {
			if !s.IsTerminal() {
				t.Errorf("K9 declares live state %q, but billing had already acked", s)
			}
		}
		if a.Op == OpCapture && (len(a.AuthorizationStates) != 1 || a.AuthorizationStates[0] != AuthorizationCaptured) {
			t.Errorf("K9's capture branch declares %v, want [CAPTURED] only", a.AuthorizationStates)
		}
		if a.Op == OpRelease && (len(a.AuthorizationStates) != 1 || a.AuthorizationStates[0] != AuthorizationReleased) {
			t.Errorf("K9's release branch declares %v, want [RELEASED] only", a.AuthorizationStates)
		}
	}
	// No branch anywhere may pair an operation with the OTHER kind's terminal.
	for _, cp := range CompensationLattice() {
		for _, a := range cp.Actions {
			for _, s := range a.AuthorizationStates {
				if a.Op == OpCapture && s == AuthorizationReleased {
					t.Errorf("%s pairs Capture with RELEASED; that is the AZ-26 platform-loss page, not recovery", cp.ID)
				}
				if a.Op == OpRelease && s == AuthorizationCaptured {
					t.Errorf("%s pairs Release with CAPTURED; that is the AZ-15 page, not recovery", cp.ID)
				}
			}
		}
	}
}

// TestLatticeCoversEveryVariant asserts the crash-point set is complete: both
// the CREATED and the LIMIT_RESERVED shape of every pre-admission point (AT-6
// makes both resting states legitimate, so a lattice covering only one leaves
// unlimited routes unrecovered), K0, and the PROVIDER_ACCEPTED shape of K15.
func TestLatticeCoversEveryVariant(t *testing.T) {
	seen := map[string]CrashPoint{}
	for _, cp := range CompensationLattice() {
		if _, dup := seen[cp.ID]; dup {
			t.Errorf("duplicate crash point %s", cp.ID)
		}
		seen[cp.ID] = cp
	}

	for _, id := range []string{
		"K0",
		"K1", "K1-CREATED",
		"K2", "K2-CREATED",
		"K3", "K4", "K5", "K6", "K7", "K8", "K9", "K10", "K11",
		"K12", "K12-CREATED",
		"K13", "K13-CREATED",
		"K14",
		"K15", "K15-PROVIDER_ACCEPTED",
	} {
		if _, ok := seen[id]; !ok {
			t.Errorf("crash point %s is missing from the lattice", id)
		}
	}

	// K0 is the pre-commit case: no attempt row, no authorization, nothing to
	// compensate.
	k0 := seen["K0"]
	if k0.Recovered != AttemptAbsent || k0.Resolves != AttemptAbsent {
		t.Errorf("K0 should observe and resolve to no row, got %q -> %q", k0.Recovered, k0.Resolves)
	}
	if len(k0.Compensations()) != 0 {
		t.Errorf("K0 needs no billing compensation, got %v", k0.Compensations())
	}

	// Every CREATED variant must mirror its LIMIT_RESERVED sibling's recovery.
	for _, base := range []string{"K1", "K2", "K12", "K13"} {
		lhs, rhs := seen[base], seen[base+"-CREATED"]
		if rhs.Recovered != AttemptCreated {
			t.Errorf("%s-CREATED observes %q, want CREATED", base, rhs.Recovered)
		}
		if lhs.Recovered != AttemptLimitReserved {
			t.Errorf("%s observes %q, want LIMIT_RESERVED", base, lhs.Recovered)
		}
		if lhs.Resolves != rhs.Resolves {
			t.Errorf("%s and %s-CREATED resolve differently (%q vs %q)",
				base, base, lhs.Resolves, rhs.Resolves)
		}
		if len(lhs.Compensations()) != len(rhs.Compensations()) {
			t.Errorf("%s and %s-CREATED compensate differently", base, base)
		}
	}

	// K15's two shapes differ only in how much evidence the finalizer has.
	if got := seen["K15-PROVIDER_ACCEPTED"].Recovered; got != AttemptProviderAccepted {
		t.Errorf("K15-PROVIDER_ACCEPTED observes %q, want PROVIDER_ACCEPTED", got)
	}
	if seen["K15"].Resolves != seen["K15-PROVIDER_ACCEPTED"].Resolves {
		t.Error("both K15 shapes must resolve to UNCERTAIN")
	}
}

// TestStrandRaceBeforeResolution covers K7 and K14 with a preceding Strand: the
// reaper marks the hold stranded while the finalizer is mid-flight, and the
// finalizer's resolution then lands on a STRANDED rather than an ACTIVE row.
// Both must settle exactly as they would have, because STRANDED is ACTIVE with
// an alarm attached (AZ-1) and not a different financial state.
func TestStrandRaceBeforeResolution(t *testing.T) {
	cases := []struct {
		name         string
		resolution   AuthorizationOp
		wantTerminal AuthorizationState
		wantMoney    int
	}{
		{"K7 mid-stream capture after a strand race", OpCapture, AuthorizationCaptured, 1},
		{"K14 provider rejection release after a strand race", OpRelease, AuthorizationReleased, 0},
	}

	for _, tc := range cases {
		// Without the race: ACTIVE -> resolution.
		direct, ok := TransitionAuthorization(AuthorizationActive, tc.resolution, PayloadNA)
		if !ok {
			t.Fatalf("%s: no direct outcome", tc.name)
		}

		// With the race: ACTIVE -> STRANDED -> resolution.
		stranded, ok := TransitionAuthorization(AuthorizationActive, OpStrand, PayloadNA)
		if !ok || stranded.Next != AuthorizationStranded {
			t.Fatalf("%s: strand did not apply", tc.name)
		}
		raced, ok := TransitionAuthorization(stranded.Next, tc.resolution, PayloadNA)
		if !ok {
			t.Fatalf("%s: no outcome after the strand race", tc.name)
		}

		if raced.Next != tc.wantTerminal || direct.Next != tc.wantTerminal {
			t.Errorf("%s: terminal direct=%q raced=%q, want %q",
				tc.name, direct.Next, raced.Next, tc.wantTerminal)
		}
		if raced.HTTPStatus != 200 {
			t.Errorf("%s: the raced resolution was refused (%d %q); a strand must not block settlement",
				tc.name, raced.HTTPStatus, raced.Code)
		}
		money := 0
		if raced.MovesMoney {
			money++
		}
		if money != tc.wantMoney {
			t.Errorf("%s: money moved %d time(s), want %d", tc.name, money, tc.wantMoney)
		}
		if direct.MovesMoney != raced.MovesMoney {
			t.Errorf("%s: the strand race changed whether money moves", tc.name)
		}
		// The strand itself must never move money or reach a terminal state.
		if stranded.MovesMoney || stranded.Next.IsTerminal() {
			t.Errorf("%s: strand moved money or terminated the authorization", tc.name)
		}
	}
}

// TestResolutionIsImmutableAndFenced pins AT-19a: SETTLED, the resolution and
// the outbox envelope commit atomically under a current-fence check, so a
// fenced-out worker never produces an envelope at all.
func TestResolutionIsImmutableAndFenced(t *testing.T) {
	const now = 1_700_000_000
	held := FenceClaim{HeldToken: 7, LeaseUntilSec: now + 30, OwnerID: "f1"}

	if problem, ok := MayCommitResolution(held, 7, false); !ok {
		t.Errorf("the current fence holder could not commit: %s", problem)
	}
	if _, ok := MayCommitResolution(held, 5, false); ok {
		t.Error("a fenced-out worker was allowed to commit a resolution (AT-24)")
	}
	if _, ok := MayCommitResolution(held, 7, true); ok {
		t.Error("a second resolution was allowed; resolutions are immutable (AT-38)")
	}
	if _, ok := MayCommitResolution(held, 5, true); ok {
		t.Error("a fenced-out worker was allowed to overwrite a resolution")
	}
}

// TODO(C0): once billing_attempts exists, replace the table assertions above
// with a property test that drives the real coordinator through every crash
// point in CompensationLattice(), kills it at that point, runs the reaper, and
// asserts the attempt and the authorization both reach the documented terminal
// pair. The lattice stays as the fixture.
//
// TODO(C1): drive AdmissionRefusals() through the four dialects and assert one
// envelope shape per refusal, including the unknown-activation-state 503.
//
// TODO(C2): drive the fenced finalizer with two concurrent workers over
// UNCERTAIN attempts and assert exactly one resolution reaches billing.

// TestShadowObservationNeverTripsTheOverageBreaker pins the resolution-kind
// branch in tripsOverageBreaker.
//
// Shadow mode's whole purpose is to carry a COUNTERFACTUAL rated figure for
// traffic that is never charged, and planShadow leaves AuthorizedAmount at zero
// (Validate's shadow case requires that). So the unconditional
// `rated > authorized` predicate read `rated > 0` as an overage on every normal
// shadow attempt, set TripOverageBreaker, and closed the AZ-29 breaker for the
// whole route/provider/pricing-version — refusing real ENFORCED admissions on
// the strength of observational traffic nobody paid for.
//
// A resolution with no ceiling cannot exceed one.
func TestShadowObservationNeverTripsTheOverageBreaker(t *testing.T) {
	shadow := SettlementMoney{
		RatedActualKnown: true,
		EvidenceKind:     EvidenceAuthoritative,
		RatedActual:      USD(7), // the counterfactual figure shadow mode exists to record
		CustomerCharge:   0,
		AuthorizedAmount: 0, // never authorized: nothing was billed
		LossKind:         LossNone,
	}
	problem, obligations, ok := shadow.ValidateWithObligations(ResolutionShadowObservation)
	if !ok {
		t.Fatalf("a well-formed shadow observation must validate: %s", problem)
	}
	if obligations.TripOverageBreaker {
		t.Error("a shadow observation tripped the overage breaker; observational traffic " +
			"must never close the breaker against real ENFORCED admissions (AZ-29)")
	}
	if obligations.AlertPlatformLoss {
		t.Error("a shadow observation raised a platform-loss alert; nothing was charged")
	}

	// The same figures under a CAPTURE still trip it — the fix is about the
	// resolution having no ceiling, not about tolerating an overage.
	capture := SettlementMoney{
		RatedActualKnown: true,
		EvidenceKind:     EvidenceAuthoritative,
		RatedActual:      USD(7),
		CustomerCharge:   USD(2),
		AuthorizedAmount: USD(2),
		LossKind:         LossRealized,
		LossAmount:       USD(5),
	}
	if _, obligations, ok := capture.ValidateWithObligations(ResolutionCapture); !ok || !obligations.TripOverageBreaker {
		t.Error("a genuine capture overage must still trip the breaker")
	}
}
