package billingcontract

import "testing"

// TestAuthorizationTableIsTotal asserts every (state, op) pair has a defined
// outcome. An omission would be an undefined protocol behaviour — the class of
// gap that turns into a production incident under reordering, so it is a
// compile-adjacent failure here instead.
func TestAuthorizationTableIsTotal(t *testing.T) {
	for _, from := range AllAuthorizationStates() {
		for _, op := range AllAuthorizationOps() {
			for _, rel := range []PayloadRelation{PayloadNA, PayloadEqual, PayloadDivergent} {
				if _, ok := TransitionAuthorization(from, op, rel); !ok {
					t.Errorf("no outcome defined for state=%q op=%q payload=%q", from, op, rel)
				}
			}
		}
	}
}

// TestAuthorizationOutcomeShape asserts the structural rules every outcome must
// obey, independent of which transition it belongs to.
func TestAuthorizationOutcomeShape(t *testing.T) {
	for _, from := range AllAuthorizationStates() {
		for _, op := range AllAuthorizationOps() {
			for _, rel := range []PayloadRelation{PayloadNA, PayloadEqual, PayloadDivergent} {
				out, ok := TransitionAuthorization(from, op, rel)
				if !ok {
					continue
				}
				ctx := string(from) + "/" + string(op) + "/" + string(rel)

				// A refusal never mutates state.
				if out.HTTPStatus >= 400 && out.Next != from {
					t.Errorf("%s: refusal (%d) changed state %q -> %q", ctx, out.HTTPStatus, from, out.Next)
				}
				// Only capture moves money, and only into CAPTURED.
				if out.MovesMoney && (op != OpCapture || out.Next != AuthorizationCaptured) {
					t.Errorf("%s: MovesMoney set on a non-capture transition", ctx)
				}
				// AZ-I7: a terminal state is never re-entered as a different
				// terminal state.
				if from.IsTerminal() && out.Next != from {
					t.Errorf("%s: mutated terminal state %q -> %q (AZ-I7)", ctx, from, out.Next)
				}
				// Every outcome cites a rule.
				if out.Rule == "" {
					t.Errorf("%s: outcome cites no ADR rule", ctx)
				}
				if out.Code == "" {
					t.Errorf("%s: outcome carries no stable code", ctx)
				}
			}
		}
	}
}

// TestCancelNeverClearsStranded pins AZ-9, the enforcement point for "deadline
// expiry is operational, never financial". If this test ever goes green on a
// 200, a stranded hold can be cancelled away and the platform has silently
// given a request away for free.
func TestCancelNeverClearsStranded(t *testing.T) {
	out, ok := TransitionAuthorization(AuthorizationStranded, OpCancel, PayloadNA)
	if !ok {
		t.Fatal("no outcome for STRANDED/cancel")
	}
	if out.HTTPStatus != 409 || out.Code != CodeStrandedNeedsResolution {
		t.Fatalf("STRANDED/cancel = %d %q, want 409 %q", out.HTTPStatus, out.Code, CodeStrandedNeedsResolution)
	}
	if out.Next != AuthorizationStranded {
		t.Fatalf("STRANDED/cancel moved to %q", out.Next)
	}
}

// TestAuthorizeRefusedOverTombstone pins AZ-8: authorize never resurrects a
// cancelled row, whatever the payload says.
func TestAuthorizeRefusedOverTombstone(t *testing.T) {
	for _, rel := range []PayloadRelation{PayloadNA, PayloadEqual, PayloadDivergent} {
		out, _ := TransitionAuthorization(AuthorizationCancelled, OpAuthorize, rel)
		if out.HTTPStatus != 409 || out.Code != CodeAuthorizationCancelled {
			t.Errorf("CANCELLED/authorize/%s = %d %q, want 409 %q",
				rel, out.HTTPStatus, out.Code, CodeAuthorizationCancelled)
		}
	}
}

// TestOnlyCancelCreatesTombstones pins the AZ-16 note. Capture and Release over
// an absent row are 409s, not silent successes and not tombstones: one
// tombstone-creating operation is one invariant to verify.
func TestOnlyCancelCreatesTombstones(t *testing.T) {
	for _, op := range AllAuthorizationOps() {
		out, _ := TransitionAuthorization(AuthorizationAbsent, op, PayloadNA)
		created := out.Next == AuthorizationCancelled
		if created != (op == OpCancel) {
			t.Errorf("absent/%s created a tombstone = %v, want %v", op, created, op == OpCancel)
		}
	}
}

// ── The ADR-0001 §11 crash and message-ordering table ───────────────────────

// orderingCase is one row of the crash/reordering outcome table. Replaying the
// sequence through TransitionAuthorization must land on WantTerminal and the
// last message must get WantStatus/WantCode.
type orderingCase struct {
	Row  int
	Name string
	// Seq is the arrival order. Payload relations default to PayloadNA unless
	// the row is specifically about a divergent retry.
	Seq          []step
	WantState    AuthorizationState
	WantStatus   int
	WantCode     string
	WantMoneyOps int
}

type step struct {
	Op      AuthorizationOp
	Payload PayloadRelation
}

func na(ops ...AuthorizationOp) []step {
	out := make([]step, 0, len(ops))
	for _, op := range ops {
		out = append(out, step{op, PayloadNA})
	}
	return out
}

// TestCrashAndOrderingMatrix replays the state-machine rows of ADR-0001 §11 and
// asserts the documented terminal state, the response to the last message, and
// how many times money moved. This is the executable form of the kill matrix.
//
// Rows 1-28 and 36 are pure interleavings and are replayed here. The remaining
// rows turn on a guard rather than on ordering, and each has its own test:
//
//	29, 30  replay horizon        -> TestReplayHorizonGuardsCreationOnly,
//	                                 TestValidationPrecedence
//	31, 32  fencing               -> TestFencePrecedesPayloadEquality,
//	                                 TestCrossKindFencedRaces
//	33      capture over ceiling  -> TestValidateCapture, TestValidationPrecedence
//	34      evidence-window close -> same transition as row 21, plus
//	                                 TestSettlementMoneyValidate's EXPOSURE_ONLY case
//	35      crash before commit   -> TestCommitBeforeResponseCrash
func TestCrashAndOrderingMatrix(t *testing.T) {
	cases := []orderingCase{
		{Row: 1, Name: "authorize", Seq: na(OpAuthorize),
			WantState: AuthorizationActive, WantStatus: 200, WantCode: CodeAuthorized},
		{Row: 2, Name: "duplicate equal authorize", Seq: []step{{OpAuthorize, PayloadNA}, {OpAuthorize, PayloadEqual}},
			WantState: AuthorizationActive, WantStatus: 200, WantCode: CodeStoredResult},
		{Row: 3, Name: "duplicate divergent authorize", Seq: []step{{OpAuthorize, PayloadNA}, {OpAuthorize, PayloadDivergent}},
			WantState: AuthorizationActive, WantStatus: 409, WantCode: CodeSemanticsConflict},
		{Row: 4, Name: "authorize then cancel", Seq: na(OpAuthorize, OpCancel),
			WantState: AuthorizationCancelled, WantStatus: 200, WantCode: CodeCancelled},
		{Row: 5, Name: "REORDERED cancel before authorize", Seq: na(OpCancel, OpAuthorize),
			WantState: AuthorizationCancelled, WantStatus: 409, WantCode: CodeAuthorizationCancelled},
		{Row: 6, Name: "duplicate cancel", Seq: na(OpCancel, OpCancel),
			WantState: AuthorizationCancelled, WantStatus: 200, WantCode: CodeStoredResult},
		{Row: 7, Name: "authorize cancel authorize", Seq: na(OpAuthorize, OpCancel, OpAuthorize),
			WantState: AuthorizationCancelled, WantStatus: 409, WantCode: CodeAuthorizationCancelled},
		{Row: 8, Name: "authorize then capture", Seq: na(OpAuthorize, OpCapture),
			WantState: AuthorizationCaptured, WantStatus: 200, WantCode: CodeCaptured, WantMoneyOps: 1},
		{Row: 9, Name: "duplicate equal capture", Seq: []step{{OpAuthorize, PayloadNA}, {OpCapture, PayloadNA}, {OpCapture, PayloadEqual}},
			WantState: AuthorizationCaptured, WantStatus: 200, WantCode: CodeStoredResult, WantMoneyOps: 1},
		{Row: 10, Name: "duplicate divergent capture", Seq: []step{{OpAuthorize, PayloadNA}, {OpCapture, PayloadNA}, {OpCapture, PayloadDivergent}},
			WantState: AuthorizationCaptured, WantStatus: 409, WantCode: CodeCaptureConflict, WantMoneyOps: 1},
		{Row: 11, Name: "cancel over capture", Seq: na(OpAuthorize, OpCapture, OpCancel),
			WantState: AuthorizationCaptured, WantStatus: 409, WantCode: CodeCancelOverCapture, WantMoneyOps: 1},
		{Row: 12, Name: "release over capture", Seq: na(OpAuthorize, OpCapture, OpRelease),
			WantState: AuthorizationCaptured, WantStatus: 409, WantCode: CodeAlreadyCaptured, WantMoneyOps: 1},
		{Row: 13, Name: "authorize then release", Seq: na(OpAuthorize, OpRelease),
			WantState: AuthorizationReleased, WantStatus: 200, WantCode: CodeReleased},
		{Row: 14, Name: "capture over release is platform loss", Seq: na(OpAuthorize, OpRelease, OpCapture),
			WantState: AuthorizationReleased, WantStatus: 409, WantCode: CodeAlreadyReleased},
		{Row: 15, Name: "cancel over release is money-equivalent", Seq: na(OpAuthorize, OpRelease, OpCancel),
			WantState: AuthorizationReleased, WantStatus: 200, WantCode: CodeStoredResult},
		{Row: 16, Name: "capture over tombstone pages", Seq: na(OpCancel, OpCapture),
			WantState: AuthorizationCancelled, WantStatus: 409, WantCode: CodeAuthorizationCancelled},
		{Row: 17, Name: "release over tombstone is money-equivalent", Seq: na(OpCancel, OpRelease),
			WantState: AuthorizationCancelled, WantStatus: 200, WantCode: CodeStoredResult},
		{Row: 18, Name: "strand", Seq: na(OpAuthorize, OpStrand),
			WantState: AuthorizationStranded, WantStatus: 200, WantCode: CodeStranded},
		{Row: 19, Name: "cancel a stranded hold", Seq: na(OpAuthorize, OpStrand, OpCancel),
			WantState: AuthorizationStranded, WantStatus: 409, WantCode: CodeStrandedNeedsResolution},
		{Row: 20, Name: "resolve stranded to capture", Seq: na(OpAuthorize, OpStrand, OpCapture),
			WantState: AuthorizationCaptured, WantStatus: 200, WantCode: CodeCaptured, WantMoneyOps: 1},
		{Row: 21, Name: "resolve stranded to audited release", Seq: na(OpAuthorize, OpStrand, OpRelease),
			WantState: AuthorizationReleased, WantStatus: 200, WantCode: CodeReleased},
		{Row: 22, Name: "release after stranded capture", Seq: na(OpAuthorize, OpStrand, OpCapture, OpRelease),
			WantState: AuthorizationCaptured, WantStatus: 409, WantCode: CodeAlreadyCaptured, WantMoneyOps: 1},
		{Row: 23, Name: "capture after stranded release", Seq: na(OpAuthorize, OpStrand, OpRelease, OpCapture),
			WantState: AuthorizationReleased, WantStatus: 409, WantCode: CodeAlreadyReleased},
		{Row: 24, Name: "capture with no authorize", Seq: na(OpCapture),
			WantState: AuthorizationAbsent, WantStatus: 409, WantCode: CodeUnknownAuthorization},
		{Row: 25, Name: "release with no authorize", Seq: na(OpRelease),
			WantState: AuthorizationAbsent, WantStatus: 409, WantCode: CodeUnknownAuthorization},
		{Row: 26, Name: "authorize committed, response lost, core cancels", Seq: na(OpAuthorize, OpCancel),
			WantState: AuthorizationCancelled, WantStatus: 200, WantCode: CodeCancelled},
		{Row: 27, Name: "authorize committed, response lost, core retries", Seq: []step{{OpAuthorize, PayloadNA}, {OpAuthorize, PayloadEqual}},
			WantState: AuthorizationActive, WantStatus: 200, WantCode: CodeStoredResult},
		{Row: 28, Name: "authorize never committed, core cancels", Seq: na(OpCancel),
			WantState: AuthorizationCancelled, WantStatus: 200, WantCode: CodeCancelledTombstone},
		{Row: 36, Name: "billing crashed after capture commit, redelivery", Seq: []step{{OpAuthorize, PayloadNA}, {OpCapture, PayloadNA}, {OpCapture, PayloadEqual}},
			WantState: AuthorizationCaptured, WantStatus: 200, WantCode: CodeStoredResult, WantMoneyOps: 1},
	}

	for _, tc := range cases {
		state := AuthorizationAbsent
		var last AuthorizationOutcome
		moneyOps := 0
		for _, s := range tc.Seq {
			out, ok := TransitionAuthorization(state, s.Op, s.Payload)
			if !ok {
				t.Fatalf("row %d (%s): no outcome for %q/%q", tc.Row, tc.Name, state, s.Op)
			}
			if out.MovesMoney {
				moneyOps++
			}
			state = out.Next
			last = out
		}
		if state != tc.WantState {
			t.Errorf("row %d (%s): terminal state = %q, want %q", tc.Row, tc.Name, state, tc.WantState)
		}
		if last.HTTPStatus != tc.WantStatus {
			t.Errorf("row %d (%s): last status = %d, want %d", tc.Row, tc.Name, last.HTTPStatus, tc.WantStatus)
		}
		if last.Code != tc.WantCode {
			t.Errorf("row %d (%s): last code = %q, want %q", tc.Row, tc.Name, last.Code, tc.WantCode)
		}
		if moneyOps != tc.WantMoneyOps {
			t.Errorf("row %d (%s): money moved %d time(s), want %d", tc.Row, tc.Name, moneyOps, tc.WantMoneyOps)
		}
		if moneyOps > 1 {
			t.Errorf("row %d (%s): DOUBLE CHARGE — money moved %d times", tc.Row, tc.Name, moneyOps)
		}
	}
}

