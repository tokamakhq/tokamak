package billing

import (
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

var guardNow = time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)

func testRetention() RetentionPolicy { return DefaultRetentionPolicy() }

// captureResolution builds a well-formed CAPTURE envelope: rated 40 against a
// ceiling of 60, charging exactly min(rated, ceiling) as AT-28d requires.
func captureResolution() Resolution {
	return Resolution{
		Kind:                    billingcontract.ResolutionCapture,
		ExecutionID:             "exec-1",
		Currency:                "USD",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		RatedActualKnown:        true,
		RatedActual:             money.MustParse("40"),
		CustomerCharge:          money.MustParse("40"),
		AuthorizedAmount:        money.MustParse("60"),
		LossKind:                billingcontract.LossNone,
		FenceToken:              5,
	}
}

// releaseResolution builds a well-formed RELEASE envelope: the evidence window
// closed empty, so the record is EXPOSURE_ONLY bounded by the ceiling (AZ-25).
func releaseResolution() Resolution {
	return Resolution{
		Kind:                    billingcontract.ResolutionRelease,
		ExecutionID:             "exec-1",
		Currency:                "USD",
		PricingVersion:          "pv-1",
		SettlementPolicyVersion: "sp-1",
		ReleaseReason:           "evidence_window_expired",
		EvidenceKind:            billingcontract.EvidenceAbsent,
		RatedActualKnown:        false,
		AuthorizedAmount:        money.MustParse("60"),
		LossKind:                billingcontract.LossExposureOnly,
		ExposureBound:           money.MustParse("60"),
		FenceToken:              5,
	}
}

func liveAuth(state billingcontract.AuthorizationState) *Authorization {
	return &Authorization{
		ChargeEventID:  "ce-1",
		WalletID:       "w-1",
		OrgPublicID:    "org_0000000000000001",
		State:          state,
		MaxAmount:      money.MustParse("60"),
		Currency:       "USD",
		PricingVersion: "pv-1",
		OperationEpoch: guardNow,
	}
}

func terminalAuth(state billingcontract.AuthorizationState, res *Resolution) *Authorization {
	a := liveAuth(state)
	a.StoredResolution = res
	if res != nil {
		a.HighestFenceSeen = res.FenceToken
	}
	return a
}

func tombstone() *Authorization {
	return &Authorization{
		ChargeEventID:  "ce-1",
		State:          billingcontract.AuthorizationCancelled,
		IsTombstone:    true,
		OperationEpoch: guardNow,
	}
}

func evaluate(op billingcontract.AuthorizationOp, existing *Authorization, incoming *Resolution, core map[string]string, fence int64, epoch time.Time) Verdict {
	return EvaluateOperation(OperationInput{
		Op:             op,
		Existing:       existing,
		Incoming:       incoming,
		AuthorizeCore:  core,
		Now:            guardNow,
		OperationEpoch: epoch,
		ReplayHorizon:  testRetention().ReplayHorizon,
		ClockSkew:      testRetention().ClockSkew,
		IncomingFence:  fence,
	})
}

func authorizeCore() map[string]string {
	return AuthorizeSemanticCore("org_0000000000000001", money.MustParse("60"), "USD", "pv-1")
}

// TestSemanticCoreCoversEveryProjectionField pins AZ-20d from this side: every
// field the projection compares must be produced by this package's rendering.
// A field the projection expects and we never emit compares as ABSENT, which
// AZ-20a treats as divergent — so every legitimate retry would 409.
func TestSemanticCoreCoversEveryProjectionField(t *testing.T) {
	core := captureResolution().SemanticCore()
	for _, field := range billingcontract.SemanticCoreFor(billingcontract.OpCapture) {
		if _, ok := core[field]; !ok {
			t.Errorf("the capture semantic core omits %q", field)
		}
	}
	authCore := authorizeCore()
	for _, field := range billingcontract.SemanticCoreFor(billingcontract.OpAuthorize) {
		if _, ok := authCore[field]; !ok {
			t.Errorf("the authorize semantic core omits %q", field)
		}
	}
}

