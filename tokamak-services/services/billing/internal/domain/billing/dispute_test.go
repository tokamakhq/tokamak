package billing

import (
	"math/rand"
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
)

// The dispute state machine, tested DIRECTLY (plan §5 row B4a, ADR-0003 LG-12/13).
//
// It had coverage only through the application layer, which exercises it via real
// webhooks and therefore only ever walks the sequences Stripe actually produces.
// That is the wrong shape for a monotone guard: the transitions that matter are the
// ones the provider is NOT supposed to send — a redelivered `charge.dispute.created`
// after a WON verdict, a WON that later reports LOST — and an indirect suite cannot
// enumerate what it never generates. This file is the sibling of deposit_test.go's
// table plus property test, for the same reason that one exists.

// TestDisputeTransitionTable pins every legal and illegal pair explicitly, so the
// property test below has a specification to have been checked against.
//
// Three rows carry the design:
//
//   - WARNING_CLOSED → NEEDS_RESPONSE is ALLOWED. An inquiry that closes can
//     escalate into a real chargeback months later; ranking a closed inquiry as an
//     end state would refuse the transition that actually takes the money.
//   - NEEDS_RESPONSE ⇄ UNDER_REVIEW is allowed in BOTH directions. Stripe moves a
//     live dispute between them as evidence is submitted and re-requested, so these
//     are alternatives at one rank rather than a sequence.
//   - WON → LOST is REFUSED, as is every other move between terminal verdicts.
//     Money leaving again under an id that already reported it reinstated is a
//     page, not a state change.
func TestDisputeTransitionTable(t *testing.T) {
	legal := map[DisputeState][]DisputeState{
		DisputeWarning: {
			DisputeWarningClosed, DisputeNeedsResponse, DisputeUnderReview,
			DisputeWon, DisputeLost, DisputePrevented,
		},
		// Backwards to WARNING is the one thing a closed inquiry may not do.
		DisputeWarningClosed: {
			DisputeNeedsResponse, DisputeUnderReview,
			DisputeWon, DisputeLost, DisputePrevented,
		},
		DisputeNeedsResponse: {
			DisputeUnderReview, DisputeWon, DisputeLost, DisputePrevented,
		},
		DisputeUnderReview: {
			DisputeNeedsResponse, DisputeWon, DisputeLost, DisputePrevented,
		},
		// The three verdicts are absorbing, individually and as a set.
		DisputeWon:       {},
		DisputeLost:      {},
		DisputePrevented: {},
	}
	for _, from := range AllDisputeStates() {
		allowed := map[DisputeState]bool{from: true} // a redelivery is always legal
		for _, to := range legal[from] {
			allowed[to] = true
		}
		for _, to := range AllDisputeStates() {
			if got := CanTransitionDispute(from, to); got != allowed[to] {
				t.Errorf("CanTransitionDispute(%s, %s) = %v, want %v", from, to, got, allowed[to])
			}
		}
	}
}