// TestNoSequenceMovesMoneyTwice is the property behind AZ-I2: exhaustively over
// every operation sequence up to length four, money moves at most once.
//
// TODO(B2): re-point this at the real authorization service so the property is
// asserted against the implementation, not only against the table. The
// generator below stays as the fixture.
func TestNoSequenceMovesMoneyTwice(t *testing.T) {
	ops := AllAuthorizationOps()
	var walk func(state AuthorizationState, depth, money int, trail []AuthorizationOp)
	walk = func(state AuthorizationState, depth, money int, trail []AuthorizationOp) {
		if money > 1 {
			t.Fatalf("money moved %d times over %v", money, trail)
		}
		if depth == 0 {
			return
		}
		for _, op := range ops {
			for _, rel := range []PayloadRelation{PayloadEqual, PayloadDivergent} {
				out, ok := TransitionAuthorization(state, op, rel)
				if !ok {
					t.Fatalf("no outcome for %q/%q", state, op)
				}
				next := money
				if out.MovesMoney {
					next++
				}
				walk(out.Next, depth-1, next, append(trail, op))
			}
		}
	}
	walk(AuthorizationAbsent, 4, 0, nil)
}

// TestNoTerminalStateIsEverReEntered is the immutability property (AZ-I7): once
// terminal, a charge_event_id's state is fixed for every subsequent operation.
func TestNoTerminalStateIsEverReEntered(t *testing.T) {
	for _, from := range AllAuthorizationStates() {
		if !from.IsTerminal() {
			continue
		}
		for _, op := range AllAuthorizationOps() {
			for _, rel := range []PayloadRelation{PayloadNA, PayloadEqual, PayloadDivergent} {
				out, _ := TransitionAuthorization(from, op, rel)
				if out.Next != from {
					t.Errorf("terminal %q + %q/%q moved to %q", from, op, rel, out.Next)
				}
				if out.MovesMoney {
					t.Errorf("terminal %q + %q/%q moved money", from, op, rel)
				}
			}
		}
	}
}

// TestCaptureCeilingIsTheOnlyMoneyGuard replaces the deleted ValidateCapture and
// its test.
//
// That helper checked only `0 <= customer_charge <= authorized_amount`, ignored
// `rated_actual` entirely, and had no production caller — exactly the second,
// weaker source of truth AZ-20e exists to eliminate. Its cases are folded here,
// against the guard that actually runs, so the same shapes are still pinned and
// the ones ValidateCapture could not see (the under-charge, the misclassified
// loss) are pinned too.
func TestCaptureCeilingIsTheOnlyMoneyGuard(t *testing.T) {
	// EvidenceUnspecified, because that is what a CAPTURE carries on the wire:
	// AZ-6b/AT-19c leave release_reason and evidence_kind empty on a capture, so
	// a fixture that sets one would be refused as noncanonical before it ever
	// reached the money guard, and the test would be asserting the wrong thing.
	capture := func(rated, charge, ceiling Amount, kind LossKind, loss Amount) SettlementMoney {
		return SettlementMoney{
			RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
			RatedActual: rated, CustomerCharge: charge, AuthorizedAmount: ceiling,
			LossKind: kind, LossAmount: loss,
		}
	}
	cases := []struct {
		name        string
		money       SettlementMoney
		wantOK      bool
		wantBreaker bool
	}{
		{"exact", capture(USD(2), USD(2), USD(2), LossNone, 0), true, false},
		{"under the ceiling", capture(Cents(40), Cents(40), USD(2), LossNone, 0), true, false},
		{"a rated zero charges zero", capture(0, 0, USD(2), LossNone, 0), true, false},
		// Over the ceiling: capped, booked as REALIZED, and the breaker trips.
		{"over the ceiling, capped and booked", capture(Cents(201), USD(2), USD(2), LossRealized, Cents(1)), true, true},
		// The shape ValidateCapture answered `capture_exceeds_authorization`.
		// Here it fails the equation instead: the charge is not min(rated,
		// ceiling), and the ceiling is what it exceeded.
		{"charge above the ceiling", capture(Cents(201), Cents(201), USD(2), LossRealized, 0), false, true},
		// Negative money. ValidateCapture only ever looked at the charge.
		{"negative charge", capture(USD(2), -1, USD(2), LossNone, 0), false, false},
		{"negative rated", capture(-1, 0, USD(2), LossNone, 0), false, false},
		// Neither of the next two was expressible in ValidateCapture at all.
		{"under-charge absorbed silently", capture(USD(2), Cents(150), USD(2), LossNone, 0), false, false},
		{"realized loss with nothing to realize", capture(USD(1), USD(1), USD(2), LossRealized, USD(1)), false, false},
	}
	for _, tc := range cases {
		problem, obligations, ok := tc.money.ValidateWithObligations(ResolutionCapture)
		if ok != tc.wantOK {
			t.Errorf("%s: ok = %v (%s), want %v", tc.name, ok, problem, tc.wantOK)
		}
		if obligations.TripOverageBreaker != tc.wantBreaker {
			t.Errorf("%s: breaker = %v, want %v", tc.name, obligations.TripOverageBreaker, tc.wantBreaker)
		}
	}

	// And the code the guard hands back for the ceiling case is still AZ-28's,
	// which is the one thing ValidateCapture's callers would have used it for.
	over := withMoney(baseRequest(AuthorizationActive, OpCapture),
		capture(Cents(201), Cents(201), USD(2), LossRealized, 0))
	if got := ResolveOperation(over); got.Code != CodeCaptureExceedsAuthorized {
		t.Errorf("a charge above the ceiling = %q, want %q", got.Code, CodeCaptureExceedsAuthorized)
	}
}