// TestAuthorizeOverTombstoneIsRefused is AZ-8, and it is the single rule that
// makes cancel a COMPLETE compensation. A reordered Authorize must not resurrect
// the row and must not create a second one; core reads the 409 as "my attempt is
// already compensated" and answers the client 503.
func TestAuthorizeOverTombstoneIsRefused(t *testing.T) {
	v := evaluate(billingcontract.OpAuthorize, tombstone(), nil, authorizeCore(), 0, guardNow)
	if v.HTTPStatus != 409 || v.Code != billingcontract.CodeAuthorizationCancelled {
		t.Fatalf("authorize over a tombstone = %d %s, want 409 authorization_cancelled", v.HTTPStatus, v.Code)
	}
	if v.Next != billingcontract.AuthorizationCancelled {
		t.Fatalf("a refusal must leave the row CANCELLED, got %s", v.Next)
	}
}

// TestAuthorizeSemanticMismatchIs409 is AZ-13: the protocol never silently picks
// a winner between two different intents.
func TestAuthorizeSemanticMismatchIs409(t *testing.T) {
	stored := liveAuth(billingcontract.AuthorizationActive)
	// Equal core: the stored result.
	if v := evaluate(billingcontract.OpAuthorize, stored, nil, authorizeCore(), 0, guardNow); v.HTTPStatus != 200 {
		t.Fatalf("an equal authorize retry = %d %s, want 200", v.HTTPStatus, v.Code)
	}
	// Each core field on its own must be enough to make it divergent, because
	// each one changes what is recorded against a customer's money.
	divergent := []map[string]string{
		AuthorizeSemanticCore("org_0000000000000002", money.MustParse("60"), "USD", "pv-1"),
		AuthorizeSemanticCore("org_0000000000000001", money.MustParse("61"), "USD", "pv-1"),
		AuthorizeSemanticCore("org_0000000000000001", money.MustParse("60"), "EUR", "pv-1"),
		AuthorizeSemanticCore("org_0000000000000001", money.MustParse("60"), "USD", "pv-2"),
	}
	for i, core := range divergent {
		v := evaluate(billingcontract.OpAuthorize, stored, nil, core, 0, guardNow)
		if v.HTTPStatus != 409 || v.Code != billingcontract.CodeSemanticsConflict {
			t.Errorf("divergent core %d = %d %s, want 409 authorization_semantics_conflict", i, v.HTTPStatus, v.Code)
		}
	}
}

// TestSubMicroDivergenceIsDetected is why this service's money type is scaled to
// 1e-12 rather than to micro-USD. Two authorizations differing by one unit of
// 1e-12 USD are DIFFERENT authorizations, and a micro-USD core would render both
// as "0.000000" and compare them EQUAL — silently picking a winner between two
// intents, which is exactly what AZ-13 forbids.
func TestSubMicroDivergenceIsDetected(t *testing.T) {
	a := liveAuth(billingcontract.AuthorizationActive)
	a.MaxAmount = money.MustParse("0.000000000001")
	core := AuthorizeSemanticCore("org_0000000000000001", money.MustParse("0.000000000002"), "USD", "pv-1")
	v := evaluate(billingcontract.OpAuthorize, a, nil, core, 0, guardNow)
	if v.HTTPStatus != 409 {
		t.Fatalf("a one-unit difference at 1e-12 = %d %s, want 409", v.HTTPStatus, v.Code)
	}
}