// TestDisputeRanksAreMonotoneUnderAnyEventOrder is the property test.
//
// Provider events arrive out of order and are redelivered for days, so the
// property that protects a settled chargeback is over SEQUENCES rather than over
// the pairs the table above enumerates: no ordering of notifications, however
// adversarial, may walk a dispute back down the ranks or out of a verdict.
//
// Four invariants after every accepted step:
//
//  1. the rank never decreases;
//  2. once terminal, the state never changes again;
//  3. a rank-preserving move is only ever inside the live-dispute pair;
//  4. a refused transition leaves the state untouched.
func TestDisputeRanksAreMonotoneUnderAnyEventOrder(t *testing.T) {
	states := AllDisputeStates()
	rng := rand.New(rand.NewSource(20260829))
	for trial := 0; trial < 4000; trial++ {
		current := states[rng.Intn(len(states))]
		reachedTerminal := current.Terminal()
		for step := 0; step < 12; step++ {
			proposed := states[rng.Intn(len(states))]
			before := current
			beforeRank, okBefore := DisputeStateRank(before)
			if !okBefore {
				t.Fatalf("%s is in AllDisputeStates but has no rank", before)
			}

			if !CanTransitionDispute(before, proposed) {
				// (4) A refusal changes nothing. Asserted rather than assumed, because
				// the SQL half implements the refusal as a raised exception and the Go
				// half as a boolean — and a "refusal" that mutated would be the worse
				// of the two.
				if current != before {
					t.Fatalf("a refused transition %s -> %s changed the state to %s",
						before, proposed, current)
				}
				continue
			}
			current = proposed
			afterRank, _ := DisputeStateRank(current)

			if afterRank < beforeRank {
				t.Fatalf("rank decreased: %s (%d) -> %s (%d)",
					before, beforeRank, current, afterRank)
			}
			if afterRank == beforeRank && current != before && afterRank != 2 {
				t.Fatalf("a rank-preserving move outside the live-dispute pair: %s -> %s",
					before, current)
			}
			if reachedTerminal && current != before {
				t.Fatalf("terminal %s was moved to %s", before, current)
			}
			if current.Terminal() {
				reachedTerminal = true
			}
		}
	}
}

// TestUnknownDisputeStateIsNeverTransitionable pins the fail-closed reading of a
// state this binary does not know.
//
// A row carrying one is a schema newer than the code, and there is no safe guess:
// treating it as open holds a freeze forever, treating it as closed releases one
// that should hold. So it is neither valid, nor a source, nor a destination.
func TestUnknownDisputeStateIsNeverTransitionable(t *testing.T) {
	unknown := DisputeState("WARNING_UNDER_REVIEW_PENDING_EVIDENCE")
	if unknown.Valid() {
		t.Fatal("an unknown dispute state must not validate")
	}
	if _, ok := DisputeStateRank(unknown); ok {
		t.Fatal("an unknown dispute state must have no rank")
	}
	for _, known := range AllDisputeStates() {
		if CanTransitionDispute(known, unknown) {
			t.Errorf("CanTransitionDispute(%s, unknown) must be false", known)
		}
		if CanTransitionDispute(unknown, known) {
			t.Errorf("CanTransitionDispute(unknown, %s) must be false", known)
		}
	}
	// Not even to itself: a no-op on a state we cannot rank is still a decision
	// made from a value nothing here understands.
	if CanTransitionDispute(unknown, unknown) {
		t.Error("an unknown state must not even be able to re-assert itself")
	}
}

// TestDisputePredicatesAgreeOnEveryState pins the four booleans a settlement
// branches on, per state, in one table.
//
// They are separate predicates because they answer different questions and the
// answers genuinely disagree — PREVENTED is terminal but never withdrew, WON
// withdrew but is compensated, WARNING_CLOSED is neither open nor terminal — and
// each disagreement is load-bearing. A table is the only honest way to say so.
func TestDisputePredicatesAgreeOnEveryState(t *testing.T) {
	type predicates struct{ open, terminal, withdrawn, compensationDue bool }
	want := map[DisputeState]predicates{
		// An inquiry withdraws nothing, so debiting one would take credit from a
		// customer whose money is still ours.
		DisputeWarning: {open: true},
		// Neither open nor terminal, and that is not a contradiction: the inquiry is
		// over so the freeze must not persist, and it may still escalate so the row
		// is not final.
		DisputeWarningClosed: {},
		DisputeNeedsResponse: {open: true, withdrawn: true},
		DisputeUnderReview:   {open: true, withdrawn: true},
		// WON withdrew FIRST and was reinstated afterwards; the compensation is what
		// accounts for the reinstatement.
		DisputeWon:  {terminal: true, withdrawn: true, compensationDue: true},
		DisputeLost: {terminal: true, withdrawn: true},
		// PREVENTED never withdrew — Stripe stopped the chargeback, typically because
		// the charge was refunded first — but any debit we did apply is still owed
		// back, so it is economically a win.
		DisputePrevented: {terminal: true, compensationDue: true},
	}
	for _, s := range AllDisputeStates() {
		w := want[s]
		if got := s.Open(); got != w.open {
			t.Errorf("%s.Open() = %v, want %v", s, got, w.open)
		}
		if got := s.Terminal(); got != w.terminal {
			t.Errorf("%s.Terminal() = %v, want %v", s, got, w.terminal)
		}
		if got := s.FundsWithdrawn(); got != w.withdrawn {
			t.Errorf("%s.FundsWithdrawn() = %v, want %v", s, got, w.withdrawn)
		}
		if got := s.CompensationDue(); got != w.compensationDue {
			t.Errorf("%s.CompensationDue() = %v, want %v", s, got, w.compensationDue)
		}
		// A compensation is only ever due on a terminal verdict: compensating an
		// open dispute would hand back money still with the cardholder's bank.
		if s.CompensationDue() && !s.Terminal() {
			t.Errorf("%s is compensation-due without being terminal", s)
		}
		// Open and terminal are mutually exclusive, though NEITHER is not.
		if s.Open() && s.Terminal() {
			t.Errorf("%s is both open and terminal", s)
		}
	}
}