// TestCorruptCeilingDoesNotTripTheBreaker pins AZ-28j's ordering. The breaker
// test is `rated_actual > authorized_amount`, which is trivially true against a
// NEGATIVE ceiling — so a record already known to be malformed would "overage"
// by construction, invalidate the pricing version, and fail every subsequent
// ENFORCED admission on that (route, provider, pricing_version) triple. Taking a
// route offline on the strength of a value the validator refuses in the very
// next statement is the disproportionate blast radius AZ-28j exists to prevent.
func TestCorruptCeilingDoesNotTripTheBreaker(t *testing.T) {
	corrupt := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
		RatedActual: USD(1), CustomerCharge: 0, AuthorizedAmount: -USD(1),
		LossKind: LossNone,
	}
	problem, obligations, ok := corrupt.ValidateWithObligations(ResolutionCapture)
	if ok {
		t.Fatal("a negative authorized_amount was accepted")
	}
	if obligations.TripOverageBreaker {
		t.Errorf("a corrupt ceiling tripped the pricing breaker (%s)", problem)
	}
	if obligations.AlertPlatformLoss {
		t.Error("a corrupt ceiling raised a platform-loss alert it has no evidence for")
	}

	// A GENUINE overage still trips it, malformed record or not: the mispricing
	// is real either way (AZ-28j's second half).
	genuine := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
		RatedActual: USD(3), CustomerCharge: USD(3), AuthorizedAmount: USD(2),
		LossKind: LossRealized, LossAmount: USD(1),
	}
	if _, obligations, ok := genuine.ValidateWithObligations(ResolutionCapture); ok || !obligations.TripOverageBreaker {
		t.Errorf("a genuine overage on a malformed record: ok=%v breaker=%v, want false/true",
			ok, obligations.TripOverageBreaker)
	}

	// The gate is on the two OPERANDS, not on "no field anywhere is negative".
	// A record with a real `rated > ceiling` and an unrelated malformed money
	// field is still a real mispricing, and AZ-28j says so in as many words. An
	// over-broad gate would suppress the trip here and leave the route serving.
	for _, tc := range []struct {
		name  string
		money SettlementMoney
	}{
		{"negative loss_amount", SettlementMoney{
			RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
			RatedActual: USD(3), CustomerCharge: USD(2), AuthorizedAmount: USD(2),
			LossKind: LossRealized, LossAmount: -USD(1),
		}},
		{"negative customer_charge", SettlementMoney{
			RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
			RatedActual: USD(3), CustomerCharge: -USD(1), AuthorizedAmount: USD(2),
			LossKind: LossRealized, LossAmount: USD(1),
		}},
		{"negative exposure_bound", SettlementMoney{
			RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
			RatedActual: USD(3), CustomerCharge: USD(2), AuthorizedAmount: USD(2),
			LossKind: LossRealized, LossAmount: USD(1), ExposureBound: -USD(1),
		}},
	} {
		problem, obligations, ok := tc.money.ValidateWithObligations(ResolutionCapture)
		if ok {
			t.Errorf("%s: a negative money field was accepted", tc.name)
		}
		if !obligations.TripOverageBreaker {
			t.Errorf("%s: a GENUINE overage (rated %s > ceiling %s) failed to trip the breaker "+
				"because an unrelated field was malformed (%s) — AZ-28j requires the trip",
				tc.name, tc.money.RatedActual, tc.money.AuthorizedAmount, problem)
		}
	}

	// The third operand input is not a money field at all: RatedActualKnown is a
	// fact ABOUT the left operand. AT-28l says `¬known ⇒ rated_actual = 0`, so a
	// record carrying `known = false` and a non-zero rated figure is asserting a
	// number it simultaneously says does not exist. Comparing THAT against the
	// ceiling is evidence of a corrupt record, not of a mispriced route, and
	// invalidating a pricing version on the strength of it would fail every
	// subsequent ENFORCED admission on the triple for no pricing reason.
	phantom := SettlementMoney{
		RatedActualKnown: false, EvidenceKind: EvidencePartial,
		RatedActual: USD(3), CustomerCharge: 0, AuthorizedAmount: USD(2),
		LossKind: LossNone,
	}
	phantomProblem, phantomObligations, phantomOK := phantom.ValidateWithObligations(ResolutionRelease)
	if phantomOK {
		t.Fatalf("a record with no rated figure but a non-zero rated_actual was accepted")
	}
	if phantomObligations.TripOverageBreaker {
		t.Errorf("a PHANTOM rated figure tripped the pricing breaker (%s); the record itself "+
			"says the number does not exist (AT-28l), so it is not evidence of an overage",
			phantomProblem)
	}
	if phantomObligations.AlertPlatformLoss {
		t.Error("a phantom rated figure raised a platform-loss alert it has no evidence for")
	}
}

// TestReplayHorizonGuardsCreationOnly pins AZ-18/AZ-19. The horizon guards row
// CREATION; inverting it would 410 on operations that already settled and make
// reconciliation report drift that does not exist. A live (ACTIVE/STRANDED) row
// is equally exempt: refusing a stale Capture against a live hold would leave
// that hold stranded forever for a retention reason.
func TestReplayHorizonGuardsCreationOnly(t *testing.T) {
	const horizon = 30 * 24 * 3600
	const skew = 300
	staleAge := int64(horizon + 1)

	d := CheckReplayHorizon(staleAge, horizon, skew, RowAbsent)
	if d.Admit || d.HTTPStatus != 410 || d.Code != CodeOutsideReplayHorizon {
		t.Errorf("stale creating operation = %+v, want refused 410 %q", d, CodeOutsideReplayHorizon)
	}
	if !d.CacheControlNoStore {
		t.Error("a 410 refusal must carry Cache-Control: no-store; a cached 410 poisons later operations")
	}

	// A TERMINAL row has a stored result, so the horizon is bypassed by
	// returning it.
	if d := CheckReplayHorizon(staleAge, horizon, skew, RowTerminal); !d.Admit || d.Code != CodeStoredResult {
		t.Errorf("stale operation against a terminal row = %+v, want the stored result (AZ-19)", d)
	}
	// A LIVE row has NO stored result — it is ACTIVE or STRANDED and still
	// awaiting resolution — so it must be admitted to CONTINUE PROCESSING.
	// Answering CodeStoredResult here would tell the caller its operation had
	// already been applied, so a stale-but-valid Capture would be acked without
	// ever settling the hold, stranding it forever while everyone believed it
	// was resolved.
	if d := CheckReplayHorizon(staleAge, horizon, skew, RowLive); !d.Admit || d.Code != CodeContinueProcessing {
		t.Errorf("stale operation against a live row = %+v, want admitted with %q (AZ-18a)", d, CodeContinueProcessing)
	}
	if CheckReplayHorizon(staleAge, horizon, skew, RowLive).Code == CodeStoredResult {
		t.Error("a live row must never report a stored result; there is none")
	}

	future := CheckReplayHorizon(-(skew + 1), horizon, skew, RowAbsent)
	if future.Admit || future.HTTPStatus != 422 {
		t.Errorf("far-future epoch = %+v, want refused 422 (AZ-20)", future)
	}
	if !future.CacheControlNoStore {
		t.Error("a 422 epoch refusal must carry Cache-Control: no-store")
	}
	// The epoch check precedes the presence exemption: a future epoch is an
	// indefinite replay licence whatever the row says.
	if CheckReplayHorizon(-(skew + 1), horizon, skew, RowTerminal).Admit {
		t.Error("a far-future epoch was admitted because a terminal row existed")
	}

	if d := CheckReplayHorizon(60, horizon, skew, RowAbsent); !d.Admit {
		t.Errorf("fresh operation = %+v, want admitted", d)
	}
	if CheckReplayHorizon(60, horizon, skew, RowAbsent).CacheControlNoStore {
		t.Error("an admitted operation should not force no-store")
	}
}

func TestPresenceOf(t *testing.T) {
	cases := map[AuthorizationState]RowPresence{
		AuthorizationAbsent:    RowAbsent,
		AuthorizationActive:    RowLive,
		AuthorizationStranded:  RowLive,
		AuthorizationCaptured:  RowTerminal,
		AuthorizationReleased:  RowTerminal,
		AuthorizationCancelled: RowTerminal,
	}
	for _, s := range AllAuthorizationStates() {
		if got := PresenceOf(s); got != cases[s] {
			t.Errorf("PresenceOf(%q) = %q, want %q", s, got, cases[s])
		}
	}
}

// TestRetentionPolicyOrdering pins AZ-11/AZ-I10. A tombstone reaped inside the
// replay horizon lets a delayed authorize create a NEW authorization over an
// already-compensated operation.
func TestRetentionPolicyOrdering(t *testing.T) {
	good := RetentionPolicy{
		ReplayHorizonSeconds:     30 * 24 * 3600,
		TombstoneRetentionSecond: 400 * 24 * 3600,
		ClientRetryBudgetSeconds: 3600,
		DispatcherRetentionSec:   14 * 24 * 3600,
		DisasterReplayWindowSec:  30 * 24 * 3600,
	}
	if problem, ok := good.Validate(); !ok {
		t.Errorf("recommended policy rejected: %s", problem)
	}

	bad := good
	bad.TombstoneRetentionSecond = good.ReplayHorizonSeconds - 1
	if _, ok := bad.Validate(); ok {
		t.Error("tombstone_retention < replay_horizon was accepted; AZ-11 requires a boot-time rejection")
	}

	bad = good
	bad.TombstoneRetentionSecond = good.DisasterReplayWindowSec - 1
	if _, ok := bad.Validate(); ok {
		t.Error("tombstone_retention < disaster_replay_window was accepted")
	}

	// A non-positive window is inverted, not lenient: a zero replay horizon
	// rejects every operation and a zero retention reaps every tombstone.
	for _, f := range []func(*RetentionPolicy){
		func(p *RetentionPolicy) { p.ReplayHorizonSeconds = 0 },
		func(p *RetentionPolicy) { p.TombstoneRetentionSecond = -1 },
		func(p *RetentionPolicy) { p.ClientRetryBudgetSeconds = 0 },
		func(p *RetentionPolicy) { p.DispatcherRetentionSec = -5 },
		func(p *RetentionPolicy) { p.DisasterReplayWindowSec = 0 },
	} {
		p := good
		f(&p)
		if _, ok := p.Validate(); ok {
			t.Errorf("a non-positive retention window was accepted: %+v", p)
		}
	}
}

func TestStatusLeaseAdmission(t *testing.T) {
	const now = 1_700_000_000
	base := StatusLease{
		Status:       SubjectStatusOK,
		FreezeEpoch:  7,
		IssuedAtUnix: now - 30,
		NotAfterUnix: now + 30,
	}

	if !base.LeaseAdmits(now, 7) {
		t.Error("fresh OK lease at the observed epoch should admit")
	}
	if base.LeaseAdmits(now, 8) {
		t.Error("a freeze-epoch bump must invalidate an outstanding lease (AZ-34)")
	}
	if base.LeaseAdmits(base.NotAfterUnix, 7) {
		t.Error("an expired lease must not admit (AZ-33)")
	}
	for _, s := range []SubjectStatus{SubjectStatusFrozen, SubjectStatusInDebt, SubjectStatusUnknown} {
		l := base
		l.Status = s
		if l.LeaseAdmits(now, 7) {
			t.Errorf("status %q must not admit a free attempt", s)
		}
	}
}

func TestStatusLeaseBound(t *testing.T) {
	const now = 1_700_000_000
	l := StatusLease{IssuedAtUnix: now, NotAfterUnix: now + 60}

	if problem, ok := l.ValidateLeaseBound(120, 300); !ok {
		t.Errorf("60s lease under a 120s/300s bound rejected: %s", problem)
	}
	if _, ok := l.ValidateLeaseBound(30, 300); ok {
		t.Error("a lease longer than the freeze propagation bound was accepted (AZ-35)")
	}
	if _, ok := l.ValidateLeaseBound(300, 30); ok {
		t.Error("a lease longer than the activation cache bound was accepted (AZ-35)")
	}
}

// TestAdmissionRefusalsAreDistinguishable pins AZ-31: 503 for unavailability is
// never collapsed into 402. Telling a funded customer to buy credits because
// billing was unreachable is an accuracy failure, not a UX nit.
func TestAdmissionRefusalsAreDistinguishable(t *testing.T) {
	for _, r := range AdmissionRefusals() {
		if r.Code == "" || r.Rule == "" {
			t.Errorf("refusal %q is missing a code or a rule", r.Condition)
		}
		if r.HTTPStatus == 503 && !r.RetryAfter {
			t.Errorf("refusal %q is 503 without Retry-After", r.Condition)
		}
		if r.HTTPStatus == 402 && r.RetryAfter {
			t.Errorf("refusal %q is 402 with Retry-After; 402 is not a transient condition", r.Condition)
		}
	}

	var unavailable, insufficient int
	for _, r := range AdmissionRefusals() {
		switch r.HTTPStatus {
		case 503:
			unavailable++
		case 402:
			insufficient++
		}
	}
	if unavailable == 0 || insufficient == 0 {
		t.Fatal("the refusal table must distinguish 503 unavailability from 402 insufficiency (AZ-31)")
	}
}