// TestCaptureExceedingCeilingIsRefusedAndTripsTheBreaker is AZ-28 + AZ-29 +
// AZ-29a: the refusal is a 409, and the breaker trip comes back as an OBLIGATION
// the caller must discharge rather than as a predicate it may forget to consult.
func TestCaptureExceedingCeilingIsRefusedAndTripsTheBreaker(t *testing.T) {
	res := captureResolution()
	res.RatedActual = money.MustParse("80")
	res.CustomerCharge = money.MustParse("80") // above the 60 ceiling

	v := evaluate(billingcontract.OpCapture, liveAuth(billingcontract.AuthorizationActive), &res, nil, res.FenceToken, guardNow)
	if v.HTTPStatus != 409 || v.Code != billingcontract.CodeCaptureExceedsAuthorized {
		t.Fatalf("capture over the ceiling = %d %s, want 409 capture_exceeds_authorization", v.HTTPStatus, v.Code)
	}
	ob := v.Obligations()
	if !ob.TripOverageBreaker {
		t.Fatal("a genuine ceiling overage MUST return the breaker trip (AZ-29a): a capped capture that fails validation still owes it")
	}
	if !ob.AlertPlatformLoss {
		t.Fatal("an overage must alert")
	}
}

// TestUnderCeilingErrorDoesNotTripTheBreaker is AT-28f, and it is the reason the
// trip is keyed on a real overage and nothing else. The breaker invalidates the
// pricing version and fails subsequent ENFORCED admissions on the triple until a
// human reviews it — driving that from a formatting mistake takes a route offline
// for a reason that has nothing to do with pricing.
func TestUnderCeilingErrorDoesNotTripTheBreaker(t *testing.T) {
	res := captureResolution()
	res.CustomerCharge = money.MustParse("39") // under-charge: violates AT-28d's equality
	v := evaluate(billingcontract.OpCapture, liveAuth(billingcontract.AuthorizationActive), &res, nil, res.FenceToken, guardNow)
	if v.HTTPStatus != 409 {
		t.Fatalf("an under-charge = %d %s, want 409", v.HTTPStatus, v.Code)
	}
	if v.Obligations().TripOverageBreaker {
		t.Fatal("an under-ceiling formatting error must trip NOTHING (AT-28f)")
	}
}

// TestReleaseMustClassifyAnAbsorbedCost is AT-28d's evasion path: a RELEASE with
// a non-zero rated cost and loss_kind NONE looked well-formed while the
// platform's whole cost vanished from every report.
func TestReleaseMustClassifyAnAbsorbedCost(t *testing.T) {
	res := releaseResolution()
	res.RatedActualKnown = true
	res.RatedActual = money.MustParse("7")
	res.LossKind = billingcontract.LossNone
	res.ExposureBound = 0
	res.EvidenceKind = billingcontract.EvidenceAuthoritative

	v := evaluate(billingcontract.OpRelease, liveAuth(billingcontract.AuthorizationActive), &res, nil, res.FenceToken, guardNow)
	if v.HTTPStatus < 400 {
		t.Fatalf("a release absorbing 7 with loss_kind NONE must be refused, got %d %s", v.HTTPStatus, v.Code)
	}
}

// TestNoncanonicalPayloadIs422NotAConflict is AZ-20f/AZ-20h. A Capture bearing a
// RELEASE payload is not a competing intent, it is not a valid message at all,
// so answering it with a comparison verdict would name the wrong fault — and,
// with canonicality checked LAST, one whose other fields matched a stored
// capture compared EQUAL and was answered "200 already applied".
func TestNoncanonicalPayloadIs422NotAConflict(t *testing.T) {
	stored := captureResolution()
	mismatched := stored
	mismatched.Kind = billingcontract.ResolutionRelease

	v := evaluate(billingcontract.OpCapture, terminalAuth(billingcontract.AuthorizationCaptured, &stored), &mismatched, nil, stored.FenceToken, guardNow)
	if v.HTTPStatus != 422 || v.Code != billingcontract.CodeNoncanonicalPayload {
		t.Fatalf("a capture carrying a RELEASE payload = %d %s, want 422 noncanonical_payload", v.HTTPStatus, v.Code)
	}
	if v.DecidedBy != billingcontract.StepCanonicality {
		t.Fatalf("decided by %s, want the canonicality step to answer BEFORE the stored-result short-circuit", v.DecidedBy)
	}
}