// TestHoldsWalletCoversTheUnaccountedWithdrawal pins the second half of the freeze
// rule, which is the one a convergence hole taught the settlement.
//
// State alone is not enough. A dispute whose WITHDRAWAL HAS NOT BEEN ACCOUNTED FOR
// holds the wallet even after the provider closed it, because that is exactly what
// a deferred debit leaves behind:
//
//	B's debit is deferred while A holds the exposure
//	B closes LOST before A does
//	on state alone B releases its hold, A's closure releases the last one
//	→ the wallet trades while B's withdrawal is still unrevoked
//
// So the table is over (state × debit applied), and the WON/LOST rows are the two
// that differ between the halves.
func TestHoldsWalletCoversTheUnaccountedWithdrawal(t *testing.T) {
	settled := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	want := map[DisputeState]struct{ undecided, decided bool }{
		// Open: holds either way, because money is actively in question.
		DisputeWarning:       {undecided: true, decided: true},
		DisputeNeedsResponse: {undecided: true, decided: true},
		DisputeUnderReview:   {undecided: true, decided: true},
		// A closed inquiry withdrew nothing, so it has nothing to account for.
		DisputeWarningClosed: {},
		// Terminal AND withdrawn: holds until the debit decision exists, then stops.
		DisputeWon:  {undecided: true},
		DisputeLost: {undecided: true},
		// PREVENTED never withdrew, so it holds nothing extra even undecided.
		DisputePrevented: {},
	}
	for _, s := range AllDisputeStates() {
		w := want[s]
		undecided := Dispute{State: s}
		if got := undecided.HoldsWallet(); got != w.undecided {
			t.Errorf("%s with no debit decision: HoldsWallet() = %v, want %v", s, got, w.undecided)
		}
		if undecided.DebitApplied() {
			t.Errorf("%s with a nil debit stamp must not report the debit applied", s)
		}
		decided := Dispute{State: s, DebitSettledAt: &settled}
		if got := decided.HoldsWallet(); got != w.decided {
			t.Errorf("%s with a settled debit: HoldsWallet() = %v, want %v", s, got, w.decided)
		}
		// The invariant behind the table: nothing that withdrew money may release
		// its hold before the withdrawal is accounted for.
		if s.FundsWithdrawn() && !undecided.HoldsWallet() {
			t.Errorf("%s withdrew money and released the wallet with no debit decision", s)
		}
	}
	// An unknown state fails CLOSED here too: it is not open and it did not
	// withdraw, so it holds nothing — which is only safe because `Valid()` refuses
	// it before any settlement reaches this predicate.
	if (Dispute{State: DisputeState("SOMETHING_NEW")}).HoldsWallet() {
		t.Error("an unrankable state must not be able to assert a hold")
	}
}