// ── Validation precedence and billing-side fencing ──────────────────────────

// coreFor builds a well-formed semantic core for op. Tests mutate a field to
// produce divergence rather than declaring a relation, so the resolver always
// DERIVES what it acts on (AZ-20c).
func coreFor(op AuthorizationOp) map[string]string {
	m := map[string]string{}
	for _, f := range SemanticCoreFor(op) {
		m[f] = "v:" + f
	}
	return m
}

func diverge(m map[string]string, field string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	out[field] = "DIFFERENT"
	return out
}

// baseCaptureMoney is a valid capture: charge equals the rated cost, which is
// under the ceiling, so no loss and no breaker obligation. A capture always has
// a rated figure — you rated it in order to charge it.
func baseCaptureMoney() SettlementMoney {
	return SettlementMoney{
		RatedActualKnown: true,
		RatedActual:      Cents(40), CustomerCharge: Cents(40),
		AuthorizedAmount: USD(2), LossKind: LossNone,
	}
}

// baseReleaseMoney is a valid release: the provider reported the interaction
// cost nothing, so the rated figure is a KNOWN zero and no loss was absorbed.
func baseReleaseMoney() SettlementMoney {
	return SettlementMoney{
		RatedActualKnown: true, RatedActual: 0,
		EvidenceKind:     EvidenceAuthoritative,
		AuthorizedAmount: USD(2), LossKind: LossNone,
	}
}

// releaseMoney builds a release money record with the evidence coherence the
// caller asks for, so tests state the evidence they mean rather than inheriting
// a default that may not match.
func releaseMoney(known bool, rated Amount, ev EvidenceKind, kind LossKind, amounts ...Amount) SettlementMoney {
	m := SettlementMoney{
		RatedActualKnown: known, RatedActual: rated,
		EvidenceKind: ev, AuthorizedAmount: USD(2), LossKind: kind,
	}
	if len(amounts) > 0 {
		switch kind {
		case LossRealized:
			m.LossAmount = amounts[0]
		case LossEstimated:
			m.LossEstimate = amounts[0]
		case LossExposureOnly:
			m.ExposureBound = amounts[0]
		case LossNone:
			// no loss amount to record
		}
	}
	return m
}

// resolutionFor builds a canonical typed payload for a resolution op. Because
// the semantic core AND the money record are both derived from it, a test
// cannot accidentally assert one thing for equality and another for money.
func resolutionFor(op AuthorizationOp) *ResolutionPayload {
	p := &ResolutionPayload{
		Resolution: ResolutionCapture, ExecutionID: "exec-1",
		ClientRequestID: "cli-1", Currency: "USD",
		Money:          baseCaptureMoney(),
		PricingVersion: "pv-1", SettlementPolicyVersion: "sp-1",
	}
	if op == OpRelease {
		p.Resolution = ResolutionRelease
		p.Money = baseReleaseMoney()
		p.ReleaseReason = "provider_rejected"
	}
	return p
}

// baseRequest builds an equal-payload request: stored and incoming payloads
// match because they are the same content, not because a flag says so.
func baseRequest(from AuthorizationState, op AuthorizationOp) OperationRequest {
	r := OperationRequest{
		From: from, Op: op,
		AgeSeconds: 60, HorizonSeconds: 30 * 24 * 3600, ClockSkewSeconds: 300,
		FenceToken: 5, HighestFenceSeen: 5,
	}
	if op == OpCapture || op == OpRelease {
		r.StoredResolution = resolutionFor(op)
		r.IncomingResolution = resolutionFor(op)
		return r
	}
	r.StoredCore = coreFor(op)
	r.IncomingCore = coreFor(op)
	return r
}

// withMoney replaces the incoming (and stored, to keep them equal) money record.
func withMoney(r OperationRequest, m SettlementMoney) OperationRequest {
	if r.IncomingResolution == nil {
		return r
	}
	in := *r.IncomingResolution
	in.Money = m
	r.IncomingResolution = &in
	if r.StoredResolution != nil {
		st := *r.StoredResolution
		st.Money = m
		r.StoredResolution = &st
	}
	return r
}

// withDivergentPayload makes the incoming payload differ in one money field.
func withDivergentPayload(r OperationRequest) OperationRequest {
	if r.IncomingResolution != nil {
		in := *r.IncomingResolution
		// A different charge is a different financial statement — the clearest
		// possible divergence, and one the money validator still accepts so the
		// test exercises the payload rule rather than the amount guard.
		in.Money.RatedActual = Cents(41)
		in.Money.CustomerCharge = Cents(41)
		if in.Resolution == ResolutionRelease {
			in.Money = baseReleaseMoney()
			in.ReleaseReason = "different_reason"
		}
		r.IncomingResolution = &in
		return r
	}
	core := SemanticCoreFor(r.Op)
	if len(core) == 0 {
		// Cancel and Strand have empty cores, so nothing can diverge; leave as
		// is and let the caller's expectation reflect that.
		return r
	}
	// Diverge a field this operation actually compares. Picking a fixed name
	// silently produced NO divergence for Authorize, whose core does not
	// include customer_charge — so the divergent-retry assertions passed
	// vacuously.
	r.IncomingCore = diverge(r.IncomingCore, core[0])
	return r
}

// withNoStoredPayload models "nothing stored yet" (PayloadNA).
func withNoStoredPayload(r OperationRequest) OperationRequest {
	r.StoredCore = nil
	r.StoredResolution = nil
	return r
}

// TestValidationPrecedence pins the one normative guard order (ADR-0001 §7).
// Two guards can fire on the same request, and which one answers changes what
// the caller does next — so the order is contract, not implementation detail.
func TestValidationPrecedence(t *testing.T) {
	// A far-future epoch beats everything, including a stored terminal result.
	r := baseRequest(AuthorizationCaptured, OpCapture)
	r.AgeSeconds = -(r.ClockSkewSeconds + 1)
	got := ResolveOperation(r)
	if got.DecidedBy != StepEpochSanity || got.HTTPStatus != 422 {
		t.Errorf("future epoch over a terminal row decided by %s (%d), want %s/422",
			got.DecidedBy, got.HTTPStatus, StepEpochSanity)
	}

	// A stored terminal result beats the replay horizon (AZ-19).
	r = baseRequest(AuthorizationCaptured, OpCapture)
	r.AgeSeconds = r.HorizonSeconds + 1
	got = ResolveOperation(r)
	if got.DecidedBy != StepStoredResult || got.HTTPStatus != 200 {
		t.Errorf("stale replay of a stored capture decided by %s (%d), want %s/200",
			got.DecidedBy, got.HTTPStatus, StepStoredResult)
	}

	// unknown_authorization beats the replay horizon for the operations that
	// never create a row: a stale Capture must read as a settlement bug, not a
	// retention artefact.
	for _, op := range []AuthorizationOp{OpCapture, OpRelease, OpStrand} {
		r := baseRequest(AuthorizationAbsent, op)
		r.AgeSeconds = r.HorizonSeconds + 1
		r.FenceToken, r.HighestFenceSeen = 0, 0
		got := ResolveOperation(r)
		if got.DecidedBy != StepUnknownRow || got.Code != CodeUnknownAuthorization {
			t.Errorf("stale %s against no row decided by %s (%q), want %s/%q",
				op, got.DecidedBy, got.Code, StepUnknownRow, CodeUnknownAuthorization)
		}
	}

	// The horizon does apply to the two operations that DO create a row.
	for _, op := range []AuthorizationOp{OpAuthorize, OpCancel} {
		r := baseRequest(AuthorizationAbsent, op)
		r.AgeSeconds = r.HorizonSeconds + 1
		got := ResolveOperation(r)
		if got.DecidedBy != StepReplayHorizon || got.HTTPStatus != 410 {
			t.Errorf("stale creating %s decided by %s (%d), want %s/410",
				op, got.DecidedBy, got.HTTPStatus, StepReplayHorizon)
		}
		if !got.CacheControlNoStore {
			t.Errorf("the 410 for %s must carry Cache-Control: no-store", op)
		}
	}

	// The amount guard runs last, and only once the transition is legal.
	// RatedActualKnown is set because AT-28l makes it true on EVERY capture: a
	// capture rated the usage in order to charge for it. Without it the record
	// asserts a figure it also says does not exist, which is a corrupt record
	// rather than the ceiling overage this case is about.
	r = withMoney(baseRequest(AuthorizationActive, OpCapture), SettlementMoney{
		RatedActualKnown: true,
		RatedActual:      USD(3), CustomerCharge: USD(3), AuthorizedAmount: USD(2),
	})
	got = ResolveOperation(r)
	if got.DecidedBy != StepAmountGuard || got.Code != CodeCaptureExceedsAuthorized {
		t.Errorf("over-ceiling capture decided by %s (%q), want %s/%q",
			got.DecidedBy, got.Code, StepAmountGuard, CodeCaptureExceedsAuthorized)
	}
	if !got.Obligations.TripOverageBreaker {
		t.Error("an over-ceiling capture must trip the overage circuit breaker (AZ-29)")
	}
	// A refused capture over a tombstone is decided by the transition table,
	// not the amount guard — the state conflict is the more specific answer.
	r = withMoney(baseRequest(AuthorizationCancelled, OpCapture), SettlementMoney{
		RatedActual: USD(3), CustomerCharge: USD(3), AuthorizedAmount: USD(2),
	})
	got = ResolveOperation(r)
	if got.Code != CodeAuthorizationCancelled {
		t.Errorf("capture over a tombstone = %q, want %q", got.Code, CodeAuthorizationCancelled)
	}
}