// TestFencePrecedencePrecedesPayloadEquality is AZ-22a: a lower-fenced writer has
// no authority to assert anything, so an "equal" payload from it is coincidental
// and MUST NOT short-circuit to the stored result.
func TestFencePrecedencePrecedesPayloadEquality(t *testing.T) {
	stored := captureResolution()
	stored.FenceToken = 9
	auth := terminalAuth(billingcontract.AuthorizationCaptured, &stored)
	auth.HighestFenceSeen = 9

	lower := stored
	lower.FenceToken = 5
	v := evaluate(billingcontract.OpCapture, auth, &lower, nil, 5, guardNow)
	if v.HTTPStatus != 409 || v.Code != billingcontract.CodeFencedOut {
		t.Fatalf("a lower-fenced equal capture = %d %s, want 409 fenced_out", v.HTTPStatus, v.Code)
	}
	if v.Alert != billingcontract.AlertPage {
		t.Fatalf("fenced_out must page, got %s", v.Alert)
	}
}

// TestFenceAdvancesOnARefusedOperation is AZ-22d — the difference between fencing
// that works and fencing that looks like it works.
//
// Sequence: fence 5 captures (accepted, highest = 5); fence 9 releases and is
// REFUSED because the row is terminal; fence 7 captures. Without the advance,
// 7 exceeds the recorded 5, passes fence precedence, and is answered on STATE
// grounds — so the split-brain that produced generations 7 and 9 is reported as
// an ordinary duplicate and the alert lands in the wrong place.
func TestFenceAdvancesOnARefusedOperation(t *testing.T) {
	stored := captureResolution()
	stored.FenceToken = 5
	auth := terminalAuth(billingcontract.AuthorizationCaptured, &stored)
	auth.HighestFenceSeen = 5

	rel := releaseResolution()
	rel.FenceToken = 9
	v := evaluate(billingcontract.OpRelease, auth, &rel, nil, 9, guardNow)
	if v.HTTPStatus != 409 {
		t.Fatalf("release over a captured row = %d %s, want 409", v.HTTPStatus, v.Code)
	}
	if v.HighestFenceAfter != 9 {
		t.Fatalf("HighestFenceAfter = %d, want 9: a refused higher fence is still proof a later generation existed (AZ-22d)", v.HighestFenceAfter)
	}

	// Now the intermediate fence must be refused ON FENCE GROUNDS.
	auth.HighestFenceSeen = 9
	mid := captureResolution()
	mid.FenceToken = 7
	v = evaluate(billingcontract.OpCapture, auth, &mid, nil, 7, guardNow)
	if v.Code != billingcontract.CodeFencedOut {
		t.Fatalf("the intermediate fence = %s, want fenced_out (AZ-22d)", v.Code)
	}
}

// TestFenceDoesNotAdvanceOnAnAbsentRowOrInvalidEpoch pins AZ-22d's two carve-outs:
// neither is evidence of a finalizer generation.
func TestFenceDoesNotAdvanceOnAnAbsentRowOrInvalidEpoch(t *testing.T) {
	res := captureResolution()
	res.FenceToken = 99
	if v := evaluate(billingcontract.OpCapture, nil, &res, nil, 99, guardNow); v.HighestFenceAfter != 0 {
		t.Fatalf("absent row advanced the fence to %d", v.HighestFenceAfter)
	}
	future := guardNow.Add(24 * time.Hour)
	auth := liveAuth(billingcontract.AuthorizationActive)
	v := evaluate(billingcontract.OpCapture, auth, &res, nil, 99, future)
	if v.Code != billingcontract.CodeOperationEpochInvalid {
		t.Fatalf("a far-future epoch = %s, want operation_epoch_invalid", v.Code)
	}
	if v.HighestFenceAfter != auth.HighestFenceSeen {
		t.Fatalf("an invalid epoch advanced the fence to %d", v.HighestFenceAfter)
	}
}