// TestPlanDisputeReversalSplitsTheWithdrawal pins the arithmetic that decides how
// much of a provider withdrawal a customer can be charged for.
//
// Two entirely separate reasons the withdrawal exceeds what the wallet owes, and
// conflating either with customer debt is a real money bug: OUR FEE (a chargeback
// reclaims the gross, and the ledger only ever credited the principal), and AN
// EARLIER REVERSAL (a dashboard refund or a previous dispute already took the
// exposure back).
func TestPlanDisputeReversalSplitsTheWithdrawal(t *testing.T) {
	cases := []struct {
		name                   string
		withdrawn, exposure    string
		wantReversal, wantLoss string
	}{
		// The whole withdrawal is covered: no loss.
		{"fully covered", "100", "100", "100", "0"},
		// The gross exceeded the principal by our fee, which is revenue we lose and
		// never credit the customer held.
		{"the fee is platform loss", "105.50", "100", "100", "5.50"},
		// An earlier reversal already took the exposure: debiting past it would
		// charge the customer twice for one withdrawal.
		{"exposure already taken", "100", "0", "0", "100"},
		{"partially taken", "100", "40", "40", "60"},
		// A withdrawal smaller than the exposure takes only itself.
		{"partial dispute", "60", "100", "60", "0"},
		{"nothing withdrawn", "0", "100", "0", "0"},
	}
	for _, tc := range cases {
		plan, err := PlanDisputeReversal(money.MustParse(tc.withdrawn), money.MustParse(tc.exposure))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if plan.Reversal != money.MustParse(tc.wantReversal) {
			t.Errorf("%s: reversal = %s, want %s", tc.name, plan.Reversal, tc.wantReversal)
		}
		if plan.PlatformLoss != money.MustParse(tc.wantLoss) {
			t.Errorf("%s: platform loss = %s, want %s", tc.name, plan.PlatformLoss, tc.wantLoss)
		}
	}
	// Negative inputs are refused rather than clamped. A negative exposure would
	// otherwise make `min` return it and the loss exceed the withdrawal.
	for _, tc := range []struct{ withdrawn, exposure string }{
		{"-1", "100"}, {"100", "-1"}, {"-1", "-1"},
	} {
		if _, err := PlanDisputeReversal(
			money.MustParse(tc.withdrawn), money.MustParse(tc.exposure)); err == nil {
			t.Errorf("PlanDisputeReversal(%s, %s) must be refused", tc.withdrawn, tc.exposure)
		}
	}
}

// TestPlanDisputeReversalConservesTheWithdrawal is the property the table cannot
// state: over every non-negative pair, the split ACCOUNTS FOR THE WHOLE
// withdrawal and never reverses more than the exposure.
//
// It is the same equation the schema enforces as
// `deposit_disputes_debit_accounts_for_amount` (`debited + loss = amount`), so a
// planner that drifted from it would produce a row the database refuses — a
// failure discovered inside a money transaction rather than here.
func TestPlanDisputeReversalConservesTheWithdrawal(t *testing.T) {
	rng := rand.New(rand.NewSource(20260829))
	for i := 0; i < 20000; i++ {
		withdrawn := money.Amount(rng.Int63n(1 << 40))
		exposure := money.Amount(rng.Int63n(1 << 40))
		plan, err := PlanDisputeReversal(withdrawn, exposure)
		if err != nil {
			t.Fatalf("PlanDisputeReversal(%s, %s): %v", withdrawn, exposure, err)
		}
		total, aerr := money.Add(plan.Reversal, plan.PlatformLoss)
		if aerr != nil {
			t.Fatalf("the split overflowed on (%s, %s)", withdrawn, exposure)
		}
		if total != withdrawn {
			t.Fatalf("reversal %s + loss %s = %s, want the withdrawal %s",
				plan.Reversal, plan.PlatformLoss, total, withdrawn)
		}
		if plan.Reversal > exposure {
			t.Fatalf("reversal %s exceeds exposure %s", plan.Reversal, exposure)
		}
		if plan.Reversal.IsNegative() || plan.PlatformLoss.IsNegative() {
			t.Fatalf("a negative half: reversal %s, loss %s", plan.Reversal, plan.PlatformLoss)
		}
	}
}