// TestReleaseMoneyIsValidated pins AZ-28i. ResolveOperation used to return
// immediately for every non-Capture operation, so a Release NEVER reached money
// validation — and the test suite's own fixture proved it, because it reused a
// capture money record carrying a non-zero customer charge for Release and the
// Release succeeded.
func TestReleaseMoneyIsValidated(t *testing.T) {
	// A release that charges the customer is impossible.
	r := withMoney(baseRequest(AuthorizationActive, OpRelease), SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
		CustomerCharge: Cents(40), AuthorizedAmount: USD(2), LossKind: LossNone,
	})
	got := ResolveOperation(r)
	if got.HTTPStatus < 400 {
		t.Errorf("a RELEASE carrying a customer charge was accepted: %+v", got)
	}
	if got.DecidedBy != StepAmountGuard {
		t.Errorf("decided by %s, want the money guard", got.DecidedBy)
	}
	if got.Obligations.TripOverageBreaker {
		t.Error("an under-ceiling release error must not trip the pricing breaker (AT-28f)")
	}

	// The AT-28d evasion path: a release absorbing an evidenced provider cost
	// while classifying it as NONE.
	r = withMoney(baseRequest(AuthorizationActive, OpRelease),
		releaseMoney(true, USD(1), EvidenceAuthoritative, LossNone))
	if got := ResolveOperation(r); got.HTTPStatus < 400 {
		t.Errorf("a RELEASE absorbing an unclassified rated cost was accepted: %+v", got)
	}

	// Correctly classified, it is accepted and the loss becomes an obligation.
	r = withMoney(baseRequest(AuthorizationActive, OpRelease),
		releaseMoney(true, USD(1), EvidenceAuthoritative, LossRealized, USD(1)))
	got = ResolveOperation(r)
	if got.HTTPStatus != 200 {
		t.Fatalf("a well-formed release was refused: %+v", got)
	}
	assertEq(t, "release realized loss obligation", got.Obligations.RecordRealizedLoss, USD(1))
	if !got.Obligations.AlertPlatformLoss {
		t.Error("an absorbed provider cost must be alerted")
	}

	// A release with no payload at all asserts nothing verifiable.
	bare := baseRequest(AuthorizationActive, OpRelease)
	bare.IncomingResolution = nil
	if got := ResolveOperation(bare); got.Code != CodeNoncanonicalPayload {
		t.Errorf("a payload-less release = %q, want %q", got.Code, CodeNoncanonicalPayload)
	}

	// A Release carrying a CAPTURE payload is noncanonical, not divergent.
	crossed := baseRequest(AuthorizationActive, OpRelease)
	swapped := *crossed.IncomingResolution
	swapped.Resolution = ResolutionCapture
	crossed.IncomingResolution = &swapped
	if got := ResolveOperation(crossed); got.Code != CodeNoncanonicalPayload {
		t.Errorf("a release bearing a capture payload = %q, want %q", got.Code, CodeNoncanonicalPayload)
	}

	// A release missing its reason/evidence is refused (AZ-I3).
	incomplete := baseRequest(AuthorizationActive, OpRelease)
	stripped := *incomplete.IncomingResolution
	stripped.ReleaseReason = ""
	incomplete.IncomingResolution = &stripped
	if got := ResolveOperation(incomplete); got.Code != CodeNoncanonicalPayload {
		t.Errorf("a release without a reason = %q, want %q", got.Code, CodeNoncanonicalPayload)
	}
}

// TestCanonicalityGatesStoredResult pins AZ-20h and AZ-20g together — the two
// halves of the same hole.
//
// A Release carrying a CAPTURE payload whose other fields matched a stored
// capture used to be answered `200 stored`: canonicality ran at step 7, AFTER
// the stored-result short-circuit at step 2, and `resolution` was absent from the
// semantic core so the two payloads compared EQUAL. The result was that a
// message asserting the opposite financial outcome was acknowledged as an
// already-applied duplicate.
//
// Both fixes are asserted: the check now runs before the short-circuit, and the
// resolution kind is part of the core so the comparison would diverge anyway.
func TestCanonicalityGatesStoredResult(t *testing.T) {
	// A stored CAPTURED authorization, and a Release arriving with a payload
	// whose every other field matches it.
	crossed := baseRequest(AuthorizationCaptured, OpRelease)
	stored := resolutionFor(OpCapture)
	crossed.StoredResolution = stored
	mismatched := *stored // a CAPTURE payload, carried by a Release
	crossed.IncomingResolution = &mismatched

	got := ResolveOperation(crossed)
	if got.HTTPStatus == 200 {
		t.Fatalf("a Release bearing a Capture payload was answered %d %q — it asserts the opposite outcome (AZ-20h)",
			got.HTTPStatus, got.Code)
	}
	if got.Code != CodeNoncanonicalPayload {
		t.Errorf("code = %q, want %q", got.Code, CodeNoncanonicalPayload)
	}
	if got.DecidedBy != StepCanonicality {
		t.Errorf("decided by %s, want %s — canonicality must precede the stored-result step",
			got.DecidedBy, StepCanonicality)
	}
	if got.Next != AuthorizationCaptured {
		t.Errorf("a noncanonical refusal mutated state to %q", got.Next)
	}

	// AZ-20g is the second, independent half: the resolution kind is part of the
	// semantic core, so two payloads differing ONLY in kind diverge.
	//
	// This needs its own scenario. Above, the stored payload is itself a capture
	// (the row is CAPTURED), so stored and incoming genuinely match — which is
	// exactly why precedence has to do the work there. Here the stored payload is
	// a release and the incoming one a capture, and the comparison must say so.
	if !contains(SemanticCoreFor(OpRelease), "resolution") {
		t.Error("the resolution kind must be part of the semantic core (AZ-20g)")
	}
	kindOnly := baseRequest(AuthorizationReleased, OpRelease)
	asCapture := *kindOnly.IncomingResolution
	asCapture.Resolution = ResolutionCapture
	kindOnly.IncomingResolution = &asCapture
	if rel := kindOnly.PayloadRelationOf(); rel != PayloadDivergent {
		t.Errorf("payloads differing only in resolution kind compared %q, want %q (AZ-20g)",
			rel, PayloadDivergent)
	}

	// Epoch sanity still precedes canonicality: a far-future epoch is rejected
	// before anything is parsed.
	futureAndCrossed := crossed
	futureAndCrossed.AgeSeconds = -(crossed.ClockSkewSeconds + 1)
	if got := ResolveOperation(futureAndCrossed); got.DecidedBy != StepEpochSanity {
		t.Errorf("a future epoch on a noncanonical message decided by %s, want %s",
			got.DecidedBy, StepEpochSanity)
	}

	// Fence precedence still precedes the transition table for canonical
	// messages, so that relative order is unchanged too.
	fenced := baseRequest(AuthorizationActive, OpCapture)
	fenced.FenceToken, fenced.HighestFenceSeen = 3, 9
	if got := ResolveOperation(fenced); got.DecidedBy != StepFence {
		t.Errorf("a fenced-out canonical capture decided by %s, want %s", got.DecidedBy, StepFence)
	}

	// A canonical, genuinely equal replay still short-circuits to the stored
	// result — the fix must not break legitimate idempotency.
	replay := baseRequest(AuthorizationCaptured, OpCapture)
	if got := ResolveOperation(replay); got.DecidedBy != StepStoredResult || got.HTTPStatus != 200 {
		t.Errorf("a canonical equal replay decided by %s (%d), want %s/200",
			got.DecidedBy, got.HTTPStatus, StepStoredResult)
	}
}

// TestEstimatedLossBound pins AT-28k, the zero-rated heuristic case.
//
// `rated_actual` is what the catalog computed from OBSERVED usage. When usage is
// unobservable — a stream truncated before any usage block arrived — there is no
// rated figure, and `loss_estimate` is the only quantity there is. Bounding it by
// a zero `rated_actual` would forbid the exact outcome ESTIMATED exists for, so
// the zero case is bounded by the authorization ceiling instead.
func TestEstimatedLossBound(t *testing.T) {
	// Rated figure present: the estimate may not exceed it.
	withRated := releaseMoney(true, USD(1), EvidencePartial, LossEstimated, Cents(50))
	if problem, _, ok := withRated.ValidateWithObligations(ResolutionRelease); !ok {
		t.Fatalf("an estimate under the rated cost was rejected: %s", problem)
	}
	over := withRated
	over.LossEstimate = USD(2)
	if _, _, ok := over.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("an estimate exceeding the evidenced rated cost was accepted (AT-28k)")
	}

	// No rated figure: the estimate is bounded by the ceiling, not by zero.
	noRated := releaseMoney(false, 0, EvidencePartial, LossEstimated, USD(1))
	if problem, _, ok := noRated.ValidateWithObligations(ResolutionRelease); !ok {
		t.Fatalf("a heuristic estimate with no rated figure was rejected: %s — this is the case ESTIMATED exists for (AT-28k)",
			problem)
	}
	atCeiling := noRated
	atCeiling.LossEstimate = USD(2)
	if _, _, ok := atCeiling.ValidateWithObligations(ResolutionRelease); !ok {
		t.Error("an estimate equal to the ceiling was rejected")
	}
	overCeiling := noRated
	overCeiling.LossEstimate = USD(3)
	if _, _, ok := overCeiling.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("an estimate above the ceiling was accepted; we cannot lose more than we would spend (AT-28k)")
	}

	// A zero estimate asserts nothing.
	empty := noRated
	empty.LossEstimate = 0
	if _, _, ok := empty.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("loss_kind ESTIMATED with a zero estimate was accepted (AT-28k)")
	}
}