// TestReplayHorizonGuardsCreationOnly is AZ-18/AZ-18a, all three exemptions.
func TestReplayHorizonGuardsCreationOnly(t *testing.T) {
	stale := guardNow.Add(-60 * 24 * time.Hour) // outside the 30d horizon

	// Creation on a missing row: 410, no-store.
	v := evaluate(billingcontract.OpAuthorize, nil, nil, authorizeCore(), 0, stale)
	if v.HTTPStatus != 410 || v.Code != billingcontract.CodeOutsideReplayHorizon {
		t.Fatalf("stale authorize on a missing row = %d %s, want 410", v.HTTPStatus, v.Code)
	}
	if !v.CacheControlNoStore {
		t.Fatal("a 410 MUST carry no-store (AZ-18b): a cached refusal would poison a later legitimate operation")
	}

	// A TERMINAL row answers with its stored result regardless of epoch (AZ-19).
	// Getting this backwards breaks disaster replay: re-driving a month-old
	// outbox would 410 on operations that already settled.
	stored := captureResolution()
	v = evaluate(billingcontract.OpCapture, terminalAuth(billingcontract.AuthorizationCaptured, &stored), &stored, nil, stored.FenceToken, stale)
	if v.HTTPStatus != 200 {
		t.Fatalf("a stale capture over a stored equal result = %d %s, want 200", v.HTTPStatus, v.Code)
	}

	// Capture/Release/Strand against a MISSING row are unknown_authorization,
	// NOT 410: they create nothing, and the two codes mean different things to
	// an operator.
	for _, op := range []billingcontract.AuthorizationOp{
		billingcontract.OpCapture, billingcontract.OpRelease, billingcontract.OpStrand,
	} {
		var incoming *Resolution
		if op != billingcontract.OpStrand {
			r := captureResolution()
			if op == billingcontract.OpRelease {
				r = releaseResolution()
			}
			incoming = &r
		}
		v := evaluate(op, nil, incoming, nil, 5, stale)
		if v.Code != billingcontract.CodeUnknownAuthorization {
			t.Errorf("%s on a missing row = %s, want unknown_authorization (AZ-18a)", op, v.Code)
		}
	}
}

// TestCancelOverStrandedIsRefused is AZ-9 — the enforcement point for "deadline
// expiry is operational, never financial". A stranded hold may only be resolved
// by Capture or by an audited, evidence-policy-backed Release.
func TestCancelOverStrandedIsRefused(t *testing.T) {
	v := evaluate(billingcontract.OpCancel, liveAuth(billingcontract.AuthorizationStranded), nil, nil, 0, guardNow)
	if v.HTTPStatus != 409 || v.Code != billingcontract.CodeStrandedNeedsResolution {
		t.Fatalf("cancel over STRANDED = %d %s, want 409 stranded_requires_resolution", v.HTTPStatus, v.Code)
	}
}

// TestMoneyEquivalentMismatchesAnswer200WithTheRealState is AZ-14/AZ-14a, and the
// two are NOT equally benign: a Cancel over RELEASED is a plausible race and
// counts, while a Release over CANCELLED is a CONTRADICTION about whether the
// provider was contacted and pages.
func TestMoneyEquivalentMismatchesAnswer200WithTheRealState(t *testing.T) {
	rel := releaseResolution()
	released := terminalAuth(billingcontract.AuthorizationReleased, &rel)

	v := evaluate(billingcontract.OpCancel, released, nil, nil, 0, guardNow)
	if v.HTTPStatus != 200 {
		t.Fatalf("cancel over RELEASED = %d, want 200 so the sender stops retrying", v.HTTPStatus)
	}
	if v.Next != billingcontract.AuthorizationReleased {
		t.Fatalf("the answer must report the ACTUAL state, got %s", v.Next)
	}
	if v.Alert != billingcontract.AlertCount {
		t.Fatalf("cancel over RELEASED alert = %s, want a counter (AZ-14a)", v.Alert)
	}

	v = evaluate(billingcontract.OpRelease, tombstone(), &rel, nil, rel.FenceToken, guardNow)
	if v.HTTPStatus != 200 {
		t.Fatalf("release over CANCELLED = %d, want 200", v.HTTPStatus)
	}
	if v.Next != billingcontract.AuthorizationCancelled {
		t.Fatalf("the answer must report CANCELLED, got %s", v.Next)
	}
	if v.Alert != billingcontract.AlertPage {
		t.Fatalf("release over CANCELLED alert = %s, want a PAGE: the tombstone and the release make contradictory claims about provider contact", v.Alert)
	}
}