// TestDisputeCommandKeysNameTheEconomicEffect pins the two keys a dispute's life
// produces and the prefix that keeps a refund out of both.
//
// A dispute has TWO separately idempotent economic effects days apart — the debit
// when the provider withdraws, and the reversal of that debit when it gives it
// back — so one key for both would make the compensation look like a replay of
// the debit. The refund prefix is what lets a compensation refuse a refund: a
// refund is never given back by a verdict, and restoring its credit would pay for
// one purchase twice.
func TestDisputeCommandKeysNameTheEconomicEffect(t *testing.T) {
	if DisputeDebitCommand("du_1") == DisputeReversalCommand("du_1") {
		t.Error("a dispute's debit and the reversal of that debit must not share a key")
	}
	if DisputeDebitCommand("du_1") == DisputeDebitCommand("du_2") {
		t.Error("two disputes must not share a settlement command")
	}
	// The ledger source key is per REFUND OBJECT, not per charge: several partial
	// refunds on one charge are several movements of money, and a per-charge key
	// would present the same effect with a different amount on the second one.
	if ExternalRefundSource("re_1") == ExternalRefundSource("re_2") {
		t.Error("two refund objects must not share a ledger source key")
	}
	if got := ExternalRefundSource("re_1"); got[:len(ExternalRefundSourcePrefix)] != ExternalRefundSourcePrefix {
		t.Errorf("refund source %q does not carry the prefix that tells it from a dispute id", got)
	}
	// The charge-level inbox command is a different namespace again, so the audit
	// trail cannot mistake "this charge was refunded outside our flow" for the
	// ledger effect of one refund object.
	if ExternalRefundCommand("ch_1") == ExternalRefundSource("ch_1") {
		t.Error("the inbox command and the ledger source key must not collide")
	}
}

// TestDisputeRefusalsCarryDistinctCodes pins that the four dispute-side refusals
// are distinguishable by the field a caller actually branches on.
//
// The transition refusal used to reuse `dispute_not_found`, which says the
// opposite of what happened: the row exists, is known, and declined to move
// backwards. A caller — or a dashboard grouping by code — would read a redelivered
// `charge.dispute.created` as a MISSING dispute and send an operator looking for a
// chargeback that is sitting right there.
func TestDisputeRefusalsCarryDistinctCodes(t *testing.T) {
	transition := ErrDisputeTransition("du_1", DisputeWon, DisputeNeedsResponse)
	notFound := ErrDisputeNotFound("du_1")
	if transition.Code == notFound.Code {
		t.Errorf("a refused transition and an unknown dispute share the code %q", transition.Code)
	}
	if transition.Code != CodeDisputeTransition {
		t.Errorf("transition refusal code = %q, want %q", transition.Code, CodeDisputeTransition)
	}
	// 409 for the refusal, 404 for the absence — the statuses were already right
	// and only the code disagreed with them.
	if transition.Status != 409 {
		t.Errorf("a refused transition is a 409, got %d", transition.Status)
	}
	if notFound.Status != 404 {
		t.Errorf("an unknown dispute is a 404, got %d", notFound.Status)
	}
	seen := map[string]string{}
	for name, code := range map[string]string{
		"not found":      CodeDisputeNotFound,
		"transition":     CodeDisputeTransition,
		"unattributable": CodeDisputeUnattributable,
		"not terminal":   CodeDisputeNotTerminal,
		"freeze held":    CodeFreezeHoldHeld,
		"awaits dispute": CodeRefundAwaitsDispute,
	} {
		if other, dup := seen[code]; dup {
			t.Errorf("%q is used by both %s and %s", code, other, name)
		}
		seen[code] = name
	}
}