// TestCaptureEstimatedLossIsBounded is the regression for an UNBOUNDED
// loss_estimate on a CAPTURE.
//
// AT-28k's bound lived inside Validate's ResolutionRelease arm, so nothing
// applied it to a capture. The reachable shape was ordinary: a settlement that
// stayed under its ceiling (`rated <= authorized`, so the overage arm never
// runs and loss_kind is legitimately not REALIZED), classified ESTIMATED on
// partial evidence — which AT-28a expressly admits on a CAPTURE and AT-28b
// explains, because a truncated stream still prices the part that arrived and
// that figure is a FLOOR under a cost we cannot pin down. Nothing bounded the
// estimate: the shape check only requires it to be the single populated column
// and non-negative. So an arbitrarily large figure validated, persisted, and
// came back out of GET /internal/v1/authorizations/{id} as a settled money
// record — a platform-loss number with no evidence behind it, on an operational
// dashboard AT-28's whole discrimination exists to keep honest.
//
// The bound is AT-28k's, not an invention: CAPTURE implies a rated figure
// exists (AT-28l), so the `rated_actual_known` branch is the operative one and
// the estimate is bounded by `rated_actual`.
func TestCaptureEstimatedLossIsBounded(t *testing.T) {
	// A capture under its ceiling, classified ESTIMATED, in the shape the WIRE
	// carries: evidence_kind omitted, because AZ-6b leaves it empty on a capture
	// and AT-28l says an omitted kind constrains nothing. This is a legitimate
	// settlement and must stay legitimate.
	base := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
		RatedActual: USD(1), CustomerCharge: USD(1), AuthorizedAmount: USD(2),
		LossKind: LossEstimated, LossEstimate: Cents(50),
	}
	problem, obligations, ok := base.ValidateWithObligations(ResolutionCapture)
	if !ok {
		t.Fatalf("a well-formed ESTIMATED capture was refused: %s", problem)
	}
	if obligations.TripOverageBreaker {
		t.Error("an under-ceiling capture tripped the pricing breaker (AZ-28j)")
	}
	if obligations.RecordRealizedLoss != 0 {
		t.Error("an ESTIMATED loss must not be booked as realized (AT-28)")
	}

	// The estimate may equal the rated figure it bounds, and no more.
	atBound := base
	atBound.LossEstimate = USD(1)
	if problem, _, ok := atBound.ValidateWithObligations(ResolutionCapture); !ok {
		t.Errorf("an estimate equal to the rated cost was refused: %s", problem)
	}

	// THE BUG. Without the bound every one of these validates.
	for _, estimate := range []Amount{Cents(101), USD(2), USD(1000), USD(1_000_000)} {
		unbounded := base
		unbounded.LossEstimate = estimate
		if _, _, ok := unbounded.ValidateWithObligations(ResolutionCapture); ok {
			t.Errorf("a CAPTURE with loss_estimate %s against a rated cost of %s was accepted; "+
				"AT-28k bounds the estimate by the figure it bounds", estimate, base.RatedActual)
		}
	}

	// A CAPTURE carrying an explicit evidence_kind is noncanonical whatever its
	// loss classification (AZ-6b/AT-19c: empty on a capture), so it never gets
	// as far as the money guard.
	withKind := base
	withKind.EvidenceKind = EvidencePartial
	if got := ResolveOperation(withMoney(baseRequest(AuthorizationActive, OpCapture), withKind)); got.Code != CodeNoncanonicalPayload {
		t.Errorf("a CAPTURE stating an evidence_kind = %q, want %q (AZ-6b)",
			got.Code, CodeNoncanonicalPayload)
	}

	// THE CANONICAL SHAPE, end to end. This is the one that matters: the wire
	// form of an ESTIMATED capture omits evidence_kind, so it IS constructible
	// and the numeric bound is the only thing standing between an unbounded
	// platform-loss figure and the database.
	//
	// AT-28l's rules "apply only once a kind is stated", so an omitted kind does
	// not fall foul of `ESTIMATED => partial`. That is what makes AT-28a's
	// CAPTURE x ESTIMATED cell reachable at all; requiring PARTIAL even when the
	// field is absent would have made a combination two ADR rules expressly
	// admit impossible to express.
	canonical := base // EvidenceUnspecified, as a capture carries on the wire
	if problem, _, ok := canonical.ValidateWithObligations(ResolutionCapture); !ok {
		t.Fatalf("the CANONICAL ESTIMATED capture was refused: %s — AT-28a admits this cell", problem)
	}
	if got := ResolveOperation(withMoney(baseRequest(AuthorizationActive, OpCapture), canonical)); got.HTTPStatus != 200 {
		t.Fatalf("a well-formed ESTIMATED capture was refused end to end: %+v", got)
	}

	unbounded := canonical
	unbounded.LossEstimate = USD(1000)
	got := ResolveOperation(withMoney(baseRequest(AuthorizationActive, OpCapture), unbounded))
	if got.HTTPStatus < 400 {
		t.Fatalf("an unbounded estimate was PERSISTED by ResolveOperation: %+v", got)
	}
	if got.DecidedBy != StepAmountGuard {
		t.Errorf("decided by %s, want the money guard — this shape is canonical, so the "+
			"bound is what has to stop it", got.DecidedBy)
	}
	if got.Code != CodeCaptureConflict {
		t.Errorf("code = %q, want %q: the ceiling was never exceeded, so this is a conflict, "+
			"not an overage", got.Code, CodeCaptureConflict)
	}
	if got.Obligations.TripOverageBreaker {
		t.Error("a malformed under-ceiling capture tripped the pricing breaker (AZ-28j)")
	}

	// The two AT-28l coherence rules that come with the bound hold on a capture
	// too: a KNOWN-ZERO cost has nothing to estimate, and a zero estimate
	// asserts nothing.
	knownZero := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
		RatedActual: 0, CustomerCharge: 0, AuthorizedAmount: USD(2),
		LossKind: LossEstimated, LossEstimate: USD(1),
	}
	if _, _, ok := knownZero.ValidateWithObligations(ResolutionCapture); ok {
		t.Error("a capture whose rated cost is KNOWN to be zero claimed an estimated loss (AT-28l)")
	}
	zeroEstimate := base
	zeroEstimate.LossEstimate = 0
	if _, _, ok := zeroEstimate.ValidateWithObligations(ResolutionCapture); ok {
		t.Error("loss_kind ESTIMATED with a zero estimate was accepted on a capture (AT-28k)")
	}

	// The relaxation that makes the canonical shape reachable accepts an OMITTED
	// evidence_kind for ESTIMATED. AT-28l scopes omission to the records that
	// "make no evidence statement at all — a CAPTURE ... and a
	// SHADOW_OBSERVATION", so the other two resolutions must not have gained
	// anything. They have not, and it is asserted rather than assumed, because
	// the relaxed branch itself does not test `res`.
	//
	// A RELEASE is refused twice over, by rules that already existed: AT-19c
	// requires it to STATE an evidence kind, so an omitted one is refused before
	// the loss classification is even reached.
	releaseNoKind := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
		RatedActual: USD(1), CustomerCharge: 0, AuthorizedAmount: USD(2),
		LossKind: LossEstimated, LossEstimate: Cents(50),
	}
	if problem, _, ok := releaseNoKind.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("a RELEASE omitting its evidence_kind was accepted (AZ-I3, AT-19c)")
	} else if problem == "" {
		t.Error("the refusal carried no explanation")
	}
	// End to end too: ValidateShape refuses it at canonicality, before the guard.
	bare := baseRequest(AuthorizationActive, OpRelease)
	stripped := *bare.IncomingResolution
	stripped.Money = releaseNoKind
	bare.IncomingResolution = &stripped
	if got := ResolveOperation(bare); got.Code != CodeNoncanonicalPayload {
		t.Errorf("a RELEASE with no evidence_kind = %q, want %q", got.Code, CodeNoncanonicalPayload)
	}

	// A SHADOW_OBSERVATION never had an authorization to lose anything against,
	// so AT-28a admits only NONE. The relaxation does not reach it.
	shadow := SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
		RatedActual: 0, CustomerCharge: 0, AuthorizedAmount: 0,
		LossKind: LossEstimated, LossEstimate: Cents(50),
	}
	if _, _, ok := shadow.ValidateWithObligations(ResolutionShadowObservation); ok {
		t.Error("a SHADOW_OBSERVATION claimed an ESTIMATED loss (AT-28a: only NONE)")
	}
}

// TestReleaseAmountGuardNamesTheRelease pins the refusal CODE, not just the
// status. Step 7's fallback set `capture_conflict` unconditionally, so a
// malformed RELEASE was answered with the name of an operation it never
// performed — while `release_conflict` already existed and was already what the
// RELEASED x divergent cell used. The code is a typed vocabulary the core-side
// client branches on, and naming the wrong half of the settlement path sends
// whoever reads the page to the wrong place.
func TestReleaseAmountGuardNamesTheRelease(t *testing.T) {
	// A release absorbing an evidenced cost while classifying it NONE: refused
	// by the money guard, on a release.
	bad := withMoney(baseRequest(AuthorizationActive, OpRelease),
		releaseMoney(true, USD(1), EvidenceAuthoritative, LossNone))
	got := ResolveOperation(bad)
	if got.HTTPStatus < 400 || got.DecidedBy != StepAmountGuard {
		t.Fatalf("expected a money-guard refusal, got %+v", got)
	}
	if got.Code != CodeReleaseConflict {
		t.Errorf("a malformed RELEASE = %q, want %q", got.Code, CodeReleaseConflict)
	}

	// A malformed CAPTURE keeps naming the capture. (EvidenceUnspecified: a
	// capture leaves the kind empty on the wire, AZ-6b.)
	badCapture := withMoney(baseRequest(AuthorizationActive, OpCapture), SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceUnspecified,
		RatedActual: USD(2), CustomerCharge: USD(1), AuthorizedAmount: USD(2),
		LossKind: LossNone,
	})
	if got := ResolveOperation(badCapture); got.Code != CodeCaptureConflict {
		t.Errorf("a malformed CAPTURE = %q, want %q", got.Code, CodeCaptureConflict)
	}

	// AZ-28's ceiling code is keyed on the FAULT rather than the operation, so
	// a charge above the ceiling keeps it whichever resolution asserted it.
	overCeiling := withMoney(baseRequest(AuthorizationActive, OpRelease), SettlementMoney{
		RatedActualKnown: true, EvidenceKind: EvidenceAuthoritative,
		RatedActual: USD(3), CustomerCharge: USD(3), AuthorizedAmount: USD(2),
		LossKind: LossRealized, LossAmount: USD(1),
	})
	if got := ResolveOperation(overCeiling); got.Code != CodeCaptureExceedsAuthorized {
		t.Errorf("a charge above the ceiling = %q, want %q", got.Code, CodeCaptureExceedsAuthorized)
	}
}

// TestNonOverageCaptureErrorDoesNotTripBreaker pins AT-28f. The failure branch
// used to discard validation's obligations and unconditionally install
// TripOverageBreaker, so any under-ceiling formatting or loss-classification
// mistake tripped the PRICING breaker — failing every subsequent ENFORCED
// admission on that route for a reason unrelated to pricing.
func TestNonOverageCaptureErrorDoesNotTripBreaker(t *testing.T) {
	cases := []struct {
		name  string
		money SettlementMoney
	}{
		{"loss classification inconsistent with the amounts", SettlementMoney{
			RatedActual: Cents(40), CustomerCharge: Cents(40),
			AuthorizedAmount: USD(2), LossKind: LossRealized, LossAmount: Cents(5),
		}},
		{"under-charge with no loss booked", SettlementMoney{
			RatedActual: Cents(40), CustomerCharge: Cents(10),
			AuthorizedAmount: USD(2), LossKind: LossNone,
		}},
		{"exposure-only on a capture", SettlementMoney{
			RatedActual: Cents(40), CustomerCharge: Cents(40),
			AuthorizedAmount: USD(2), LossKind: LossExposureOnly, ExposureBound: USD(2),
		}},
		{"two loss amounts populated", SettlementMoney{
			RatedActual: Cents(40), CustomerCharge: Cents(40), AuthorizedAmount: USD(2),
			LossKind: LossEstimated, LossEstimate: Cents(1), LossAmount: Cents(1),
		}},
	}
	for _, tc := range cases {
		got := ResolveOperation(withMoney(baseRequest(AuthorizationActive, OpCapture), tc.money))
		if got.HTTPStatus < 400 {
			t.Errorf("%s: accepted (%+v)", tc.name, got)
			continue
		}
		if got.Obligations.TripOverageBreaker {
			t.Errorf("%s: tripped the pricing breaker, but the rated cost (%s) is within the ceiling (%s) (AT-28f)",
				tc.name, tc.money.RatedActual, tc.money.AuthorizedAmount)
		}
	}

	// A genuine overage DOES trip it, even when the record is otherwise
	// malformed — the mispricing is real either way.
	// Malformed in its LOSS record, but its rated figure is real — AT-28l makes
	// `known` true on every capture. That distinction is the whole point: the
	// breaker keys on a genuine `rated > ceiling`, and a rated figure the record
	// itself repudiates (`known = false`) is not one.
	overAndMalformed := SettlementMoney{
		RatedActualKnown: true,
		RatedActual:      USD(5), CustomerCharge: USD(2), AuthorizedAmount: USD(2),
		LossKind: LossRealized, LossAmount: Cents(1), // wrong amount
	}
	got := ResolveOperation(withMoney(baseRequest(AuthorizationActive, OpCapture), overAndMalformed))
	if got.HTTPStatus < 400 {
		t.Fatalf("a malformed capped capture was accepted: %+v", got)
	}
	if !got.Obligations.TripOverageBreaker {
		t.Error("a genuine ceiling overage must trip the breaker even when the record is malformed")
	}
}