// TestMoneyDivergentMismatchesPage is AZ-15, exhaustively: anything over
// CAPTURED that is not an equal Capture, a Capture over RELEASED, and a Capture
// over CANCELLED. Each is a state where two writers reached different
// conclusions about whether money should move, and none is absorbable.
func TestMoneyDivergentMismatchesPage(t *testing.T) {
	cap1 := captureResolution()
	captured := terminalAuth(billingcontract.AuthorizationCaptured, &cap1)
	rel := releaseResolution()
	released := terminalAuth(billingcontract.AuthorizationReleased, &rel)

	// Capture over CAPTURED with a different amount.
	other := captureResolution()
	other.RatedActual = money.MustParse("41")
	other.CustomerCharge = money.MustParse("41")
	assertPage(t, "capture conflict",
		evaluate(billingcontract.OpCapture, captured, &other, nil, other.FenceToken, guardNow),
		billingcontract.CodeCaptureConflict)

	// Release over CAPTURED.
	assertPage(t, "release over captured",
		evaluate(billingcontract.OpRelease, captured, &rel, nil, rel.FenceToken, guardNow),
		billingcontract.CodeAlreadyCaptured)

	// Cancel over CAPTURED.
	assertPage(t, "cancel over captured",
		evaluate(billingcontract.OpCancel, captured, nil, nil, 0, guardNow),
		billingcontract.CodeCancelOverCapture)

	// Capture over RELEASED.
	assertPage(t, "capture over released",
		evaluate(billingcontract.OpCapture, released, &cap1, nil, cap1.FenceToken, guardNow),
		billingcontract.CodeAlreadyReleased)

	// Capture over CANCELLED.
	assertPage(t, "capture over cancelled",
		evaluate(billingcontract.OpCapture, tombstone(), &cap1, nil, cap1.FenceToken, guardNow),
		billingcontract.CodeAuthorizationCancelled)

	// Capture with no row at all.
	assertPage(t, "capture with no row",
		evaluate(billingcontract.OpCapture, nil, &cap1, nil, cap1.FenceToken, guardNow),
		billingcontract.CodeUnknownAuthorization)
}

func assertPage(t *testing.T, name string, v Verdict, wantCode string) {
	t.Helper()
	if v.HTTPStatus != 409 {
		t.Errorf("%s = %d %s, want 409", name, v.HTTPStatus, v.Code)
	}
	if v.Code != wantCode {
		t.Errorf("%s code = %s, want %s", name, v.Code, wantCode)
	}
	if v.Alert != billingcontract.AlertPage {
		t.Errorf("%s alert = %s, want page (AZ-15)", name, v.Alert)
	}
}

// TestStrandedResolvesIdenticallyToActive is AT-32a: STRANDED is ACTIVE with an
// alarm attached, NOT a different financial state, so every recovery action must
// produce the identical settlement against either. A recovery correct only
// against ACTIVE fails intermittently, under exactly the load that makes the
// reaper fire.
func TestStrandedResolvesIdenticallyToActive(t *testing.T) {
	for _, op := range []billingcontract.AuthorizationOp{billingcontract.OpCapture, billingcontract.OpRelease} {
		res := captureResolution()
		if op == billingcontract.OpRelease {
			res = releaseResolution()
		}
		fromActive := evaluate(op, liveAuth(billingcontract.AuthorizationActive), &res, nil, res.FenceToken, guardNow)
		fromStranded := evaluate(op, liveAuth(billingcontract.AuthorizationStranded), &res, nil, res.FenceToken, guardNow)
		if fromActive.Next != fromStranded.Next {
			t.Errorf("%s: ACTIVE -> %s but STRANDED -> %s", op, fromActive.Next, fromStranded.Next)
		}
		if fromActive.HTTPStatus != fromStranded.HTTPStatus {
			t.Errorf("%s: ACTIVE -> %d but STRANDED -> %d", op, fromActive.HTTPStatus, fromStranded.HTTPStatus)
		}
		if fromActive.MovesMoney != fromStranded.MovesMoney {
			t.Errorf("%s: money movement differs between ACTIVE and STRANDED", op)
		}
	}
}