// TestExposureBoundEqualsCeiling pins AT-28h: the bound IS the ceiling, and a
// zero ceiling cannot bound anything.
func TestExposureBoundEqualsCeiling(t *testing.T) {
	ok := releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(2))
	if problem, _, valid := ok.ValidateWithObligations(ResolutionRelease); !valid {
		t.Fatalf("a well-formed exposure-only release was rejected: %s", problem)
	}
	if _, obs, _ := ok.ValidateWithObligations(ResolutionRelease); !obs.AlertPlatformLoss {
		t.Error("an evidence-free release must be alerted, not merely counted")
	}
	if _, obs, _ := ok.ValidateWithObligations(ResolutionRelease); obs.RecordRealizedLoss != 0 {
		t.Error("an exposure bound is NOT a realized loss (AT-29)")
	}

	for _, tc := range []struct {
		name  string
		money SettlementMoney
	}{
		{"bound below the ceiling", releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(1))},
		{"bound above the ceiling", releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(3))},
		{"zero ceiling cannot bound anything", func() SettlementMoney {
			m := releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(1))
			m.AuthorizedAmount = 0
			return m
		}()},
		{"evidence-free but rated non-zero", func() SettlementMoney {
			m := releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(2))
			m.RatedActual = USD(1)
			return m
		}()},
		{"exposure-only with authoritative evidence", releaseMoney(true, 0, EvidenceAuthoritative, LossExposureOnly, USD(2))},
	} {
		if _, _, valid := tc.money.ValidateWithObligations(ResolutionRelease); valid {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// TestFencePrecedesPayloadEquality pins the AZ-22-over-AZ-12 ruling. Because
// every redelivery carries the stored envelope's own fence (AT-19), a lower
// fence can only come from a genuinely fenced-out writer — so absorbing it as
// an idempotent no-op would hide a split-brain finalizer.
func TestFencePrecedesPayloadEquality(t *testing.T) {
	for _, op := range []AuthorizationOp{OpCapture, OpRelease} {
		r := baseRequest(AuthorizationActive, op)
		r.FenceToken = 4
		r.HighestFenceSeen = 7
		_ = r
		got := ResolveOperation(r)
		if got.DecidedBy != StepFence || got.Code != CodeFencedOut {
			t.Errorf("equal-payload %s with a lower fence decided by %s (%q), want %s/%q",
				op, got.DecidedBy, got.Code, StepFence, CodeFencedOut)
		}
		if got.Alert != AlertPage {
			t.Errorf("a fenced-out %s must page, got %q", op, got.Alert)
		}
		if got.Next != AuthorizationActive {
			t.Errorf("a fenced-out %s mutated state to %q", op, got.Next)
		}
	}

	// Equal fences are fine, and a HIGHER fence is the legitimate successor.
	r := baseRequest(AuthorizationActive, OpCapture)
	r.FenceToken, r.HighestFenceSeen = 9, 7
	if got := ResolveOperation(r); got.HTTPStatus != 200 {
		t.Errorf("a higher-fenced capture was refused: %+v", got)
	}

	// Fencing does not apply to the unfenced operations.
	for _, op := range []AuthorizationOp{OpAuthorize, OpCancel, OpStrand} {
		r := baseRequest(AuthorizationActive, op)
		r.FenceToken, r.HighestFenceSeen = 0, 7
		if got := ResolveOperation(r); got.Code == CodeFencedOut {
			t.Errorf("%s was fenced out, but it carries no fence token", op)
		}
	}
}

// TestHighestFenceAdvancesOnRefusedOperations pins AZ-22d, and the third
// arrival is the whole point.
//
// Fencing has to be STATEFUL: a higher-fenced operation that is refused by
// terminal-state precedence still proves a later finalizer generation existed.
// If billing only records the fence of operations it ACCEPTS, that proof is
// discarded, and an INTERMEDIATE fence arriving afterwards is wrongly treated as
// current — so the stale writer that fencing exists to stop gets through.
func TestHighestFenceAdvancesOnRefusedOperations(t *testing.T) {
	// Arrival 1: fence 5 captures. Highest becomes 5.
	first := baseRequest(AuthorizationActive, OpCapture)
	first.FenceToken, first.HighestFenceSeen = 5, 0
	first = withNoStoredPayload(first)
	r1 := ResolveOperation(first)
	if r1.HTTPStatus != 200 {
		t.Fatalf("first capture refused: %+v", r1)
	}
	if r1.HighestFenceAfter != 5 {
		t.Fatalf("highest fence after an accepted capture = %d, want 5", r1.HighestFenceAfter)
	}
	state, highest := r1.Next, r1.HighestFenceAfter

	// Arrival 2: fence 9 releases. It is REFUSED (already captured) — but the
	// fence must still advance to 9.
	second := baseRequest(state, OpRelease)
	second.FenceToken, second.HighestFenceSeen = 9, highest
	r2 := ResolveOperation(second)
	if r2.HTTPStatus < 400 {
		t.Fatalf("release over a capture should be refused, got %+v", r2)
	}
	if r2.Code != CodeAlreadyCaptured {
		t.Errorf("refusal code = %q, want %q", r2.Code, CodeAlreadyCaptured)
	}
	if r2.HighestFenceAfter != 9 {
		t.Fatalf("highest fence after a REFUSED higher-fenced operation = %d, want 9 (AZ-22d): "+
			"discarding it lets an intermediate fence be accepted as current",
			r2.HighestFenceAfter)
	}
	if r2.Next != state {
		t.Errorf("a refusal mutated state to %q", r2.Next)
	}
	highest = r2.HighestFenceAfter

	// Arrival 3: fence 7 — the intermediate generation. It MUST now be fenced
	// out. Had arrival 2 not advanced the fence, 7 > 5 would have passed the
	// precedence check and been answered on state grounds instead, hiding the
	// split-brain.
	third := baseRequest(state, OpCapture)
	third.FenceToken, third.HighestFenceSeen = 7, highest
	r3 := ResolveOperation(third)
	if r3.DecidedBy != StepFence || r3.Code != CodeFencedOut {
		t.Fatalf("intermediate fence 7 decided by %s (%q), want %s/%q",
			r3.DecidedBy, r3.Code, StepFence, CodeFencedOut)
	}
	if r3.Alert != AlertPage {
		t.Errorf("a fenced-out arrival must page, got %q", r3.Alert)
	}
	if r3.HighestFenceAfter != 9 {
		t.Errorf("a lower fence must not lower the highest-seen value: %d", r3.HighestFenceAfter)
	}

	// The fence never advances on an ABSENT row: there is no authorization for
	// a generation counter to belong to.
	absent := baseRequest(AuthorizationAbsent, OpCapture)
	absent.FenceToken, absent.HighestFenceSeen = 42, 0
	if got := ResolveOperation(absent).HighestFenceAfter; got != 0 {
		t.Errorf("fence advanced to %d against a nonexistent authorization", got)
	}

	// Nor on the unfenced operations, which carry no token at all.
	for _, op := range []AuthorizationOp{OpAuthorize, OpCancel, OpStrand} {
		r := baseRequest(AuthorizationActive, op)
		r.FenceToken, r.HighestFenceSeen = 99, 3
		if got := ResolveOperation(r).HighestFenceAfter; got != 3 {
			t.Errorf("%s advanced the fence to %d; it carries no fence token", op, got)
		}
	}

	// An invalid epoch is not evidence of a generation either.
	bad := baseRequest(AuthorizationActive, OpCapture)
	bad.FenceToken, bad.HighestFenceSeen = 50, 4
	bad.AgeSeconds = -(bad.ClockSkewSeconds + 1)
	got := ResolveOperation(bad)
	if got.HTTPStatus != 422 {
		t.Fatalf("expected an epoch refusal, got %+v", got)
	}
	if got.HighestFenceAfter != 4 {
		t.Errorf("an invalid-epoch operation advanced the fence to %d", got.HighestFenceAfter)
	}
}

// TestCrossKindFencedRaces covers the two races the reviewer called out:
// Capture/Capture and Capture/Release between finalizers holding different
// fences. The invariant in both directions is that the FIRST terminal result
// stands and the loser is refused — money never moves twice and never reverses.
func TestCrossKindFencedRaces(t *testing.T) {
	cases := []struct {
		name           string
		firstOp        AuthorizationOp
		firstFence     int64
		secondOp       AuthorizationOp
		secondFence    int64
		wantTerminal   AuthorizationState
		wantSecondCode string
	}{
		{"higher fence captures, lower fence captures after", OpCapture, 7, OpCapture, 5,
			AuthorizationCaptured, CodeFencedOut},
		{"higher fence captures, lower fence releases after", OpCapture, 7, OpRelease, 5,
			AuthorizationCaptured, CodeFencedOut},
		{"higher fence releases, lower fence captures after", OpRelease, 7, OpCapture, 5,
			AuthorizationReleased, CodeFencedOut},
		{"lower fence captures first, higher fence captures after", OpCapture, 5, OpCapture, 7,
			AuthorizationCaptured, CodeCaptureConflict},
		{"lower fence captures first, higher fence releases after", OpCapture, 5, OpRelease, 7,
			AuthorizationCaptured, CodeAlreadyCaptured},
		{"lower fence releases first, higher fence captures after", OpRelease, 5, OpCapture, 7,
			AuthorizationReleased, CodeAlreadyReleased},
	}

	for _, tc := range cases {
		state := AuthorizationActive
		highest := int64(0)
		moneyOps := 0

		first := baseRequest(state, tc.firstOp)
		first.FenceToken, first.HighestFenceSeen = tc.firstFence, highest
		out := ResolveOperation(first)
		if out.HTTPStatus != 200 {
			t.Fatalf("%s: the first resolution was refused: %+v", tc.name, out)
		}
		if out.MovesMoney {
			moneyOps++
		}
		state = out.Next
		if tc.firstFence > highest {
			highest = tc.firstFence
		}

		second := baseRequest(state, tc.secondOp)
		second.FenceToken, second.HighestFenceSeen = tc.secondFence, highest
		second = withDivergentPayload(second)
		out = ResolveOperation(second)
		if out.MovesMoney {
			moneyOps++
		}

		if state != tc.wantTerminal {
			t.Errorf("%s: terminal = %q, want %q", tc.name, state, tc.wantTerminal)
		}
		if out.Code != tc.wantSecondCode {
			t.Errorf("%s: loser answered %q, want %q", tc.name, out.Code, tc.wantSecondCode)
		}
		if out.HTTPStatus < 400 {
			t.Errorf("%s: the losing resolution was accepted (%d)", tc.name, out.HTTPStatus)
		}
		if out.Next != tc.wantTerminal {
			t.Errorf("%s: the losing resolution mutated state to %q", tc.name, out.Next)
		}
		if moneyOps > 1 {
			t.Errorf("%s: DOUBLE CHARGE — money moved %d times", tc.name, moneyOps)
		}
		if out.Alert != AlertPage {
			t.Errorf("%s: a money-divergent loser must page, got %q", tc.name, out.Alert)
		}
	}
}

// TestDelayedOperationsAfterTerminalSettlement covers the arrivals the doc
// table previously left to the Go table alone: a delayed Authorize and a
// delayed Strand landing after the attempt already settled.
func TestDelayedOperationsAfterTerminalSettlement(t *testing.T) {
	for _, terminal := range []AuthorizationState{
		AuthorizationCaptured, AuthorizationReleased, AuthorizationCancelled,
	} {
		// A delayed Strand must never re-open a settled authorization.
		r := baseRequest(terminal, OpStrand)
		r.FenceToken, r.HighestFenceSeen = 0, 0
		got := ResolveOperation(r)
		if got.Next != terminal {
			t.Errorf("delayed strand over %q moved to %q", terminal, got.Next)
		}
		if got.HTTPStatus != 409 {
			t.Errorf("delayed strand over %q = %d, want 409", terminal, got.HTTPStatus)
		}

		// A delayed Authorize over a terminal row: equal payload returns the
		// stored result, except over a tombstone, which always refuses.
		r = baseRequest(terminal, OpAuthorize)
		r.FenceToken, r.HighestFenceSeen = 0, 0
		got = ResolveOperation(r)
		if got.Next != terminal {
			t.Errorf("delayed authorize over %q moved to %q", terminal, got.Next)
		}
		if terminal == AuthorizationCancelled {
			if got.Code != CodeAuthorizationCancelled {
				t.Errorf("delayed authorize over a tombstone = %q, want %q",
					got.Code, CodeAuthorizationCancelled)
			}
		} else if got.HTTPStatus != 200 {
			t.Errorf("delayed equal authorize over %q = %d, want 200 stored", terminal, got.HTTPStatus)
		}

		// A divergent delayed Authorize never wins.
		r = withDivergentPayload(r)
		if got := ResolveOperation(r); got.HTTPStatus < 400 {
			t.Errorf("divergent delayed authorize over %q was accepted (%d)", terminal, got.HTTPStatus)
		}
	}
}

// TestCommitBeforeResponseCrash models the crash that the whole idempotency
// design exists for: billing committed a terminal result, the response never
// reached core, and core retried. The retry must observe the committed state
// and return it — money must not move a second time.
func TestCommitBeforeResponseCrash(t *testing.T) {
	for _, op := range []AuthorizationOp{OpCapture, OpRelease, OpCancel} {
		// The operation commits.
		first := baseRequest(AuthorizationActive, op)
		first = withNoStoredPayload(first)
		committed := ResolveOperation(first)
		if committed.HTTPStatus != 200 {
			t.Fatalf("%s did not commit: %+v", op, committed)
		}
		moneyOps := 0
		if committed.MovesMoney {
			moneyOps++
		}

		// The response is lost; core retries the identical operation.
		retry := baseRequest(committed.Next, op)
		_ = payloadEqualFor(op)
		again := ResolveOperation(retry)
		if again.MovesMoney {
			moneyOps++
		}
		if again.HTTPStatus != 200 {
			t.Errorf("retry of a committed %s = %d %q, want 200 stored",
				op, again.HTTPStatus, again.Code)
		}
		if again.Next != committed.Next {
			t.Errorf("retry of %s changed state %q -> %q", op, committed.Next, again.Next)
		}
		if moneyOps > 1 {
			t.Errorf("retry of %s moved money twice", op)
		}
	}
}

// payloadEqualFor returns the payload relation a faithful retry carries.
func payloadEqualFor(AuthorizationOp) PayloadRelation { return PayloadEqual }

func TestAuthorizationIdempotencySpecs(t *testing.T) {
	specs := AuthorizationIdempotency()
	if len(specs) != len(AllAuthorizationOps()) {
		t.Fatalf("idempotency table covers %d ops, want %d", len(specs), len(AllAuthorizationOps()))
	}
	for _, s := range specs {
		if s.Key == "" {
			t.Errorf("op %q has no idempotency key", s.Op)
		}
		if s.EnforcedBy == "" {
			t.Errorf("op %q names no enforcing storage", s.Op)
		}
	}
	// Cancel has no money semantics to diverge on, so its semantic core is
	// empty by design (AZ-13 cannot fire for it).
	for _, s := range specs {
		if s.Op == OpCancel && len(s.SemanticCore) != 0 {
			t.Errorf("cancel should have an empty semantic core, got %v", s.SemanticCore)
		}
	}

	// Anything excluded from a core is a field the protocol promises not to
	// notice, so the money-bearing and version-bearing fields must be in it.
	// A retry differing only in currency, pricing version or loss
	// classification is a different financial statement even when the charged
	// amount matches.
	required := map[AuthorizationOp][]string{
		OpAuthorize: {"billing_subject_id", "max_amount", "currency", "pricing_version"},
		OpCapture: {
			"customer_charge", "rated_actual", "currency", "execution_id",
			"pricing_version", "settlement_policy_version", "loss_kind",
		},
		OpRelease: {
			// EX-3 requires execution_id on every resolution, so a Release
			// that omits it cannot be matched to its attempt.
			"execution_id", "release_reason", "evidence_kind",
			"settlement_policy_version", "loss_kind",
		},
	}
	for op, want := range required {
		core := SemanticCoreFor(op)
		for _, f := range want {
			if !contains(core, f) {
				t.Errorf("%s's semantic core omits %q; a retry differing only in that field would be accepted as equal",
					op, f)
			}
		}
	}
}

// TestComparePayloadsIsDerived pins that the payload relation is COMPUTED from
// the semantic cores rather than supplied. A test that hands the transition
// table its own answer proves nothing about equality detection.
// TestExclusionListAndSemanticCoresAreDisjoint pins AZ-20d, which had no test
// at all: "every wire field is either in a semantic core or on the declared
// exclusion list. A field that is in neither is indistinguishable from an
// oversight."
//
// Two properties, both cheap and both exact. A field may not be on BOTH lists —
// that is a contradiction, not a redundancy, because one says "this changes the
// financial statement" and the other says "the protocol promises not to notice
// it". And `deadline_at` in particular must be on the exclusion list rather than
// simply absent: AZ-23 gives its expiry no financial meaning and billing has no
// timer that releases a hold, so two authorizations differing only in deadline
// assert the same money — but "we thought about it and it does not matter" and
// "we forgot" look identical from outside unless it is written down.
func TestExclusionListAndSemanticCoresAreDisjoint(t *testing.T) {
	excluded := map[string]bool{}
	for _, f := range NonSemanticFields() {
		if f.Field == "" {
			t.Error("an exclusion-list entry with no field name excludes nothing")
		}
		if f.Reason == "" {
			t.Errorf("%s is excluded with no reason; an unexplained exclusion is the "+
				"oversight AZ-20d exists to make visible", f.Field)
		}
		if excluded[f.Field] {
			t.Errorf("%s appears twice on the exclusion list", f.Field)
		}
		excluded[f.Field] = true
	}

	cores := map[string]map[string]string{
		"resolution": resolutionFor(OpCapture).SemanticCore(),
		"authorize":  coreFor(OpAuthorize),
	}
	for name, core := range cores {
		for field := range core {
			if excluded[field] {
				t.Errorf("%s is in the %s semantic core AND on the exclusion list: one says it "+
					"changes the financial statement, the other says the protocol promises not "+
					"to notice it (AZ-20d)", field, name)
			}
		}
	}

	if !IsDeclaredNonSemantic("deadline_at") {
		t.Error("deadline_at is on neither a semantic core nor the exclusion list, which " +
			"AZ-20d says is indistinguishable from an oversight. It belongs on the " +
			"EXCLUSION list: AZ-23 makes its expiry non-financial and billing has no timer")
	}
	for name, core := range cores {
		if _, ok := core["deadline_at"]; ok {
			t.Errorf("deadline_at is in the %s semantic core; AZ-23 makes it informational, "+
				"so two authorizations differing only in deadline assert the same money", name)
		}
	}
}

func TestComparePayloadsIsDerived(t *testing.T) {
	core := SemanticCoreFor(OpCapture)
	// Built FROM the core so the fixture cannot drift behind it: a hardcoded
	// map silently became divergent-by-omission when the core widened, which
	// made the equality assertions fail for the wrong reason.
	stored := map[string]string{}
	for _, f := range core {
		stored[f] = "v:" + f
	}
	if len(stored) == 0 {
		t.Fatal("capture's semantic core is empty")
	}

	same := map[string]string{}
	for k, v := range stored {
		same[k] = v
	}
	if got := ComparePayloads(core, stored, same); got != PayloadEqual {
		t.Errorf("identical cores compared as %q, want %q", got, PayloadEqual)
	}

	// Each money-bearing or version-bearing difference must be detected.
	for _, field := range []string{
		"customer_charge", "rated_actual", "currency", "execution_id",
		"pricing_version", "settlement_policy_version", "loss_kind",
	} {
		diff := map[string]string{}
		for k, v := range stored {
			diff[k] = v
		}
		diff[field] = "different"
		if got := ComparePayloads(core, stored, diff); got != PayloadDivergent {
			t.Errorf("a retry differing in %q compared as %q, want %q", field, got, PayloadDivergent)
		}
	}

	// A missing field is divergent, not equal: an absent field is not a
	// matching field.
	missing := map[string]string{}
	for k, v := range stored {
		if k == "currency" {
			continue
		}
		missing[k] = v
	}
	if got := ComparePayloads(core, stored, missing); got != PayloadDivergent {
		t.Errorf("a retry missing a core field compared as %q, want %q", got, PayloadDivergent)
	}

	// No stored payload at all is PayloadNA, not equality.
	if got := ComparePayloads(core, nil, stored); got != PayloadNA {
		t.Errorf("comparison with no stored payload = %q, want %q", got, PayloadNA)
	}

	// A field outside the core is ignored (op_id, timestamps, headers).
	extra := map[string]string{}
	for k, v := range stored {
		extra[k] = v
	}
	extra["op_id"] = "a-different-uuid"
	extra["received_at"] = "later"
	if got := ComparePayloads(core, stored, extra); got != PayloadEqual {
		t.Errorf("a retry differing only outside the core compared as %q, want %q", got, PayloadEqual)
	}

	// Cancel's empty core makes every cancel retry equal by construction.
	if got := ComparePayloads(SemanticCoreFor(OpCancel), map[string]string{}, map[string]string{"x": "y"}); got != PayloadEqual {
		t.Errorf("cancel retry compared as %q, want %q", got, PayloadEqual)
	}
}