// TestFirstTerminalWinsAndIsThenImmutable is AZ-I9, the property the ADR says to
// test instead of enumerating the order-dependent rows.
//
// The protocol is deliberately NOT order-independent: {A, C, R} reaches CAPTURED
// when C arrives first and RELEASED when R does. What holds is that the FIRST
// terminal-producing operation fixes the state, and every later operation either
// returns that stored result or is refused — none changes it, and none moves
// money twice.
func TestFirstTerminalWinsAndIsThenImmutable(t *testing.T) {
	cap1 := captureResolution()
	rel := releaseResolution()

	// C then R: CAPTURED stands.
	captured := terminalAuth(billingcontract.AuthorizationCaptured, &cap1)
	v := evaluate(billingcontract.OpRelease, captured, &rel, nil, rel.FenceToken, guardNow)
	if v.Next != billingcontract.AuthorizationCaptured || v.HTTPStatus != 409 {
		t.Fatalf("C then R = %s %d, want CAPTURED 409", v.Next, v.HTTPStatus)
	}

	// R then C: RELEASED stands.
	released := terminalAuth(billingcontract.AuthorizationReleased, &rel)
	v = evaluate(billingcontract.OpCapture, released, &cap1, nil, cap1.FenceToken, guardNow)
	if v.Next != billingcontract.AuthorizationReleased || v.HTTPStatus != 409 {
		t.Fatalf("R then C = %s %d, want RELEASED 409", v.Next, v.HTTPStatus)
	}
}

// TestEveryStateOpPairIsDefined is the totality property of ADR-0001 §2a: an
// undefined pair is not a gap in a document, it is an implementation choosing
// its own behaviour under reordering.
func TestEveryStateOpPairIsDefined(t *testing.T) {
	states := append([]billingcontract.AuthorizationState{billingcontract.AuthorizationAbsent},
		billingcontract.AllAuthorizationStates()...)
	for _, state := range states {
		for _, op := range billingcontract.AllAuthorizationOps() {
			var existing *Authorization
			if state != billingcontract.AuthorizationAbsent {
				existing = liveAuth(state)
				if state.IsTerminal() {
					r := captureResolution()
					existing = terminalAuth(state, &r)
				}
			}
			var incoming *Resolution
			switch op {
			case billingcontract.OpCapture:
				r := captureResolution()
				incoming = &r
			case billingcontract.OpRelease:
				r := releaseResolution()
				incoming = &r
			case billingcontract.OpAuthorize, billingcontract.OpCancel, billingcontract.OpStrand:
				// no resolution accompanies these operations
			}
			v := evaluate(op, existing, incoming, authorizeCore(), 5, guardNow)
			if v.Code == "" {
				t.Errorf("(%s, %s) produced no code: the pair is undefined", orAbsentState(state), op)
			}
			if v.HTTPStatus == 0 {
				t.Errorf("(%s, %s) produced no status", orAbsentState(state), op)
			}
			if v.DecidedBy == "" {
				t.Errorf("(%s, %s) named no deciding guard", orAbsentState(state), op)
			}
		}
	}
}

func orAbsentState(s billingcontract.AuthorizationState) string {
	if s == billingcontract.AuthorizationAbsent {
		return "(absent)"
	}
	return string(s)
}

// TestRetentionPolicyRejectsAnInvertedPair is AZ-I10 at the domain level.
func TestRetentionPolicyRejectsAnInvertedPair(t *testing.T) {
	p := DefaultRetentionPolicy()
	if err := p.Validate(); err != nil {
		t.Fatalf("the recommended policy must be valid: %v", err)
	}
	p.TombstoneRetention = p.ReplayHorizon - time.Second
	if err := p.Validate(); err == nil {
		t.Fatal("tombstone_retention below replay_horizon MUST be rejected (AZ-I10)")
	}
}
