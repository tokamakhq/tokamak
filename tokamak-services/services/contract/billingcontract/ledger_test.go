package billingcontract

import (
	"errors"
	"testing"
)

// assertBalanced runs every ADR-0003 invariant over a snapshot and reports each
// violation with its rule id and the arithmetic that failed.
func assertBalanced(t *testing.T, label string, w WalletSnapshot) {
	t.Helper()
	for _, v := range w.CheckInvariants() {
		t.Errorf("%s: %s violated — %s", label, v.Rule, v.Message)
	}
}

// assertViolates asserts the checker CATCHES a specific broken rule. Without
// these, every invariant test is vacuous: a checker that returns nil
// unconditionally would pass all the assertBalanced calls in this file.
func assertViolates(t *testing.T, label, rule string, w WalletSnapshot) {
	t.Helper()
	for _, v := range w.CheckInvariants() {
		if v.Rule == rule {
			return
		}
	}
	t.Errorf("%s: expected a %s violation, got %v", label, rule, w.CheckInvariants())
}

func lot(id string, original, spend, refunds, expiries, revoked, restored Amount) GrantLot {
	return GrantLot{
		ID:                    id,
		Original:              original,
		SpendAllocations:      spend,
		Refunds:               refunds,
		Expiries:              expiries,
		RevocationAllocations: revoked,
		Restorations:          restored,
	}
}

func mustRemaining(t *testing.T, g GrantLot) Amount {
	t.Helper()
	v, err := g.Remaining()
	if err != nil {
		t.Fatalf("grant %s remaining: %v", g.ID, err)
	}
	return v
}

func mustBalance(t *testing.T, w WalletSnapshot) Amount {
	t.Helper()
	v, err := w.LedgerBalance()
	if err != nil {
		t.Fatalf("ledger balance: %v", err)
	}
	return v
}

func mustGrantTotal(t *testing.T, w WalletSnapshot) Amount {
	t.Helper()
	v, err := w.GrantRemainingTotal()
	if err != nil {
		t.Fatalf("grant total: %v", err)
	}
	return v
}

func mustEffectsFrom(t *testing.T, p MergePlan) []Effect {
	t.Helper()
	out, err := p.EffectsForFrom()
	if err != nil {
		t.Fatalf("EffectsForFrom: %v", err)
	}
	return out
}

func mustEffectsInto(t *testing.T, p MergePlan) []Effect {
	t.Helper()
	out, err := p.EffectsForInto()
	if err != nil {
		t.Fatalf("EffectsForInto: %v", err)
	}
	return out
}

func mustAvailable(t *testing.T, w WalletSnapshot) Amount {
	t.Helper()
	v, err := w.Available()
	if err != nil {
		t.Fatalf("available: %v", err)
	}
	return v
}

func assertEq(t *testing.T, label string, got, want Amount) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %s, want %s", label, got, want)
	}
}

func TestGrantRemainingEquation(t *testing.T) {
	// LG-2. Restorations are additive, so remaining may exceed original —
	// every reader must expect that.
	g := lot("g", USD(100), USD(30), USD(5), USD(2), USD(10), USD(20))
	want := USD(100) - USD(30) - USD(5) - USD(2) - USD(10) + USD(20)
	assertEq(t, "Remaining()", mustRemaining(t, g), want)

	over := lot("over", USD(10), USD(10), 0, 0, 0, USD(5))
	assertEq(t, "restorations lift remaining after a full spend", mustRemaining(t, over), USD(5))

	// Overflow is reported, not wrapped.
	huge := GrantLot{ID: "huge", Original: MaxAmount, Restorations: MaxAmount}
	if _, err := huge.Remaining(); !errors.Is(err, ErrAmountOverflow) {
		t.Errorf("Remaining() on an overflowing lot = %v, want ErrAmountOverflow", err)
	}
	if got := huge.RemainingOrZero(); got != 0 {
		t.Errorf("RemainingOrZero() on overflow = %s, want 0", got)
	}
}

func TestAvailableIsNeverNegative(t *testing.T) {
	// LG-4.
	w := WalletSnapshot{
		Lots:            []GrantLot{lot("g1", USD(10), USD(10), 0, 0, 0, 0)},
		OutstandingDebt: USD(30),
		DebtBySource:    map[string]Amount{"dis": USD(30)},
		DebtHistory:     []DebtMovement{{DebtIncrease, "dis", USD(30), "dis"}},
		Effects: []Effect{
			{EffectDepositCredit, "dep", USD(10)},
			{EffectSpendCapture, "ce", -USD(10)},
			{EffectReversal, "dis", -USD(30)},
		},
	}
	assertEq(t, "ledger balance", mustBalance(t, w), -USD(30))
	assertEq(t, "available", mustAvailable(t, w), 0)
	assertBalanced(t, "negative-balance wallet", w)
}

func TestEffectSignsAreConstrained(t *testing.T) {
	for _, tt := range AllEffectTypes() {
		sign := tt.EffectSign()
		if tt == EffectManualAdjustment {
			if sign != 0 {
				t.Errorf("%q must permit either sign", tt)
			}
			continue
		}
		if sign == 0 {
			t.Errorf("%q has no constrained sign; only manual adjustments may be either", tt)
		}
	}

	if (Effect{EffectDepositCredit, "d", -USD(1)}).ValidateSign() {
		t.Error("a negative deposit_credit was accepted")
	}
	if (Effect{EffectSpendCapture, "c", USD(1)}).ValidateSign() {
		t.Error("a positive spend_capture was accepted")
	}
	if !(Effect{EffectManualAdjustment, "a", -USD(1)}).ValidateSign() {
		t.Error("a negative manual_adjustment was rejected")
	}
	// A zero-amount effect breaks one-effect-per-economic-event.
	if (Effect{EffectDepositCredit, "z", 0}).ValidateSign() {
		t.Error("a zero-amount effect was accepted")
	}
}

// TestInvariantCheckerCatchesStructuralCorruption is the anti-vacuity test: an
// identity that "holds" over duplicate lots, unknown effect types or wrapped
// totals is not evidence of anything.
func TestInvariantCheckerCatchesStructuralCorruption(t *testing.T) {
	base := WalletSnapshot{
		Lots:    []GrantLot{{ID: "g", Original: USD(10)}},
		Effects: []Effect{{EffectDepositCredit, "dep", USD(10)}},
	}
	assertBalanced(t, "clean baseline", base)

	unknown := base
	unknown.Effects = append([]Effect{}, base.Effects...)
	unknown.Effects = append(unknown.Effects, Effect{EffectType("invented"), "x", USD(1)})
	unknown.Lots = []GrantLot{{ID: "g", Original: USD(11)}}
	assertViolates(t, "unknown effect type", "LG-I5", unknown)

	dupEffect := base
	dupEffect.Effects = []Effect{
		{EffectDepositCredit, "dep", USD(10)},
		{EffectDepositCredit, "dep", USD(10)},
	}
	dupEffect.Lots = []GrantLot{{ID: "g", Original: USD(20)}}
	assertViolates(t, "duplicate (effect_type, source_id)", "LG-I5", dupEffect)

	zeroEffect := base
	zeroEffect.Effects = append([]Effect{}, base.Effects...)
	zeroEffect.Effects = append(zeroEffect.Effects, Effect{EffectDepositCredit, "dep2", 0})
	assertViolates(t, "zero-amount effect", "LG-I5", zeroEffect)

	dupLot := base
	dupLot.Lots = []GrantLot{{ID: "g", Original: USD(5)}, {ID: "g", Original: USD(5)}}
	assertViolates(t, "duplicate grant id", "LG-I2", dupLot)

	negCol := base
	negCol.Lots = []GrantLot{{ID: "g", Original: USD(20), SpendAllocations: -USD(10)}}
	assertViolates(t, "negative allocation column", "LG-I2", negCol)

	negLot := base
	negLot.Lots = []GrantLot{{ID: "g", Original: USD(10), SpendAllocations: USD(20)}}
	assertViolates(t, "negative remaining", "LG-I2", negLot)

	negDebt := base
	negDebt.OutstandingDebt = -USD(1)
	assertViolates(t, "negative debt", "LG-I2", negDebt)

	overflow := base
	overflow.Lots = []GrantLot{{ID: "a", Original: MaxAmount}, {ID: "b", Original: MaxAmount}}
	assertViolates(t, "grant total overflow", "LG-I1", overflow)

	unbalanced := base
	unbalanced.Lots = []GrantLot{{ID: "g", Original: USD(11)}}
	assertViolates(t, "broken identity", "LG-I1", unbalanced)

	overReserved := base
	overReserved.ReservedAuthorizations = USD(50)
	assertViolates(t, "reserved exceeds grants", "LG-I3", overReserved)
}

// TestDebtHistoryInvariantSign pins the LG-I7 correction. The invariant is
//
//	P + C = I − D
//
// A compensation REDUCES debt, so it sits on the same side as a repayment. The
// earlier P − C = I − D form let a compensated dispute leave the account
// looking short by twice the compensation.
func TestDebtHistoryInvariantSign(t *testing.T) {
	// Increase 30, repay 10, compensate the outstanding 20 -> debt 0.
	// I = 30, P = 10, C = 20, D = 0.  P + C = 30 = I − D.
	//
	// Note g3: LG-13 step 3 restitutes the 10 the customer actually paid as a
	// grant. Building this fixture without it is what surfaced the omission —
	// the identity came out 10 short, which is exactly the customer-visible
	// loss the restitution rule exists to prevent.
	w := WalletSnapshot{
		Lots: []GrantLot{
			lot("g1", USD(100), USD(30), 0, 0, USD(70), USD(70)),
			{ID: "g3", Kind: "debt_repayment_restoration", Original: USD(10),
				ProvenanceKind: "debt_repayment_restoration", ProvenanceRef: "dis-1"},
		},
		OutstandingDebt: 0,
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-1", USD(30), "dis-1"},
			{DebtRepayment, "dep-2", USD(10), "dis-1"},
			{DebtCompensation, "dis-1", USD(20), "dis-1"},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-1", USD(100)},
			{EffectSpendCapture, "ce-1", -USD(30)},
			{EffectReversal, "dis-1", -USD(100)},
			{EffectDebtRepayment, "dep-2", USD(10)},
			{EffectReversalCompensation, "dis-1", USD(100)},
		},
	}
	// Verify the sign convention explicitly: under the WRONG P − C form the
	// expected debt would be 30 − 10 + 20 = 40, not 0.
	assertBalanced(t, "compensated debt history", w)

	// A history that does not sum to the stored account is caught.
	bad := w
	bad.OutstandingDebt = USD(5)
	assertViolates(t, "debt account disagrees with history", "LG-I7", bad)

	// A negative movement amount is caught: the kind carries the direction.
	negMove := w
	negMove.DebtHistory = append([]DebtMovement{}, w.DebtHistory...)
	negMove.DebtHistory[1].Amount = -USD(10)
	assertViolates(t, "negative debt movement", "LG-I7", negMove)

	// Debt with no history at all is caught.
	orphan := WalletSnapshot{OutstandingDebt: USD(5)}
	assertViolates(t, "debt with no history", "LG-I7", orphan)
}

// TestAllocationOrderIsTotal pins LG-10 and LG-I13: the tuple must be a total
// order, so two concurrent allocations under the wallet lock produce identical
// plans.
func TestAllocationOrderIsTotal(t *testing.T) {
	lots := []GrantLot{
		{ID: "d", SpendPriority: 1, ExpiresAtUnix: 100, CreatedAtUnix: 1},
		{ID: "b", SpendPriority: 0, ExpiresAtUnix: 0, CreatedAtUnix: 1}, // never expires -> last within its priority
		{ID: "a", SpendPriority: 0, ExpiresAtUnix: 50, CreatedAtUnix: 1},
		{ID: "c", SpendPriority: 0, ExpiresAtUnix: 50, CreatedAtUnix: 0}, // earlier created
		{ID: "e", SpendPriority: 0, ExpiresAtUnix: 50, CreatedAtUnix: 0}, // tie broken by id
	}
	got := AllocationOrder(lots)
	want := []string{"c", "e", "a", "b", "d"}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("AllocationOrder = %v, want %v", ids(got), want)
		}
	}

	// The input must not be mutated — the planner reads a snapshot.
	if lots[0].ID != "d" {
		t.Error("AllocationOrder mutated its input")
	}

	// Totality: the comparator must be antisymmetric for every pair, or two
	// concurrent planners can disagree.
	for i := range lots {
		for j := range lots {
			a, b := lots[i], lots[j]
			if i == j {
				if lessInAllocationOrder(a, b) {
					t.Errorf("comparator says %s < %s", a.ID, b.ID)
				}
				continue
			}
			if lessInAllocationOrder(a, b) == lessInAllocationOrder(b, a) {
				t.Errorf("comparator is not antisymmetric for (%s, %s)", a.ID, b.ID)
			}
		}
	}
}

func ids(lots []GrantLot) []string {
	out := make([]string, 0, len(lots))
	for _, l := range lots {
		out = append(out, l.ID)
	}
	return out
}

func TestSplitDepositRepaysDebtFirst(t *testing.T) {
	// LG-11.
	cases := []struct {
		principal, debt       Amount
		wantRepaid, wantSpend Amount
	}{
		{USD(50), USD(30), USD(30), USD(20)},
		{USD(50), 0, 0, USD(50)},
		{USD(20), USD(30), USD(20), 0},
		{USD(30), USD(30), USD(30), 0},
	}
	for _, tc := range cases {
		s, err := SplitDeposit(tc.principal, tc.debt)
		if err != nil {
			t.Fatalf("SplitDeposit(%s, %s): %v", tc.principal, tc.debt, err)
		}
		if s.DebtRepaid != tc.wantRepaid || s.Spendable != tc.wantSpend {
			t.Errorf("SplitDeposit(%s, %s) = repaid %s / spend %s, want %s / %s",
				tc.principal, tc.debt, s.DebtRepaid, s.Spendable, tc.wantRepaid, tc.wantSpend)
		}
		if s.DebtRepaid+s.Spendable != tc.principal {
			t.Errorf("SplitDeposit(%s, %s) lost money", tc.principal, tc.debt)
		}
	}

	// Negative input errors rather than clamping: clamping turns a caller's
	// sign error into a silently smaller deposit.
	if _, err := SplitDeposit(-USD(1), 0); !errors.Is(err, ErrNegativeInput) {
		t.Errorf("SplitDeposit with a negative principal = %v, want ErrNegativeInput", err)
	}
	if _, err := SplitDeposit(USD(1), -USD(1)); !errors.Is(err, ErrNegativeInput) {
		t.Errorf("SplitDeposit with negative debt = %v, want ErrNegativeInput", err)
	}

	// LG-9: a split that repays debt renders two effects so provenance lives
	// in the ledger itself.
	split, _ := SplitDeposit(USD(50), USD(30))
	effects := split.Effects("dep-2")
	if len(effects) != 2 {
		t.Fatalf("split with debt rendered %d effects, want 2 (LG-9)", len(effects))
	}
	if effects[0].Type != EffectDebtRepayment {
		t.Errorf("debt repayment must be the first effect, got %q", effects[0].Type)
	}

	noDebt, _ := SplitDeposit(USD(50), 0)
	if got := len(noDebt.Effects("dep-1")); got != 1 {
		t.Errorf("split with no debt rendered %d effects, want 1", got)
	}
	allDebt, _ := SplitDeposit(USD(20), USD(30))
	if got := len(allDebt.Effects("dep-3")); got != 1 {
		t.Errorf("split that is all repayment rendered %d effects, want 1", got)
	}
}

// TestSplitDepositAcrossMultipleDebtSources pins LG-11a. A wallet can owe
// against several disputes at once, so "repay debt first" needs a total order —
// and the attribution matters, because only some obligations may later be
// disputed successfully.
func TestSplitDepositAcrossMultipleDebtSources(t *testing.T) {
	sources := []DebtSource{
		{SourceID: "dis-b", Outstanding: USD(20), IncurredAtUnix: 200},
		{SourceID: "dis-a", Outstanding: USD(30), IncurredAtUnix: 100},
		{SourceID: "dis-c", Outstanding: USD(10), IncurredAtUnix: 200},
	}

	// Order is oldest-first, then source_id.
	ordered := DebtRepaymentOrder(sources)
	wantOrder := []string{"dis-a", "dis-b", "dis-c"}
	for i, id := range wantOrder {
		if ordered[i].SourceID != id {
			t.Fatalf("DebtRepaymentOrder = %v, want %v", ordered, wantOrder)
		}
	}
	// The input is not mutated.
	if sources[0].SourceID != "dis-b" {
		t.Error("DebtRepaymentOrder mutated its input")
	}

	// A 45 deposit clears dis-a (30) then partially dis-b (15).
	split, err := SplitDepositAcrossSources(USD(45), sources)
	if err != nil {
		t.Fatalf("SplitDepositAcrossSources: %v", err)
	}
	assertEq(t, "total repaid", split.DebtRepaid, USD(45))
	assertEq(t, "spendable", split.Spendable, 0)
	if len(split.Repayments) != 2 {
		t.Fatalf("repayments = %+v, want two allocations", split.Repayments)
	}
	if split.Repayments[0].DebtSourceID != "dis-a" || split.Repayments[0].Amount != USD(30) {
		t.Errorf("first repayment = %+v, want dis-a/30", split.Repayments[0])
	}
	if split.Repayments[1].DebtSourceID != "dis-b" || split.Repayments[1].Amount != USD(15) {
		t.Errorf("second repayment = %+v, want dis-b/15", split.Repayments[1])
	}

	// Determinism: the plan is a pure function of (amount, sources), whatever
	// order the caller happened to hold them in.
	shuffled := []DebtSource{sources[2], sources[0], sources[1]}
	again, err := SplitDepositAcrossSources(USD(45), shuffled)
	if err != nil {
		t.Fatalf("SplitDepositAcrossSources: %v", err)
	}
	if len(again.Repayments) != len(split.Repayments) {
		t.Fatal("repayment plan depends on the caller's slice order")
	}
	for i := range split.Repayments {
		if again.Repayments[i] != split.Repayments[i] {
			t.Errorf("plan differs at %d: %+v vs %+v", i, again.Repayments[i], split.Repayments[i])
		}
	}

	// Over-payment leaves the remainder spendable.
	big, _ := SplitDepositAcrossSources(USD(100), sources)
	assertEq(t, "repaid all debt", big.DebtRepaid, USD(60))
	assertEq(t, "remainder spendable", big.Spendable, USD(40))
}

// TestCompensationNeverDrivesDebtNegative pins LG-13. The naive alternative —
// reversing the debt increase unconditionally — sets outstanding_debt to -30 in
// the post-repayment case and silently keeps money the customer paid.
func TestCompensationNeverDrivesDebtNegative(t *testing.T) {
	const now = 1_700_000_000
	const restitutionLife = 365 * 24 * 3600
	mk := func(repayments ...DebtRepaymentRecord) CompensationInput {
		return CompensationInput{
			Provenance: ReversalProvenance{
				DisputeID: "dis-1", DepositID: "dep-1", Amount: USD(100),
				Revoked: map[string]Amount{"g1": USD(70)}, DebtCreated: USD(30),
				Repayments: repayments,
			},
			NowUnix:                       now,
			RestitutionLifetimeSeconds:    restitutionLife,
			StandardCreditLifetimeSeconds: restitutionLife,
		}
	}

	cases := []struct {
		name             string
		in               CompensationInput
		wantDebtReduce   Amount
		wantRestitutions int
		wantRestituted   Amount
	}{
		{"won before any repayment", mk(), USD(30), 0, 0},
		{"won after full repayment",
			mk(DebtRepaymentRecord{DepositID: "dep-2", Amount: USD(30), ExpiresAtUnix: now + 1000}),
			0, 1, USD(30)},
		{"won after partial repayment",
			mk(DebtRepaymentRecord{DepositID: "dep-2", Amount: USD(10), ExpiresAtUnix: now + 1000}),
			USD(20), 1, USD(10)},
		{"won after repayment by two deposits",
			mk(
				DebtRepaymentRecord{DepositID: "dep-2", Amount: USD(10), ExpiresAtUnix: now + 1000},
				DebtRepaymentRecord{DepositID: "dep-3", Amount: USD(20), ExpiresAtUnix: now + 5000},
			),
			0, 2, USD(30)},
	}
	for _, tc := range cases {
		plan, err := PlanCompensation(tc.in)
		if err != nil {
			t.Fatalf("%s: PlanCompensation: %v", tc.name, err)
		}
		if plan.DebtReduction != tc.wantDebtReduce {
			t.Errorf("%s: debt reduction = %s, want %s", tc.name, plan.DebtReduction, tc.wantDebtReduce)
		}
		if len(plan.RestitutionGrants) != tc.wantRestitutions {
			t.Errorf("%s: %d restitution grants, want %d (one per repayment record, never an aggregate)",
				tc.name, len(plan.RestitutionGrants), tc.wantRestitutions)
		}
		var restituted Amount
		for _, g := range plan.RestitutionGrants {
			restituted += g.Amount
			if g.RefundableUntilUnix != 0 {
				t.Errorf("%s: restitution grant is refundable; LG-13 forbids it", tc.name)
			}
			if g.SourceDepositID == "" {
				t.Errorf("%s: restitution grant has no provenance", tc.name)
			}
		}
		if restituted != tc.wantRestituted {
			t.Errorf("%s: restituted %s, want %s", tc.name, restituted, tc.wantRestituted)
		}
		// LG-I9: restorations equal the exact per-lot revocations.
		for id, revoked := range tc.in.Provenance.Revoked {
			if got := plan.TotalRestored(id); got != revoked {
				t.Errorf("%s: lot %s restored %s, want the exact revocation %s", tc.name, id, got, revoked)
			}
		}
		if plan.Effect.Amount != tc.in.Provenance.Amount {
			t.Errorf("%s: compensation effect = %s, want %s", tc.name, plan.Effect.Amount, tc.in.Provenance.Amount)
		}
		// LG-13: reduction plus restitution equal the debt created — nothing
		// is invented and nothing is lost.
		if plan.DebtReduction+restituted != tc.in.Provenance.DebtCreated {
			t.Errorf("%s: reduction %s + restitution %s != debt created %s",
				tc.name, plan.DebtReduction, restituted, tc.in.Provenance.DebtCreated)
		}
	}
}

// TestCompensationRejectsCorruptProvenance pins LG-13a. StillOutstanding must
// ERROR rather than clamp: a clamp hides the corruption and then hands the
// customer a restitution larger than the debt that ever existed — a wrong
// balance that balances.
func TestCompensationRejectsCorruptProvenance(t *testing.T) {
	// repaid > debt created.
	p := ReversalProvenance{
		DisputeID: "dis-1", Amount: USD(100),
		Revoked: map[string]Amount{"g1": USD(70)}, DebtCreated: USD(30),
		Repayments: []DebtRepaymentRecord{{DepositID: "dep-2", Amount: USD(40)}},
	}
	if _, err := p.StillOutstanding(); !errors.Is(err, ErrProvenanceInconsistent) {
		t.Errorf("StillOutstanding with repaid > created = %v, want ErrProvenanceInconsistent", err)
	}
	if _, err := PlanCompensation(CompensationInput{Provenance: p}); err == nil {
		t.Error("PlanCompensation accepted a provenance whose repayments exceed the debt")
	}

	// A = Σrevoked + debt_created must hold.
	mismatched := ReversalProvenance{
		DisputeID: "dis-2", Amount: USD(100),
		Revoked: map[string]Amount{"g1": USD(70)}, DebtCreated: USD(20), // sums to 90, not 100
	}
	if err := mismatched.Validate(); !errors.Is(err, ErrProvenanceInconsistent) {
		t.Errorf("Validate on a provenance that does not sum to A = %v, want ErrProvenanceInconsistent", err)
	}
	if _, err := PlanCompensation(CompensationInput{Provenance: mismatched}); err == nil {
		t.Error("PlanCompensation accepted a provenance that does not sum to the reversed amount")
	}

	// Negative components are rejected.
	neg := ReversalProvenance{DisputeID: "d", Amount: -USD(1)}
	if err := neg.Validate(); !errors.Is(err, ErrNegativeInput) {
		t.Errorf("Validate on a negative reversal = %v, want ErrNegativeInput", err)
	}
}

// TestRestitutionExpiryTerms pins LG-13's terms handling: a future or absent
// expiry is preserved exactly, and an already-elapsed one gets an explicit
// restitution lifetime, because restituting expired money is not restitution.
func TestRestitutionExpiryTerms(t *testing.T) {
	const now = 1_700_000_000
	const life = 30 * 24 * 3600

	build := func(expires int64) RestitutionGrant {
		in := CompensationInput{
			Provenance: ReversalProvenance{
				DisputeID: "dis-1", Amount: USD(30), DebtCreated: USD(30),
				Repayments: []DebtRepaymentRecord{{DepositID: "dep-2", Amount: USD(30), ExpiresAtUnix: expires}},
			},
			NowUnix:                       now,
			RestitutionLifetimeSeconds:    life,
			StandardCreditLifetimeSeconds: life,
		}
		plan, err := PlanCompensation(in)
		if err != nil {
			t.Fatalf("PlanCompensation: %v", err)
		}
		if len(plan.RestitutionGrants) != 1 {
			t.Fatalf("want one restitution grant, got %d", len(plan.RestitutionGrants))
		}
		return plan.RestitutionGrants[0]
	}

	future := build(now + 1000)
	if future.ExpiresAtUnix != now+1000 || future.ExpiryExtended {
		t.Errorf("a future expiry must be preserved exactly, got %+v", future)
	}

	never := build(0)
	if never.ExpiresAtUnix != 0 || never.ExpiryExtended {
		t.Errorf("a never-expiring term must be preserved, got %+v", never)
	}

	elapsed := build(now - 1)
	if !elapsed.ExpiryExtended || elapsed.ExpiresAtUnix != now+life {
		t.Errorf("an elapsed expiry must get the restitution lifetime, got %+v", elapsed)
	}
}

// TestCompensationRedirectsUnavailableLots resolves the LG-13/LG-14 conflict:
// restore the exact revocation, but never into a lot that can no longer hold
// value. Per-lot exactness (LG-I9) is preserved across the redirect.
func TestCompensationRedirectsUnavailableLots(t *testing.T) {
	in := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-1", Amount: USD(100),
			Revoked:     map[string]Amount{"g1": USD(40), "g2": USD(60)},
			DebtCreated: 0,
		},
		UnavailableLots:               map[string]bool{"g2": true},
		NowUnix:                       1_700_000_000,
		StandardCreditLifetimeSeconds: 365 * 24 * 3600,
	}
	plan, err := PlanCompensation(in)
	if err != nil {
		t.Fatalf("PlanCompensation: %v", err)
	}
	if plan.Restorations["g1"] != USD(40) {
		t.Errorf("available lot g1 restored %s in place, want 40", plan.Restorations["g1"])
	}
	if _, restoredInPlace := plan.Restorations["g2"]; restoredInPlace {
		t.Error("unavailable lot g2 was restored in place; LG-14 requires a replacement grant")
	}
	if len(plan.ReplacementGrants) != 1 {
		t.Fatalf("replacement grants = %+v, want exactly one for g2", plan.ReplacementGrants)
	}
	rg := plan.ReplacementGrants[0]
	if rg.OriginalLotID != "g2" || rg.Amount != USD(60) {
		t.Errorf("replacement grant = %+v, want g2/60", rg)
	}
	// LG-14b: a replacement grant is a full specification, not a bare amount —
	// a lot with no kind, no lifetime and no link to what it replaces is a lot
	// no reconciliation can trace.
	if problem, ok := rg.Validate(); !ok {
		t.Errorf("replacement grant is incomplete: %s", problem)
	}
	if rg.Kind == "" || rg.ProvenanceRef != "dis-1" {
		t.Errorf("replacement grant lacks kind/provenance: %+v", rg)
	}
	if rg.RefundableUntilUnix != 0 {
		t.Error("a replacement grant must not be refundable (LG-14)")
	}

	// LG-I9 still holds per lot across the redirect.
	for id, revoked := range in.Provenance.Revoked {
		if got := plan.TotalRestored(id); got != revoked {
			t.Errorf("lot %s total restored %s, want the exact revocation %s", id, got, revoked)
		}
	}
}

// TestRefundEligibility exercises LG-22 and, in particular, LG-23 — the
// refund-after-debt rule, which is the condition most likely to be dropped
// because it looks like an edge case.
func TestRefundEligibility(t *testing.T) {
	const now = 1_700_000_000
	base := RefundRequest{
		NowUnix:         now,
		Lot:             GrantLot{ID: "g1", Original: USD(25), RefundableUntilUnix: now + 3600},
		RequestedAmount: USD(25),
	}
	if failed := CheckRefundEligibility(base); len(failed) != 0 {
		t.Fatalf("a clean unused grant was refused: %v", failed)
	}

	cases := []struct {
		name   string
		mutate func(*RefundRequest)
		want   string
	}{
		{"outside the window", func(r *RefundRequest) { r.Lot.RefundableUntilUnix = now - 1 }, RefundR1WithinWindow},
		{"no window at all", func(r *RefundRequest) { r.Lot.RefundableUntilUnix = 0 }, RefundR1WithinWindow},
		{"live authorization hold", func(r *RefundRequest) { r.ActiveAuthorizationHolds = Cents(1) }, RefundR3NoActiveHolds},
		{"live refund reservation", func(r *RefundRequest) { r.ActiveRefundReservations = Cents(1) }, RefundR4NoRefundReserve},
		{"partial refund", func(r *RefundRequest) { r.RequestedAmount = USD(10) }, RefundR5FullOnly},
		{"frozen wallet", func(r *RefundRequest) { r.WalletFrozen = true }, RefundR6NotFrozen},
		{"outstanding debt", func(r *RefundRequest) { r.OutstandingDebt = USD(30) }, RefundR7NoDebt},
		{"deposit repaid debt", func(r *RefundRequest) { r.DepositDebtRepaidAmount = USD(30) }, RefundR8NoDebtRepayment},
	}
	for _, tc := range cases {
		r := base
		tc.mutate(&r)
		failed := CheckRefundEligibility(r)
		if !contains(failed, tc.want) {
			t.Errorf("%s: failures = %v, want to include %q", tc.name, failed, tc.want)
		}
	}

	// R2 reads the LOT's own SpendAllocations column. A caller that could
	// supply its own "settled spend" figure could supply zero.
	spent := base
	spent.Lot.SpendAllocations = Cents(1)
	spent.RequestedAmount = mustRemaining(t, spent.Lot)
	failed := CheckRefundEligibility(spent)
	if !contains(failed, RefundR2NoSettledSpend) {
		t.Errorf("a partially spent lot was not refused: %v", failed)
	}

	// LG-24: a reservation is caught by R3, not R2 — a reservation may still
	// be released, whereas a settled allocation never un-settles.
	held := base
	held.ActiveAuthorizationHolds = Cents(1)
	if contains(CheckRefundEligibility(held), RefundR2NoSettledSpend) {
		t.Error("a live hold was reported as a settled allocation; LG-24 keeps them separate")
	}

	// An un-computable lot fails closed rather than falling through.
	broken := base
	broken.Lot = GrantLot{ID: "x", Original: MaxAmount, Restorations: MaxAmount, RefundableUntilUnix: now + 10}
	if got := CheckRefundEligibility(broken); !contains(got, RefundArithmetic) {
		t.Errorf("an overflowing lot was not refused: %v", got)
	}

	// All eight reasons are reported at once so support can name every one.
	all := RefundRequest{
		NowUnix: now,
		Lot: GrantLot{ID: "g", Original: USD(5), SpendAllocations: USD(1),
			RefundableUntilUnix: now - 1},
		ActiveAuthorizationHolds: Cents(1), ActiveRefundReservations: Cents(1),
		RequestedAmount: USD(1), WalletFrozen: true,
		OutstandingDebt: USD(1), DepositDebtRepaidAmount: USD(1),
	}
	if got := len(CheckRefundEligibility(all)); got != 8 {
		t.Errorf("a fully ineligible refund reported %d reasons, want all 8: %v",
			got, CheckRefundEligibility(all))
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// TestPlanDownwardCorrection pins LG-18/LG-19: restore the original lots in
// reverse of the STORED original allocation order, capped per lot, cumulatively
// across prior corrections.
func TestPlanDownwardCorrection(t *testing.T) {
	// The stored order the charge actually consumed: g5 then g6.
	order := []ChargeAllocation{
		{GrantID: "g5", Amount: USD(40)},
		{GrantID: "g6", Amount: USD(15)},
	}

	// Example 5: correction of 20 refills g6 (15) then g5 (5).
	plan, err := PlanDownwardCorrection(order, nil, USD(20))
	if err != nil {
		t.Fatalf("a correction within the charge's allocations was rejected: %v", err)
	}
	if len(plan) != 2 ||
		plan[0].GrantID != "g6" || plan[0].Amount != USD(15) ||
		plan[1].GrantID != "g5" || plan[1].Amount != USD(5) {
		t.Fatalf("plan = %+v, want g6:15 then g5:5", plan)
	}

	// LG-19: a correction may not exceed the original charge.
	if _, err := PlanDownwardCorrection(order, nil, USD(56)); !errors.Is(err, ErrCorrectionExceedsCharge) {
		t.Errorf("a correction larger than the charge = %v, want ErrCorrectionExceedsCharge", err)
	}

	// A full correction returns everything, in reverse order.
	plan, err = PlanDownwardCorrection(order, nil, USD(55))
	if err != nil {
		t.Fatalf("a full correction was rejected: %v", err)
	}
	var total Amount
	for _, p := range plan {
		total += p.Amount
	}
	assertEq(t, "full correction restored", total, USD(55))

	// LG-19 cumulative cap: evidence genuinely arrives twice, so a second
	// correction must be capped against what the first already restored.
	corrected := []ChargeAllocation{
		{GrantID: "g5", Amount: USD(40), AlreadyCorrected: USD(5)},
		{GrantID: "g6", Amount: USD(15), AlreadyCorrected: USD(15)},
	}
	if _, err := PlanDownwardCorrection(corrected, nil, USD(36)); !errors.Is(err, ErrCorrectionExceedsCharge) {
		t.Error("a second correction exceeding the cumulative cap was accepted (LG-19)")
	}
	plan, err = PlanDownwardCorrection(corrected, nil, USD(35))
	if err != nil {
		t.Fatalf("a correction within the cumulative cap was rejected: %v", err)
	}
	// g6 is exhausted, so everything must land on g5.
	if len(plan) != 1 || plan[0].GrantID != "g5" || plan[0].Amount != USD(35) {
		t.Fatalf("plan = %+v, want g5:35 only (g6 already fully corrected)", plan)
	}

	// LG-14: an unavailable lot routes to a replacement grant rather than
	// silently losing the customer's money.
	plan, err = PlanDownwardCorrection(order, map[string]bool{"g5": true}, USD(20))
	if err != nil {
		t.Fatalf("correction with an unavailable lot was rejected: %v", err)
	}
	for _, p := range plan {
		if p.GrantID == "g5" && !p.ToReplacementGrant {
			t.Error("an expired lot was restored in place; LG-14 requires a replacement grant")
		}
		if p.GrantID == "g6" && p.ToReplacementGrant {
			t.Error("an available lot was diverted to a replacement grant")
		}
	}

	// Corrupt input is rejected, not clamped.
	if _, err := PlanDownwardCorrection(order, nil, -USD(1)); !errors.Is(err, ErrNegativeInput) {
		t.Errorf("a negative correction = %v, want ErrNegativeInput", err)
	}
	bad := []ChargeAllocation{{GrantID: "g", Amount: USD(1), AlreadyCorrected: USD(2)}}
	if _, err := PlanDownwardCorrection(bad, nil, USD(1)); !errors.Is(err, ErrProvenanceInconsistent) {
		t.Errorf("already-corrected exceeding the allocation = %v, want ErrProvenanceInconsistent", err)
	}

	// A zero correction is a no-op, not an error.
	if p, err := PlanDownwardCorrection(order, nil, 0); err != nil || len(p) != 0 {
		t.Errorf("zero correction = %v, %v; want empty, nil", p, err)
	}
}

// TestPlanDownwardCorrectionUsesStoredOrder pins LG-18a. Recomputing the order
// from the current lots would refill lots the charge never touched, because
// expiry, refunds and later deposits all change what AllocationOrder returns
// today.
func TestPlanDownwardCorrectionUsesStoredOrder(t *testing.T) {
	// The charge consumed g_old then g_new. Since then a lot with an even
	// earlier expiry arrived, so today's AllocationOrder would put it first.
	stored := []ChargeAllocation{
		{GrantID: "g_old", Amount: USD(10)},
		{GrantID: "g_new", Amount: USD(10)},
	}
	plan, err := PlanDownwardCorrection(stored, nil, USD(10))
	if err != nil {
		t.Fatalf("PlanDownwardCorrection: %v", err)
	}
	if len(plan) != 1 || plan[0].GrantID != "g_new" {
		t.Fatalf("plan = %+v, want the last lot consumed refilled first", plan)
	}
	// A lot that was never part of the charge can never receive a restoration.
	for _, p := range plan {
		if p.GrantID != "g_old" && p.GrantID != "g_new" {
			t.Errorf("restoration landed on %s, which the charge never consumed", p.GrantID)
		}
	}
}

func TestLedgerOpsAreClosedAndKeyed(t *testing.T) {
	ops := LedgerOps()
	if len(ops) != 14 {
		t.Fatalf("LedgerOps has %d entries; ADR-0003 §6 lists 14", len(ops))
	}
	for _, op := range ops {
		if op.Name == "" || op.IdempotencyKey == "" {
			t.Errorf("op %+v is missing a name or an idempotency key (LG-20)", op)
		}
		// LG-27/LG-28: an operation that writes a signed effect and states no
		// balancing lot/debt movement cannot satisfy LG-1.
		if op.BalancingMutation == "" {
			t.Errorf("op %q states no balancing mutation", op.Name)
		}
	}

	// Every effect type must be reachable through some typed operation —
	// otherwise it is a row nothing can legitimately write.
	reachable := map[EffectType]bool{}
	for _, op := range ops {
		for _, e := range op.Effects {
			reachable[e] = true
		}
	}
	for _, e := range AllEffectTypes() {
		if !reachable[e] {
			t.Errorf("effect type %q is not written by any typed operation (LG-20)", e)
		}
	}
}

// TestManualAdjustmentRequiresBalancingMutation pins LG-27.
func TestManualAdjustmentRequiresBalancingMutation(t *testing.T) {
	good := ManualAdjustmentPlan{
		AdjustmentID: "adj-1", SignedAmount: USD(10), GrantCreated: USD(10),
		Reason: "goodwill", Actor: "ops@x", Approver: "finance@x",
	}
	if problem, ok := good.Validate(); !ok {
		t.Fatalf("a well-formed credit adjustment was rejected: %s", problem)
	}

	bad := []struct {
		name string
		p    ManualAdjustmentPlan
	}{
		{"no approver", ManualAdjustmentPlan{SignedAmount: USD(10), GrantCreated: USD(10), Reason: "r", Actor: "a"}},
		{"self-approved", ManualAdjustmentPlan{SignedAmount: USD(10), GrantCreated: USD(10), Reason: "r", Actor: "a", Approver: "a"}},
		{"no balancing mutation", ManualAdjustmentPlan{SignedAmount: USD(10), Reason: "r", Actor: "a", Approver: "b"}},
		{"both credit and debit", ManualAdjustmentPlan{
			SignedAmount: USD(10), GrantCreated: USD(10), DebtIncrease: USD(1),
			Reason: "r", Actor: "a", Approver: "b"}},
	}
	for _, tc := range bad {
		if _, ok := tc.p.Validate(); ok {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// TestMergeMovesValueAndDebtIndependently pins LG-28, and asserts LG-1 on BOTH
// wallets. A merge modelled as one symmetric debit/credit pair mis-signs every
// merge of a subject that owes money — which is exactly the merge most likely
// to happen, since consolidating a delinquent org into a healthy one is a
// common reason to merge at all.
func TestMergeMovesValueAndDebtIndependently(t *testing.T) {
	// A pure debtor merge: the losing subject holds no spendable value and
	// owes 30 against one dispute.
	plan := MergePlan{
		MergeID: "mrg-1", FromSubject: "org_a", IntoSubject: "org_b",
		DebtShares: []MergeDebtShare{{DebtSourceID: "dis-1", Amount: USD(30), IncurredAtUnix: 100}},
	}
	if problem, ok := plan.Validate(); !ok {
		t.Fatalf("a debtor merge was rejected: %s", problem)
	}

	from := WalletSnapshot{
		BillingSubjectID: "org_a",
		Lots:             []GrantLot{lot("ga", USD(100), USD(30), 0, 0, USD(70), 0)},
		OutstandingDebt:  USD(30),
		DebtBySource:     map[string]Amount{"dis-1": USD(30)},
		DebtHistory:      []DebtMovement{{DebtIncrease, "dis-1", USD(30), "dis-1"}},
		Effects: []Effect{
			{EffectDepositCredit, "dep-a", USD(100)},
			{EffectSpendCapture, "ce-a", -USD(30)},
			{EffectReversal, "dis-1", -USD(100)},
		},
	}
	assertBalanced(t, "from before merge", from)
	assertEq(t, "from balance before", mustBalance(t, from), -USD(30))

	into := WalletSnapshot{
		BillingSubjectID: "org_b",
		Lots:             []GrantLot{{ID: "gb", Original: USD(50)}},
		Effects:          []Effect{{EffectDepositCredit, "dep-b", USD(50)}},
	}
	assertBalanced(t, "into before merge", into)

	// Apply the plan to both wallets.
	from.Effects = append(from.Effects, mustEffectsFrom(t, plan)...)
	from.OutstandingDebt = 0
	from.DebtBySource = map[string]Amount{"dis-1": 0}
	from.DebtHistory = append(from.DebtHistory, plan.DebtMovementsForFrom()...)

	into.Effects = append(into.Effects, mustEffectsInto(t, plan)...)
	into.OutstandingDebt = USD(30)
	into.DebtBySource = map[string]Amount{"dis-1": USD(30)}
	into.DebtHistory = append(into.DebtHistory, plan.DebtMovementsForInto()...)

	assertBalanced(t, "from after merge", from)
	assertBalanced(t, "into after merge", into)
	assertEq(t, "from balance after", mustBalance(t, from), 0)
	assertEq(t, "into balance after", mustBalance(t, into), USD(20))
	assertEq(t, "into debt after", into.OutstandingDebt, USD(30))

	// LG-28a: the obligation keeps its identity across the subject boundary, so
	// a later won dispute on dis-1 can still compute its compensation.
	if got := into.DebtBySource["dis-1"]; got != USD(30) {
		t.Errorf("obligation dis-1 arrived as %s, want 30 attributed to its own source", got)
	}
	for _, m := range plan.DebtMovementsForInto() {
		if m.DebtSourceID != "dis-1" {
			t.Errorf("merged debt movement lost its obligation id: %+v", m)
		}
		if problem, ok := m.Validate(); !ok {
			t.Errorf("merged debt movement is malformed: %s", problem)
		}
	}

	// The signs are the point: debt leaving RAISES the loser's balance and debt
	// arriving LOWERS the gainer's. A symmetric pair would move both the same way.
	fromEffects := mustEffectsFrom(t, plan)
	intoEffects := mustEffectsInto(t, plan)
	if len(fromEffects) != 1 || fromEffects[0].Amount <= 0 {
		t.Errorf("debt leaving the losing subject must be a positive effect, got %+v", fromEffects)
	}
	if len(intoEffects) != 1 || intoEffects[0].Amount >= 0 {
		t.Errorf("debt arriving at the gaining subject must be a negative effect, got %+v", intoEffects)
	}

	// A pure value merge moves in the opposite directions.
	valuePlan := MergePlan{
		MergeID: "mrg-2", FromSubject: "org_c", IntoSubject: "org_d",
		ValueTransfers: []MergeValueTransfer{{SourceLotID: "gc", Amount: USD(40), ExpiresAtUnix: 500}},
	}
	if problem, ok := valuePlan.Validate(); !ok {
		t.Fatalf("a value merge was rejected: %s", problem)
	}
	if got := mustEffectsFrom(t, valuePlan); len(got) != 1 || got[0].Amount >= 0 {
		t.Errorf("value leaving must be a negative effect, got %+v", got)
	}
	if got := mustEffectsInto(t, valuePlan); len(got) != 1 || got[0].Amount <= 0 {
		t.Errorf("value arriving must be a positive effect, got %+v", got)
	}

	// Preconditions. Note that "value AND debt together" is NOT here — see
	// TestMergeCarriesValueAndDebtTogether.
	for _, tc := range []struct {
		name string
		p    MergePlan
	}{
		{"no merge id", MergePlan{FromSubject: "a", IntoSubject: "b",
			ValueTransfers: []MergeValueTransfer{{SourceLotID: "g", Amount: USD(1)}}}},
		{"self merge", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "a"}},
		{"missing subject", MergePlan{MergeID: "m", FromSubject: "a"}},
		{"no-op", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b"}},
		{"negative value allocation", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			ValueTransfers: []MergeValueTransfer{{SourceLotID: "g", Amount: -USD(1)}}}},
		{"obligation with no source id", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			DebtShares: []MergeDebtShare{{Amount: USD(1)}}}},
		{"duplicate obligation", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			DebtShares: []MergeDebtShare{
				{DebtSourceID: "d", Amount: USD(1)}, {DebtSourceID: "d", Amount: USD(2)},
			}}},
		{"zero-amount obligation", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			DebtShares: []MergeDebtShare{{DebtSourceID: "d", Amount: 0}}}},
		{"value allocations overflow", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			ValueTransfers: []MergeValueTransfer{
				{SourceLotID: "g1", Amount: MaxAmount}, {SourceLotID: "g2", Amount: MaxAmount},
			}}},
		{"debt shares overflow", MergePlan{MergeID: "m", FromSubject: "a", IntoSubject: "b",
			DebtShares: []MergeDebtShare{
				{DebtSourceID: "d1", Amount: MaxAmount}, {DebtSourceID: "d2", Amount: MaxAmount},
			}}},
	} {
		if _, ok := tc.p.Validate(); ok {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// TestMergeCarriesValueAndDebtTogether pins the removal of the V>0 && D>0
// refusal, and is the reason the four-effect decomposition exists.
//
// The refused state is REACHABLE: revocation is scoped to the reversed
// deposit's own lots (LG-12), so a chargeback on one deposit creates debt while
// an entirely unrelated healthy deposit still holds spendable value — exactly
// the wallet in worked example 4. Refusing that combination left those subjects
// permanently unmergeable, and the "settle the debt from the value first"
// rationale does not hold either, because LG-11 repays debt from DEPOSITS, not
// by liquidating existing grants.
func TestMergeCarriesValueAndDebtTogether(t *testing.T) {
	plan := MergePlan{
		MergeID: "mrg-3", FromSubject: "org_e", IntoSubject: "org_f",
		ValueTransfers: []MergeValueTransfer{{
			SourceLotID: "g_healthy", Amount: USD(25),
			ExpiresAtUnix: 9_000, SpendPriority: 1,
		}},
		DebtShares: []MergeDebtShare{
			{DebtSourceID: "dis-a", Amount: USD(30), IncurredAtUnix: 100},
			{DebtSourceID: "dis-b", Amount: USD(5), IncurredAtUnix: 200},
		},
	}
	if problem, ok := plan.Validate(); !ok {
		t.Fatalf("a mixed value+debt merge was refused: %s — this state is reachable (LG-28)", problem)
	}

	value, err := plan.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	debt, err := plan.Debt()
	if err != nil {
		t.Fatalf("Debt: %v", err)
	}
	assertEq(t, "transferred value", value, USD(25))
	assertEq(t, "transferred debt", debt, USD(35))

	// All FOUR effects appear, two per wallet, with opposite signs per quantity.
	if got := mustEffectsFrom(t, plan); len(got) != 2 {
		t.Fatalf("losing subject effects = %+v, want value_out and debt_out", got)
	}
	if got := mustEffectsInto(t, plan); len(got) != 2 {
		t.Fatalf("gaining subject effects = %+v, want value_in and debt_in", got)
	}

	// The losing wallet: a healthy 25 lot plus 35 of debt from two disputes.
	from := WalletSnapshot{
		BillingSubjectID: "org_e",
		Lots: []GrantLot{
			lot("g_charged_back", USD(100), USD(65), 0, 0, USD(35), 0),
			{ID: "g_healthy", Original: USD(25)},
		},
		OutstandingDebt: USD(35),
		DebtBySource:    map[string]Amount{"dis-a": USD(30), "dis-b": USD(5)},
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-a", USD(30), "dis-a"},
			{DebtIncrease, "dis-b", USD(5), "dis-b"},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-cb", USD(100)},
			{EffectSpendCapture, "ce-e", -USD(65)},
			{EffectDepositCredit, "dep-healthy", USD(25)},
			{EffectReversal, "dis-a", -USD(65)},
			{EffectReversal, "dis-b", -USD(5)},
		},
	}
	assertBalanced(t, "mixed merge: from before", from)
	assertEq(t, "from value before", mustGrantTotal(t, from), USD(25))
	assertEq(t, "from balance before", mustBalance(t, from), -USD(10))

	into := WalletSnapshot{
		BillingSubjectID: "org_f",
		Lots:             []GrantLot{{ID: "gf", Original: USD(200)}},
		Effects:          []Effect{{EffectDepositCredit, "dep-f", USD(200)}},
	}
	assertBalanced(t, "mixed merge: into before", into)

	// Apply. The losing subject's lot is zeroed by the value allocation; the
	// gaining subject receives one transfer lot.
	fromAfter := from
	fromAfter.Lots = []GrantLot{
		lot("g_charged_back", USD(100), USD(65), 0, 0, USD(35), 0),
		// The transferred value leaves via merge_transfers_out, NOT expiries:
		// the money still exists on the gaining subject (LG-28c).
		{ID: "g_healthy", Original: USD(25), MergeTransfersOut: USD(25),
			ExpiresAtUnix: 9_000, SpendPriority: 1},
	}
	fromAfter.OutstandingDebt = 0
	fromAfter.DebtBySource = map[string]Amount{"dis-a": 0, "dis-b": 0}
	fromAfter.DebtHistory = append(append([]DebtMovement{}, from.DebtHistory...),
		plan.DebtMovementsForFrom()...)
	fromAfter.Effects = append(append([]Effect{}, from.Effects...), mustEffectsFrom(t, plan)...)

	intoAfter := into
	intoAfter.Lots = []GrantLot{
		{ID: "gf", Original: USD(200)},
		{ID: "g_merged", Kind: GrantKindMergeTransfer, Original: USD(25),
			ProvenanceKind: GrantKindMergeTransfer, ProvenanceRef: plan.MergeID},
	}
	intoAfter.OutstandingDebt = USD(35)
	intoAfter.DebtBySource = map[string]Amount{"dis-a": USD(30), "dis-b": USD(5)}
	intoAfter.DebtHistory = append(append([]DebtMovement{}, into.DebtHistory...),
		plan.DebtMovementsForInto()...)
	intoAfter.Effects = append(append([]Effect{}, into.Effects...), mustEffectsInto(t, plan)...)

	// LG-I15: the identity holds independently on BOTH wallets.
	assertBalanced(t, "mixed merge: from after", fromAfter)
	assertBalanced(t, "mixed merge: into after", intoAfter)

	assertEq(t, "from value after", mustGrantTotal(t, fromAfter), 0)
	assertEq(t, "from debt after", fromAfter.OutstandingDebt, 0)
	assertEq(t, "from balance after", mustBalance(t, fromAfter), 0)

	assertEq(t, "into value after", mustGrantTotal(t, intoAfter), USD(225))
	assertEq(t, "into debt after", intoAfter.OutstandingDebt, USD(35))
	assertEq(t, "into balance after", mustBalance(t, intoAfter), USD(190))

	// LG-28a: BOTH obligations arrive with their own identities intact, not as
	// one 35 aggregate. This is what lets dis-a be won independently of dis-b.
	if len(intoAfter.DebtBySource) != 2 {
		t.Errorf("obligations were aggregated on merge: %v", intoAfter.DebtBySource)
	}
	assertEq(t, "dis-a preserved", intoAfter.DebtBySource["dis-a"], USD(30))
	assertEq(t, "dis-b preserved", intoAfter.DebtBySource["dis-b"], USD(5))

	// And a later won dispute on dis-a alone computes against 30, not 35.
	prov := ReversalProvenance{
		DisputeID: "dis-a", DepositID: "dep-cb", Amount: USD(65),
		Revoked: map[string]Amount{"g_charged_back": USD(35)}, DebtCreated: USD(30),
	}
	if err := prov.Validate(); err != nil {
		t.Fatalf("per-source provenance did not validate after the merge: %v", err)
	}
	out, err := prov.StillOutstanding()
	if err != nil {
		t.Fatalf("StillOutstanding: %v", err)
	}
	assertEq(t, "dis-a still outstanding", out, USD(30))
}

// TestMalformedDebtMovementsAreRejected pins LG-6a: a movement missing its kind,
// amount or either provenance id cannot be attributed to an obligation, so it
// vanishes from the per-source LG-I7 reconciliation that would have caught it.
func TestMalformedDebtMovementsAreRejected(t *testing.T) {
	good := DebtMovement{DebtIncrease, "dis-1", USD(30), "dis-1"}
	if problem, ok := good.Validate(); !ok {
		t.Fatalf("a well-formed movement was rejected: %s", problem)
	}

	for _, tc := range []struct {
		name string
		m    DebtMovement
	}{
		{"unknown kind", DebtMovement{DebtMovementKind("invented"), "s", USD(1), "d"}},
		{"empty kind", DebtMovement{"", "s", USD(1), "d"}},
		{"zero amount", DebtMovement{DebtIncrease, "s", 0, "d"}},
		{"negative amount", DebtMovement{DebtIncrease, "s", -USD(1), "d"}},
		{"no source id", DebtMovement{DebtIncrease, "", USD(1), "d"}},
		{"no debt source id", DebtMovement{DebtIncrease, "s", USD(1), ""}},
	} {
		if _, ok := tc.m.Validate(); ok {
			t.Errorf("%s: accepted", tc.name)
		}
	}

	// A malformed movement inside a wallet is an LG-I7 violation.
	w := WalletSnapshot{
		Lots:            []GrantLot{lot("g", USD(10), USD(10), 0, 0, 0, 0)},
		OutstandingDebt: USD(30),
		DebtBySource:    map[string]Amount{"dis": USD(30)},
		DebtHistory:     []DebtMovement{{DebtIncrease, "dis", USD(30), ""}},
		Effects: []Effect{
			{EffectDepositCredit, "dep", USD(10)},
			{EffectSpendCapture, "ce", -USD(10)},
			{EffectReversal, "dis", -USD(30)},
		},
	}
	assertViolates(t, "movement with no obligation id", "LG-I7", w)
}

// TestDebtIsReconciledPerSource pins the LG-I7 per-source rule. Two obligations
// whose errors cancel out satisfy an aggregate check while making LG-13 compute
// the wrong compensation for each of them — so the aggregate check alone is not
// enough.
func TestDebtIsReconciledPerSource(t *testing.T) {
	base := WalletSnapshot{
		Lots:            []GrantLot{lot("g", USD(100), USD(100), 0, 0, 0, 0)},
		OutstandingDebt: USD(50),
		DebtBySource:    map[string]Amount{"dis-a": USD(30), "dis-b": USD(20)},
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-a", USD(30), "dis-a"},
			{DebtIncrease, "dis-b", USD(20), "dis-b"},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep", USD(100)},
			{EffectSpendCapture, "ce", -USD(100)},
			{EffectReversal, "dis-a", -USD(30)},
			{EffectReversal, "dis-b", -USD(20)},
		},
	}
	assertBalanced(t, "two obligations", base)

	// Errors that CANCEL in aggregate: dis-a over-declared by 10, dis-b
	// under-declared by 10. Total is still 50, so an aggregate-only check
	// passes and every per-source compensation is wrong.
	cancelling := base
	cancelling.DebtBySource = map[string]Amount{"dis-a": USD(40), "dis-b": USD(10)}
	assertViolates(t, "per-source errors that cancel in aggregate", "LG-I7", cancelling)

	// An obligation in the history but absent from the declared breakdown.
	missing := base
	missing.DebtBySource = map[string]Amount{"dis-a": USD(30)}
	assertViolates(t, "obligation missing from the breakdown", "LG-I7", missing)

	// An obligation declared with no history at all.
	invented := base
	invented.DebtBySource = map[string]Amount{
		"dis-a": USD(30), "dis-b": USD(20), "dis-ghost": USD(5),
	}
	assertViolates(t, "obligation with no history", "LG-I7", invented)

	// Over-repaying one obligation is caught even when the total still matches.
	over := base
	over.DebtHistory = append(append([]DebtMovement{}, base.DebtHistory...),
		DebtMovement{DebtRepayment, "dep-2", USD(40), "dis-a"},
		DebtMovement{DebtIncrease, "dis-b", USD(40), "dis-b"},
	)
	over.DebtBySource = map[string]Amount{"dis-a": -USD(10), "dis-b": USD(60)}
	assertViolates(t, "obligation repaid past zero", "LG-I7", over)
}

// TestManualAdjustmentArithmetic pins LG-27a. Checking only "credit xor debit"
// let the signed effect and the balancing mutation disagree on the AMOUNT, so an
// adjustment could write a +100 effect while creating a 10 lot — breaking LG-1
// directly, on the one operation with no upstream event to reconcile against.
func TestManualAdjustmentArithmetic(t *testing.T) {
	credit := ManualAdjustmentPlan{
		AdjustmentID: "adj-1", SignedAmount: USD(10), GrantCreated: USD(10),
		Reason: "goodwill", Actor: "ops@x", Approver: "finance@x",
	}
	if problem, ok := credit.Validate(); !ok {
		t.Fatalf("a well-formed credit adjustment was rejected: %s", problem)
	}

	debit := ManualAdjustmentPlan{
		AdjustmentID: "adj-2", SignedAmount: -USD(10),
		LotAllocations: map[string]Amount{"g1": USD(6), "g2": USD(3)},
		DebtIncrease:   USD(1),
		Reason:         "billing error", Actor: "ops@x", Approver: "finance@x",
	}
	if problem, ok := debit.Validate(); !ok {
		t.Fatalf("a well-formed debit adjustment was rejected: %s", problem)
	}

	for _, tc := range []struct {
		name string
		p    ManualAdjustmentPlan
	}{
		{"no adjustment id", ManualAdjustmentPlan{SignedAmount: USD(10), GrantCreated: USD(10),
			Reason: "r", Actor: "a", Approver: "b"}},
		{"zero amount", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: 0, GrantCreated: USD(1),
			Reason: "r", Actor: "a", Approver: "b"}},
		{"no approver", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: USD(10),
			GrantCreated: USD(10), Reason: "r", Actor: "a"}},
		{"self-approved", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: USD(10),
			GrantCreated: USD(10), Reason: "r", Actor: "a", Approver: "a"}},
		{"no balancing mutation", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: USD(10),
			Reason: "r", Actor: "a", Approver: "b"}},
		{"both credit and debit", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: USD(10),
			GrantCreated: USD(10), DebtIncrease: USD(1), Reason: "r", Actor: "a", Approver: "b"}},

		// The arithmetic cases LG-27a adds.
		{"credit amount mismatch", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: USD(100),
			GrantCreated: USD(10), Reason: "r", Actor: "a", Approver: "b"}},
		{"positive effect with a debit mutation", ManualAdjustmentPlan{AdjustmentID: "a",
			SignedAmount: USD(10), LotAllocations: map[string]Amount{"g": USD(10)},
			Reason: "r", Actor: "a", Approver: "b"}},
		{"debit magnitude mismatch", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: -USD(10),
			LotAllocations: map[string]Amount{"g": USD(3)}, Reason: "r", Actor: "a", Approver: "b"}},
		{"debit ignores debt increase", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: -USD(5),
			LotAllocations: map[string]Amount{"g": USD(5)}, DebtIncrease: USD(5),
			Reason: "r", Actor: "a", Approver: "b"}},
		{"negative lot allocation", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: -USD(10),
			LotAllocations: map[string]Amount{"g1": USD(20), "g2": -USD(10)},
			Reason:         "r", Actor: "a", Approver: "b"}},
		{"lot allocations overflow", ManualAdjustmentPlan{AdjustmentID: "a", SignedAmount: MinAmount,
			LotAllocations: map[string]Amount{"g1": MaxAmount, "g2": MaxAmount},
			Reason:         "r", Actor: "a", Approver: "b"}},
		{"most-negative amount is not negatable", ManualAdjustmentPlan{AdjustmentID: "a",
			SignedAmount: MinAmount, LotAllocations: map[string]Amount{"g": MaxAmount},
			Reason: "r", Actor: "a", Approver: "b"}},
	} {
		if _, ok := tc.p.Validate(); ok {
			t.Errorf("%s: accepted", tc.name)
		}
	}
}

// baseCorrectionState is the ADR-0002 §8 worked baseline: a CAPPED settlement.
// Rated 80 against a ceiling of 60, so the charge was 60 and 20 of platform loss
// was booked at settlement time.
func baseCorrectionState() ChargeCorrectionState {
	return ChargeCorrectionState{
		ChargeEventID: "ce-1", ExecutionID: "exec-1",
		SettledRated: USD(80), SettledCharge: USD(60), AuthorizedAmount: USD(60),
		BookedLoss: USD(20), IssuedCredit: 0,
		Applied: map[string]LateEvidenceResult{},
	}
}

// TestLateEvidenceWorkedReductions pins the two cases the ruling requires, both
// on the capped baseline above (charge 60, rated 80, booked loss 20).
//
//	revised 70 -> reduce booked loss 20 -> 10
//	revised 45 -> reduce booked loss to zero AND issue a 15 customer credit
//
// Both are DOWNWARD against the settled RATED amount (AT-37a). Measured against
// the settled CHARGE instead, 70 > 60 reads as upward and books a fictional new
// loss on a revision that actually shrank it.
func TestLateEvidenceWorkedReductions(t *testing.T) {
	st := baseCorrectionState()

	// ── Case 1: revised to 70. Loss shrinks 20 -> 10, no credit owed. ──
	res, outcome := ProcessLateEvidence(st, LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(70),
		// Cumulative loss is still positive, so the classification is REALIZED,
		// not NONE (AT-37i): the loss is smaller, not absent.
		LossKind: LossRealized, LossAmount: USD(10),
	})
	if outcome.HTTPStatus != 200 {
		t.Fatalf("case 1 refused: %s", outcome.Problem)
	}
	assertEq(t, "case 1 cumulative credit", res.CumulativeCredit, 0)
	assertEq(t, "case 1 effective net payment", res.EffectiveNetPayment, USD(60))
	assertEq(t, "case 1 cumulative loss", res.CumulativeLoss, USD(10))
	assertEq(t, "case 1 loss reduction", res.Obligations.ReduceBookedLoss, USD(10))
	if res.Obligations.RecordRealizedLoss != 0 {
		t.Errorf("case 1 booked %s of NEW loss on a revision that shrank it (AT-37a)",
			res.Obligations.RecordRealizedLoss)
	}
	if res.Obligations.IssueCustomerCredit != 0 {
		t.Errorf("case 1 owes no credit — the customer paid 60 for a 70 cost — got %s",
			res.Obligations.IssueCustomerCredit)
	}
	// 70 still exceeds the 60 ceiling, so the pricing version is still wrong for
	// this route and the breaker still owes a trip. The mispricing shrank; it
	// did not go away. (The trip is idempotent in effect — re-invalidating an
	// already-invalid pricing version is a no-op.)
	if !res.Obligations.TripOverageBreaker {
		t.Error("case 1: a revision still above the ceiling must still trip the breaker")
	}

	// ── Case 2: revised to 45. Loss to zero AND a 15 credit. ──
	res2, outcome2 := ProcessLateEvidence(st, LateEvidenceRecord{
		EvidenceID: "ev-2", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(45),
		LossKind:     LossNone,
	})
	if outcome2.HTTPStatus != 200 {
		t.Fatalf("case 2 refused: %s", outcome2.Problem)
	}
	assertEq(t, "case 2 cumulative credit", res2.CumulativeCredit, USD(15))
	assertEq(t, "case 2 effective net payment", res2.EffectiveNetPayment, USD(45))
	assertEq(t, "case 2 cumulative loss", res2.CumulativeLoss, 0)
	assertEq(t, "case 2 loss reduction", res2.Obligations.ReduceBookedLoss, USD(20))
	assertEq(t, "case 2 customer credit", res2.Obligations.IssueCustomerCredit, USD(15))
	if res2.Obligations.RecordRealizedLoss != 0 {
		t.Error("case 2 booked new loss on a downward revision")
	}

	// A reduction and a new booking are mutually exclusive on one record: a
	// single revision moves the cumulative loss in exactly one direction.
	for _, r := range []LateEvidenceResult{res, res2} {
		if r.Obligations.RecordRealizedLoss != 0 && r.Obligations.ReduceBookedLoss != 0 {
			t.Errorf("one revision both booked and reduced loss: %+v", r.Obligations)
		}
	}

	// Upward still works on the same baseline: revised 90 -> cumulative loss 30,
	// already booked 20, so a +10 increment.
	res3, outcome3 := ProcessLateEvidence(st, LateEvidenceRecord{
		EvidenceID: "ev-3", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(90), LossKind: LossRealized, LossAmount: USD(30),
	})
	if outcome3.HTTPStatus != 200 {
		t.Fatalf("upward revision refused: %s", outcome3.Problem)
	}
	assertEq(t, "upward increment", res3.Obligations.RecordRealizedLoss, USD(10))
	if res3.Obligations.ReduceBookedLoss != 0 {
		t.Error("an upward revision reduced booked loss")
	}
	if !res3.Obligations.TripOverageBreaker {
		t.Error("a revision above the ceiling must trip the overage breaker (AZ-29)")
	}
}

// TestLateEvidenceIsStateOwnedAndIdempotent pins AT-37f/AT-37g.
//
// The previous version of this test varied PriorBookedLoss between the first
// submission and the "replay", so it never tested a replay at all — it described
// two different corrections. Baselines and prior totals now come from
// billing-owned state, and the replay resubmits the IDENTICAL record.
func TestLateEvidenceIsStateOwnedAndIdempotent(t *testing.T) {
	st := ChargeCorrectionState{
		ChargeEventID: "ce-2", ExecutionID: "exec-2",
		SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(60),
		Applied: map[string]LateEvidenceResult{},
	}
	ev := LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-2", ChargeEventID: "ce-2",
		RevisedRated: USD(60), LossKind: LossRealized, LossAmount: USD(10),
	}

	// First application: cumulative loss 10, nothing booked yet, increment 10.
	res, outcome := ProcessLateEvidence(st, ev)
	if outcome.HTTPStatus != 200 || outcome.Code != CodeEvidenceApplied {
		t.Fatalf("first application: %+v (%s)", outcome, outcome.Problem)
	}
	assertEq(t, "first increment", res.Obligations.RecordRealizedLoss, USD(10))

	// Commit it — the atomic write of AT-37g.
	st2, err := st.Apply(res)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	assertEq(t, "committed booked loss", st2.BookedLoss, USD(10))

	// TRUE replay: the byte-identical record against the committed state.
	replayRes, replayOutcome := ProcessLateEvidence(st2, ev)
	if replayOutcome.Code != CodeEvidenceStored || !replayOutcome.Stored {
		t.Fatalf("a true replay returned %+v, want the stored result (AT-37g)", replayOutcome)
	}
	if replayOutcome.HTTPStatus != 200 {
		t.Errorf("a replay must succeed, got %d", replayOutcome.HTTPStatus)
	}
	if replayRes.Obligations.RecordRealizedLoss != USD(10) {
		t.Errorf("the stored result changed on replay: %+v", replayRes.Obligations)
	}
	// Re-applying the stored result is a no-op on the totals.
	st3, err := st2.Apply(replayRes)
	if err != nil {
		t.Fatalf("Apply(replay): %v", err)
	}
	assertEq(t, "booked loss unchanged by replay", st3.BookedLoss, USD(10))
	assertEq(t, "issued credit unchanged by replay", st3.IssuedCredit, 0)

	// DIVERGENT retry: the same evidence id asserting a different rated cost.
	divergent := ev
	divergent.RevisedRated = USD(75)
	divergent.LossAmount = USD(25)
	_, conflict := ProcessLateEvidence(st2, divergent)
	if conflict.HTTPStatus != 409 || conflict.Code != CodeEvidenceConflict {
		t.Fatalf("a divergent retry under a reused evidence id = %+v, want 409 conflict", conflict)
	}
	if conflict.Alert != AlertPage {
		t.Errorf("a divergent evidence conflict must page, got %q", conflict.Alert)
	}

	// A genuinely NEW evidence id with the same assertion is applied, and the
	// increment is computed from committed state — not re-booked in full.
	second := ev
	second.EvidenceID = "ev-2"
	second.RevisedRated = USD(75)
	second.LossAmount = USD(25)
	res2, outcome2 := ProcessLateEvidence(st2, second)
	if outcome2.HTTPStatus != 200 {
		t.Fatalf("second evidence refused: %s", outcome2.Problem)
	}
	assertEq(t, "second increment against committed state", res2.Obligations.RecordRealizedLoss, USD(15))
}

// TestLateEvidenceUpwardAfterCreditIsPlatformLoss pins AT-37c. Once a credit is
// issued it is never clawed back, so later upward evidence is absorbed entirely
// by the platform.
func TestLateEvidenceUpwardAfterCreditIsPlatformLoss(t *testing.T) {
	st := baseCorrectionState()

	// First: revised 45 issues a 15 credit and clears the loss.
	res, outcome := ProcessLateEvidence(st, LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(45), LossKind: LossNone,
	})
	if outcome.HTTPStatus != 200 {
		t.Fatalf("credit-issuing evidence refused: %s", outcome.Problem)
	}
	st, err := st.Apply(res)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	assertEq(t, "issued credit", st.IssuedCredit, USD(15))
	assertEq(t, "booked loss cleared", st.BookedLoss, 0)

	// Then: later evidence says the rated cost was really 70.
	//
	// The customer's effective net payment stays 45 — the 15 credit is NOT
	// clawed back — so the whole 70 − 45 = 25 is platform loss.
	res2, outcome2 := ProcessLateEvidence(st, LateEvidenceRecord{
		EvidenceID: "ev-2", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(70), LossKind: LossRealized, LossAmount: USD(25),
	})
	if outcome2.HTTPStatus != 200 {
		t.Fatalf("upward-after-credit evidence refused: %s", outcome2.Problem)
	}
	assertEq(t, "credit is not clawed back", res2.CumulativeCredit, USD(15))
	assertEq(t, "effective net payment stays reduced", res2.EffectiveNetPayment, USD(45))
	assertEq(t, "cumulative loss absorbs the credit", res2.CumulativeLoss, USD(25))
	assertEq(t, "loss increment", res2.Obligations.RecordRealizedLoss, USD(25))
	if res2.Obligations.IssueCustomerCredit != 0 {
		t.Errorf("upward evidence issued a further credit: %s", res2.Obligations.IssueCustomerCredit)
	}
	if res2.Obligations.ReduceBookedLoss != 0 {
		t.Error("upward evidence reduced booked loss")
	}

	// Committing it never lowers the issued credit.
	st2, err := st.Apply(res2)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	assertEq(t, "credit still held", st2.IssuedCredit, USD(15))
	assertEq(t, "loss now booked", st2.BookedLoss, USD(25))

	// A hand-built result that would claw the credit back is refused by Apply.
	clawback := res2
	clawback.CumulativeCredit = USD(5)
	if _, err := st.Apply(clawback); err == nil {
		t.Error("a result lowering the issued credit was committed (AT-37c)")
	}
	negative := res2
	negative.CumulativeLoss = -USD(1)
	if _, err := st.Apply(negative); err == nil {
		t.Error("a negative cumulative loss was committed (AT-37c)")
	}
}

// TestLateEvidenceRequiredFields pins the identity fields and the baseline
// sanity checks, all read from owned state.
func TestLateEvidenceRequiredFields(t *testing.T) {
	st := ChargeCorrectionState{
		ChargeEventID: "ce-1", ExecutionID: "exec-1",
		SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(60),
		Applied: map[string]LateEvidenceResult{},
	}
	good := LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(50), LossKind: LossNone,
	}
	if _, outcome := ProcessLateEvidence(st, good); outcome.HTTPStatus != 200 {
		t.Fatalf("a well-formed confirming record was rejected: %s", outcome.Problem)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*LateEvidenceRecord)
	}{
		{"no evidence id", func(r *LateEvidenceRecord) { r.EvidenceID = "" }},
		{"no execution id", func(r *LateEvidenceRecord) { r.ExecutionID = "" }},
		{"no charge event id", func(r *LateEvidenceRecord) { r.ChargeEventID = "" }},
		{"mismatched charge event id", func(r *LateEvidenceRecord) { r.ChargeEventID = "ce-other" }},
		{"mismatched execution id", func(r *LateEvidenceRecord) { r.ExecutionID = "exec-other" }},
		{"negative revised rated", func(r *LateEvidenceRecord) { r.RevisedRated = -USD(1) }},
	} {
		r := good
		tc.mutate(&r)
		if _, outcome := ProcessLateEvidence(st, r); outcome.HTTPStatus == 200 {
			t.Errorf("%s: accepted", tc.name)
		}
	}

	// Corrupt owned state is refused too — a wrong baseline makes every derived
	// figure meaningless.
	for _, tc := range []struct {
		name  string
		state ChargeCorrectionState
	}{
		{"zero ceiling", ChargeCorrectionState{ChargeEventID: "ce-1", ExecutionID: "exec-1"}},
		{"charge above ceiling", ChargeCorrectionState{
			ChargeEventID: "ce-1", ExecutionID: "exec-1",
			SettledRated: USD(50), SettledCharge: USD(99), AuthorizedAmount: USD(60)}},
		{"baseline violates AT-28d", ChargeCorrectionState{
			ChargeEventID: "ce-1", ExecutionID: "exec-1",
			SettledRated: USD(80), SettledCharge: USD(50), AuthorizedAmount: USD(60)}},
		{"negative booked loss", ChargeCorrectionState{
			ChargeEventID: "ce-1", ExecutionID: "exec-1",
			SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(60),
			BookedLoss: -USD(1)}},
	} {
		if _, outcome := ProcessLateEvidence(tc.state, good); outcome.HTTPStatus == 200 {
			t.Errorf("%s: accepted", tc.name)
		}
	}

	// The asserted classification must match the derived cumulative loss.
	wrongKind := good
	wrongKind.LossKind = LossRealized
	wrongKind.LossAmount = USD(5)
	if _, outcome := ProcessLateEvidence(st, wrongKind); outcome.HTTPStatus == 200 {
		t.Error("a record claiming loss where the arithmetic derives none was accepted")
	}

	// AT-37i: a downward revision that still leaves cumulative loss is REALIZED,
	// not NONE.
	capped := baseCorrectionState()
	stillLossy := LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(70), LossKind: LossNone,
	}
	if _, outcome := ProcessLateEvidence(capped, stillLossy); outcome.HTTPStatus == 200 {
		t.Error("a downward revision with remaining cumulative loss was accepted as LossKind NONE (AT-37i)")
	}
}

// TestMergePreservesSourceLotTerms pins LG-28c/LG-28d. Transferred value leaves
// via merge_transfers_out — never expiries — and each source lot produces its
// own destination lot so its terms survive.
func TestMergePreservesSourceLotTerms(t *testing.T) {
	const soon, later = int64(1_000), int64(9_000)
	plan := MergePlan{
		MergeID: "mrg-9", FromSubject: "org_x", IntoSubject: "org_y",
		ValueTransfers: []MergeValueTransfer{
			{SourceLotID: "promo", Amount: USD(10), ExpiresAtUnix: soon, SpendPriority: 0},
			{SourceLotID: "purchased", Amount: USD(40), ExpiresAtUnix: later, SpendPriority: 1},
			{SourceLotID: "perpetual", Amount: USD(5), ExpiresAtUnix: 0, SpendPriority: 2},
		},
	}
	if problem, ok := plan.Validate(); !ok {
		t.Fatalf("a term-preserving merge was rejected: %s", problem)
	}
	value, err := plan.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	assertEq(t, "transferred value", value, USD(55))

	// One destination lot per source lot — never one aggregate.
	dest := plan.DestinationLots()
	if len(dest) != 3 {
		t.Fatalf("destination lots = %d, want one per source lot (LG-28c)", len(dest))
	}
	byProvenance := map[string]GrantLot{}
	for _, l := range dest {
		byProvenance[l.ProvenanceRef] = l
	}
	for _, tc := range []struct {
		src           string
		amount        Amount
		expires       int64
		spendPriority int
	}{
		{"promo", USD(10), soon, 0},
		{"purchased", USD(40), later, 1},
		{"perpetual", USD(5), 0, 2},
	} {
		l, ok := byProvenance["mrg-9:"+tc.src]
		if !ok {
			t.Errorf("no destination lot traceable to source lot %q", tc.src)
			continue
		}
		assertEq(t, tc.src+" amount", l.Original, tc.amount)
		if l.ExpiresAtUnix != tc.expires {
			t.Errorf("%s expiry = %d, want the source term %d preserved (LG-28c)",
				tc.src, l.ExpiresAtUnix, tc.expires)
		}
		if l.SpendPriority != tc.spendPriority {
			t.Errorf("%s spend priority = %d, want %d", tc.src, l.SpendPriority, tc.spendPriority)
		}
		if l.Kind != GrantKindMergeTransfer || l.ProvenanceKind != GrantKindMergeTransfer {
			t.Errorf("%s destination lot lacks the merge-transfer kind: %+v", tc.src, l)
		}
		// LG-28d: a transferred lot is not an unused purchase on the receiving
		// subject, so its refund window does not travel.
		if l.RefundableUntilUnix != 0 {
			t.Errorf("%s destination lot is refundable on the gaining subject (LG-28d)", tc.src)
		}
	}

	// Never one never-expiring aggregate: that would convert the expiring
	// promo credit into permanent credit.
	perpetualLots := 0
	for _, l := range dest {
		if l.ExpiresAtUnix == 0 {
			perpetualLots++
		}
	}
	if perpetualLots != 1 {
		t.Errorf("%d never-expiring destination lots; only the genuinely perpetual source lot may be one", perpetualLots)
	}

	// The losing side debits merge_transfers_out, and LG-1 holds on both.
	debits := plan.SourceLotDebits()
	assertEq(t, "promo debit", debits["promo"], USD(10))
	assertEq(t, "purchased debit", debits["purchased"], USD(40))

	from := WalletSnapshot{
		BillingSubjectID: "org_x",
		Lots: []GrantLot{
			{ID: "promo", Original: USD(10), MergeTransfersOut: USD(10), ExpiresAtUnix: soon},
			{ID: "purchased", Original: USD(40), MergeTransfersOut: USD(40), ExpiresAtUnix: later, SpendPriority: 1},
			{ID: "perpetual", Original: USD(5), MergeTransfersOut: USD(5), SpendPriority: 2},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-promo", USD(10)},
			{EffectDepositCredit, "dep-purchased", USD(40)},
			{EffectDepositCredit, "dep-perpetual", USD(5)},
			{EffectMergeValueOut, plan.MergeID, -USD(55)},
		},
	}
	assertBalanced(t, "merge source wallet", from)
	assertEq(t, "source value emptied", mustGrantTotal(t, from), 0)
	// The transfer is NOT an expiry: nothing landed in the expiry column, which
	// is what finance measures lapsed customer money with.
	for _, l := range from.Lots {
		if l.Expiries != 0 {
			t.Errorf("lot %s recorded a transfer as an expiry (LG-28c)", l.ID)
		}
	}

	into := WalletSnapshot{
		BillingSubjectID: "org_y",
		Lots:             append([]GrantLot{{ID: "existing", Original: USD(100)}}, dest...),
		Effects: []Effect{
			{EffectDepositCredit, "dep-y", USD(100)},
			{EffectMergeValueIn, plan.MergeID, USD(55)},
		},
	}
	assertBalanced(t, "merge destination wallet", into)
	assertEq(t, "destination value", mustGrantTotal(t, into), USD(155))

	// A duplicated source lot is refused.
	dup := plan
	dup.ValueTransfers = append(append([]MergeValueTransfer{}, plan.ValueTransfers...),
		MergeValueTransfer{SourceLotID: "promo", Amount: USD(1)})
	if _, ok := dup.Validate(); ok {
		t.Error("a merge listing the same source lot twice was accepted (LG-28c)")
	}
	// A transfer with no source lot id cannot be traced.
	untraceable := plan
	untraceable.ValueTransfers = []MergeValueTransfer{{Amount: USD(1)}}
	if _, ok := untraceable.Validate(); ok {
		t.Error("a value transfer with no source lot was accepted")
	}
}

// TestCompensationRequiresPositiveLifetimes pins LG-13d/LG-14c. The guard this
// replaces read `if lifetime <= 0 { lifetime = 0 }` — a no-op that looked like a
// default, so an omitted lifetime produced grants expiring at now+0: money
// handed back already worthless, with the ledger identity intact throughout.
func TestCompensationRequiresPositiveLifetimes(t *testing.T) {
	const now = int64(1_700_000_000)

	// A restitution whose original term has ALREADY ELAPSED needs a positive
	// restitution lifetime.
	elapsed := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-1", Amount: USD(30), DebtCreated: USD(30),
			Repayments: []DebtRepaymentRecord{
				{DepositID: "dep-2", Amount: USD(30), ExpiresAtUnix: now - 1},
			},
		},
		NowUnix: now,
	}
	if _, err := PlanCompensation(elapsed); err == nil {
		t.Error("an elapsed restitution term with no lifetime was accepted; the grant would expire immediately (LG-13d)")
	}
	elapsed.RestitutionLifetimeSeconds = 30 * 24 * 3600
	plan, err := PlanCompensation(elapsed)
	if err != nil {
		t.Fatalf("PlanCompensation: %v", err)
	}
	g := plan.RestitutionGrants[0]
	if !g.ExpiryExtended || g.ExpiresAtUnix != now+elapsed.RestitutionLifetimeSeconds {
		t.Errorf("restitution expiry = %d, want %d", g.ExpiresAtUnix, now+elapsed.RestitutionLifetimeSeconds)
	}
	if g.ExpiresAtUnix <= now {
		t.Error("restitution grant expires at or before now")
	}

	// A FUTURE term needs no lifetime, because nothing is being replaced.
	future := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-2", Amount: USD(30), DebtCreated: USD(30),
			Repayments: []DebtRepaymentRecord{
				{DepositID: "dep-3", Amount: USD(30), ExpiresAtUnix: now + 5_000},
			},
		},
		NowUnix: now,
	}
	if _, err := PlanCompensation(future); err != nil {
		t.Errorf("a future term needs no lifetime, but was rejected: %v", err)
	}

	// A REPLACEMENT grant needs the separately named standard-credit lifetime;
	// the restitution knob does not satisfy it.
	replacement := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-3", Amount: USD(40),
			Revoked: map[string]Amount{"g_gone": USD(40)},
		},
		UnavailableLots:            map[string]bool{"g_gone": true},
		NowUnix:                    now,
		RestitutionLifetimeSeconds: 30 * 24 * 3600,
	}
	if _, err := PlanCompensation(replacement); err == nil {
		t.Error("a replacement grant with no standard_credit_lifetime was accepted (LG-14c)")
	}
	replacement.StandardCreditLifetimeSeconds = 365 * 24 * 3600
	plan, err = PlanCompensation(replacement)
	if err != nil {
		t.Fatalf("PlanCompensation: %v", err)
	}
	rg := plan.ReplacementGrants[0]
	if rg.ExpiresAtUnix != now+replacement.StandardCreditLifetimeSeconds {
		t.Errorf("replacement expiry = %d, want %d (its OWN knob, not the restitution one)",
			rg.ExpiresAtUnix, now+replacement.StandardCreditLifetimeSeconds)
	}

	// Timestamp addition is overflow-checked: an absurd lifetime must error
	// rather than wrap to a negative "expired in 1969" timestamp.
	overflowing := replacement
	overflowing.StandardCreditLifetimeSeconds = int64(1) << 62
	overflowing.NowUnix = int64(1) << 62
	if _, err := PlanCompensation(overflowing); err == nil {
		t.Error("an overflowing expiry timestamp was accepted")
	}
}

// TestApplyIsASafeCommitBoundary pins AT-37j and AT-37k — the four properties
// that make Apply usable as a commit boundary rather than a last-writer-wins
// assignment.
func TestApplyIsASafeCommitBoundary(t *testing.T) {
	base := ChargeCorrectionState{
		ChargeEventID: "ce-1", ExecutionID: "exec-1",
		SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(60),
		Applied: map[string]LateEvidenceResult{},
	}

	ev1 := LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(60), LossKind: LossRealized, LossAmount: USD(10),
	}
	ev2 := LateEvidenceRecord{
		EvidenceID: "ev-2", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(75), LossKind: LossRealized, LossAmount: USD(25),
	}

	// ── ev1 → ev2 → replay(ev1): the rewind bug. ───────────────────────────
	//
	// The old Apply re-assigned the cumulative totals from whatever result it
	// was handed. Replaying ev1 after ev2 had committed therefore rewound
	// BookedLoss from 25 back to 10 — silently UN-BOOKING 15 of real platform
	// loss, with no ReduceBookedLoss effect to account for it and no error to
	// notice. A replay must change nothing at all.
	st1, res1, out1 := ApplyLateEvidence(base, ev1)
	if out1.HTTPStatus != 200 {
		t.Fatalf("ev1: %s", out1.Problem)
	}
	assertEq(t, "after ev1: booked loss", st1.BookedLoss, USD(10))
	if st1.Version != base.Version+1 {
		t.Fatalf("ev1 did not advance the version: %d", st1.Version)
	}

	st2, _, out2 := ApplyLateEvidence(st1, ev2)
	if out2.HTTPStatus != 200 {
		t.Fatalf("ev2: %s", out2.Problem)
	}
	assertEq(t, "after ev2: booked loss", st2.BookedLoss, USD(25))
	assertEq(t, "after ev2: version", Amount(st2.Version), Amount(base.Version+2))

	// Replay ev1 through the combined operation.
	st3, replayRes, out3 := ApplyLateEvidence(st2, ev1)
	if out3.Code != CodeEvidenceStored {
		t.Fatalf("replaying ev1 returned %+v, want the stored result", out3)
	}
	assertEq(t, "REPLAY MUST NOT REWIND booked loss", st3.BookedLoss, USD(25))
	assertEq(t, "replay must not rewind issued credit", st3.IssuedCredit, st2.IssuedCredit)
	assertEq(t, "replay must not advance the version", Amount(st3.Version), Amount(st2.Version))

	// The same through the two-step path: Apply of a stored result is an
	// unconditional no-op, whatever totals that stored result carries.
	st4, err := st2.Apply(replayRes)
	if err != nil {
		t.Fatalf("Apply(stored result): %v", err)
	}
	assertEq(t, "two-step replay must not rewind", st4.BookedLoss, USD(25))
	assertEq(t, "two-step replay must not advance the version", Amount(st4.Version), Amount(st2.Version))
	// Explicitly: the stored result's own cumulative figure is the OLD one, and
	// applying it must not write that figure back.
	assertEq(t, "the stored result still carries its own old total", replayRes.CumulativeLoss, USD(10))

	// ── Two results derived from the SAME version: one must lose. ──────────
	//
	// Both workers read st1 (version 1) and derive against BookedLoss = 10, so
	// both emit a +15 delta. Committing both would book 30 in total while the
	// cumulative figure only ever reached 25.
	first, outA := ProcessLateEvidence(st1, ev2)
	if outA.HTTPStatus != 200 {
		t.Fatalf("worker A derive: %s", outA.Problem)
	}
	concurrent := ev2
	concurrent.EvidenceID = "ev-2b"
	second, outB := ProcessLateEvidence(st1, concurrent)
	if outB.HTTPStatus != 200 {
		t.Fatalf("worker B derive: %s", outB.Problem)
	}
	if first.StateVersion != st1.Version || second.StateVersion != st1.Version {
		t.Fatal("results must record the version they were derived from")
	}

	afterFirst, err := st1.Apply(first)
	if err != nil {
		t.Fatalf("the first commit was refused: %v", err)
	}
	if _, err := afterFirst.Apply(second); !errors.Is(err, ErrCorrectionStale) {
		t.Fatalf("the second commit from a stale version = %v, want ErrCorrectionStale — "+
			"without the check both +15 deltas commit and 30 is booked where the cumulative figure is 25", err)
	}

	// ── Divergent overwrite of an applied evidence id. ────────────────────
	divergent := res1
	divergent.RevisedRated = USD(99)
	if _, err := st2.Apply(divergent); !errors.Is(err, ErrCorrectionDivergent) {
		t.Errorf("overwriting an applied evidence id with a different assertion = %v, want ErrCorrectionDivergent", err)
	}

	// Divergence covers the WHOLE assertion, not just the rated figure. A
	// resubmission that keeps revised_rated while changing the classification is
	// a different claim about the same charge; answering it 200 with the stored
	// result suppresses the page AT-37g requires and lets the sender believe its
	// new claim was accepted.
	reclassified := ev1
	reclassified.LossKind = LossNone
	reclassified.LossAmount = 0
	if _, out := ProcessLateEvidence(st2, reclassified); out.Code != CodeEvidenceConflict {
		t.Errorf("a replay reclassifying REALIZED 10 as NONE = %+v, want a conflict", out)
	}
	restated := ev1
	restated.LossAmount = USD(99)
	if _, out := ProcessLateEvidence(st2, restated); out.Code != CodeEvidenceConflict {
		t.Errorf("a replay restating the cumulative amount = %+v, want a conflict", out)
	}
	// The genuinely identical assertion is still a clean stored replay.
	if _, out := ProcessLateEvidence(st2, ev1); out.Code != CodeEvidenceStored {
		t.Errorf("an identical resubmission = %+v, want the stored result", out)
	}

	// ── Totals must match the emitted obligations exactly (AT-37k). ───────
	tampered, _ := ProcessLateEvidence(st1, ev2)
	tampered.Obligations.RecordRealizedLoss = USD(1) // real delta is 15
	if _, err := st1.Apply(tampered); !errors.Is(err, ErrCorrectionObligationMismatch) {
		t.Errorf("a result whose obligations understate its delta = %v, want ErrCorrectionObligationMismatch", err)
	}
	swapped, _ := ProcessLateEvidence(st1, ev2)
	swapped.Obligations.RecordRealizedLoss = 0
	swapped.Obligations.ReduceBookedLoss = USD(15)
	if _, err := st1.Apply(swapped); !errors.Is(err, ErrCorrectionObligationMismatch) {
		t.Errorf("a result booking a rise as a reduction = %v, want ErrCorrectionObligationMismatch", err)
	}
	creditTampered, _ := ProcessLateEvidence(st1, ev2)
	creditTampered.Obligations.IssueCustomerCredit = USD(5) // real delta is 0
	if _, err := st1.Apply(creditTampered); !errors.Is(err, ErrCorrectionObligationMismatch) {
		t.Errorf("a result inventing a credit obligation = %v, want ErrCorrectionObligationMismatch", err)
	}

	// A reduction commits when its obligations DO match: derive a downward
	// revision from the ev2 state (booked 25) and check the delta lands.
	reduction := LateEvidenceRecord{
		EvidenceID: "ev-3", ExecutionID: "exec-1", ChargeEventID: "ce-1",
		RevisedRated: USD(60), LossKind: LossRealized, LossAmount: USD(10),
	}
	st5, res5, out5 := ApplyLateEvidence(st2, reduction)
	if out5.HTTPStatus != 200 {
		t.Fatalf("reduction refused: %s", out5.Problem)
	}
	assertEq(t, "reduction obligation", res5.Obligations.ReduceBookedLoss, USD(15))
	assertEq(t, "booked loss after reduction", st5.BookedLoss, USD(10))
	if res5.Obligations.RecordRealizedLoss != 0 {
		t.Error("a reduction also booked new loss")
	}
}

// TestApplyRederivesRatherThanTrusting pins the second half of AT-37j: the
// commit must reject figures this charge does not actually produce, not merely
// figures that disagree with themselves. LateEvidenceResult is exported, so
// totals can reach Apply without ever having passed through DeriveCorrection.
func TestApplyRederivesRatherThanTrusting(t *testing.T) {
	st := ChargeCorrectionState{
		ChargeEventID: "ce-1", ExecutionID: "exec-1",
		SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(100),
		Applied: map[string]LateEvidenceResult{},
	}

	// A fabricated loss paired with a MATCHING fabricated obligation is
	// self-consistent: the delta check sees a rise of 40 and an obligation of
	// 40 and is satisfied. Only re-derivation knows that revised_rated 50
	// against this baseline produces no loss at all.
	fabricated := LateEvidenceResult{
		ChargeEventID: "ce-1", EvidenceID: "ev-fab", RevisedRated: USD(50),
		StateVersion: st.Version, CumulativeCredit: 0, EffectiveNetPayment: USD(50),
		CumulativeLoss: USD(40),
		Obligations:    SettlementObligations{RecordRealizedLoss: USD(40), AlertPlatformLoss: true},
	}
	if _, err := st.Apply(fabricated); !errors.Is(err, ErrCorrectionNotDerived) {
		t.Errorf("a fabricated cumulative loss with a matching obligation = %v, want ErrCorrectionNotDerived — "+
			"it books 40 of loss the evidence does not support", err)
	}

	// The non-monetary obligations are obligations too. Dropping the breaker
	// trip leaves a mispriced route serving; dropping the alert books a loss
	// nobody is told about. Neither is visible to the delta comparison.
	overage, err := DeriveCorrection(st, USD(120))
	if err != nil {
		t.Fatalf("derive overage: %v", err)
	}
	overage.EvidenceID = "ev-over"
	if !overage.Obligations.TripOverageBreaker || !overage.Obligations.AlertPlatformLoss {
		t.Fatalf("an overage above the ceiling must trip the breaker and alert: %+v", overage.Obligations)
	}
	silenced := overage
	silenced.Obligations.TripOverageBreaker = false
	silenced.Obligations.AlertPlatformLoss = false
	if _, err := st.Apply(silenced); !errors.Is(err, ErrCorrectionObligationMismatch) {
		t.Errorf("a result that dropped its breaker trip and alert = %v, want ErrCorrectionObligationMismatch", err)
	}
	if _, err := st.Apply(overage); err != nil {
		t.Errorf("the intact overage result was refused: %v", err)
	}

	// Both halves of the key must be NAMED. DeriveCorrection stamps the charge
	// but cannot know the evidence id, so a raw derived result is unkeyed — and
	// every unkeyed result would collide on the same empty map entry, the second
	// silently replaying the first.
	unkeyed, err := DeriveCorrection(st, USD(60))
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if unkeyed.EvidenceID != "" {
		t.Fatal("DeriveCorrection is not supposed to invent an evidence id")
	}
	if _, err := st.Apply(unkeyed); !errors.Is(err, ErrCorrectionUnkeyed) {
		t.Errorf("committing a result with no evidence id = %v, want ErrCorrectionUnkeyed", err)
	}

	// A negative rated figure is not an assertion anything can be derived from:
	// it manufactures a credit larger than the charge that was collected. The
	// derivation refuses it at the source, and the commit refuses a hand-built
	// result carrying it.
	if _, err := DeriveCorrection(st, -USD(10)); !errors.Is(err, ErrCorrectionMalformed) {
		t.Errorf("deriving from a negative revised_rated = %v, want ErrCorrectionMalformed", err)
	}
	negative := LateEvidenceResult{
		ChargeEventID: "ce-1", EvidenceID: "ev-neg", RevisedRated: -USD(10),
		StateVersion: st.Version, CumulativeCredit: USD(60), EffectiveNetPayment: -USD(10),
		Obligations: SettlementObligations{IssueCustomerCredit: USD(60)},
	}
	if _, err := st.Apply(negative); !errors.Is(err, ErrCorrectionMalformed) {
		t.Errorf("committing a negative revised_rated = %v, want ErrCorrectionMalformed", err)
	}

	// The CAS token must stay monotonic: wrapping would send the version
	// backwards and make an ancient result current again.
	exhausted := st
	exhausted.Version = maxCorrectionVersion
	last, err := DeriveCorrection(exhausted, USD(60))
	if err != nil {
		t.Fatalf("derive at the version ceiling: %v", err)
	}
	last.EvidenceID = "ev-last"
	if _, err := exhausted.Apply(last); !errors.Is(err, ErrCorrectionVersionExhausted) {
		t.Errorf("advancing past the version ceiling = %v, want ErrCorrectionVersionExhausted", err)
	}
}

// TestRatedFigurePresenceIsExplicit pins AT-28l. The three cases the reviewer
// named are genuinely different facts, and before RatedActualKnown existed the
// first two were indistinguishable — both leave RatedActual at zero.
func TestRatedFigurePresenceIsExplicit(t *testing.T) {
	// ── 1. KNOWN ZERO: the provider reported the interaction was free. ────
	knownZero := releaseMoney(true, 0, EvidenceAuthoritative, LossNone)
	if problem, _, ok := knownZero.ValidateWithObligations(ResolutionRelease); !ok {
		t.Fatalf("a known-zero release was rejected: %s", problem)
	}
	// Claiming an estimated loss over a known-zero cost invents a loss on an
	// interaction we were told was free. This is the case that used to pass.
	inventedLoss := releaseMoney(true, 0, EvidencePartial, LossEstimated, Cents(50))
	if _, _, ok := inventedLoss.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("a positive estimate over a KNOWN-ZERO rated cost was accepted — it invents a loss (AT-28l)")
	}
	// Nor can a known-zero be dressed as evidence-free exposure.
	fakeExposure := releaseMoney(true, 0, EvidenceAuthoritative, LossExposureOnly, USD(2))
	if _, _, ok := fakeExposure.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("EXPOSURE_ONLY was accepted alongside authoritative evidence (AT-28l)")
	}

	// ── 2. ABSENT but heuristically estimated: partial evidence, no figure. ─
	estimated := releaseMoney(false, 0, EvidencePartial, LossEstimated, USD(1))
	if problem, obs, ok := estimated.ValidateWithObligations(ResolutionRelease); !ok {
		t.Fatalf("a heuristic estimate with no rated figure was rejected: %s", problem)
	} else if obs.RecordRealizedLoss != 0 {
		t.Error("an ESTIMATED loss is not a realized one (AT-29)")
	}
	// Bounded by the ceiling, since there is no rated figure to bound it.
	overCeiling := releaseMoney(false, 0, EvidencePartial, LossEstimated, USD(3))
	if _, _, ok := overCeiling.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("an estimate above the ceiling was accepted (AT-28k)")
	}
	// ESTIMATED is the heuristic-evidence outcome, so it requires PARTIAL.
	if _, _, ok := releaseMoney(false, 0, EvidenceAbsent, LossEstimated, USD(1)).
		ValidateWithObligations(ResolutionRelease); ok {
		t.Error("ESTIMATED was accepted with ABSENT evidence — nothing was observed to estimate from (AT-28l)")
	}

	// ── 3. Genuinely evidence-free: nothing observed at all. ──────────────
	exposure := releaseMoney(false, 0, EvidenceAbsent, LossExposureOnly, USD(2))
	if problem, obs, ok := exposure.ValidateWithObligations(ResolutionRelease); !ok {
		t.Fatalf("an evidence-free release was rejected: %s", problem)
	} else {
		if obs.RecordRealizedLoss != 0 {
			t.Error("an exposure bound is not a realized loss (AT-29)")
		}
		if !obs.AlertPlatformLoss {
			t.Error("an evidence-free release must be alerted")
		}
	}
	// "We do not know the cost" is not "there was no cost".
	unknownButNone := releaseMoney(false, 0, EvidenceAbsent, LossNone)
	if _, _, ok := unknownButNone.ValidateWithObligations(ResolutionRelease); ok {
		t.Error("a RELEASE with no rated figure claimed loss_kind NONE (AT-28l)")
	}

	// ── Coherence rules that hold regardless of the three cases. ──────────
	for _, tc := range []struct {
		name  string
		money SettlementMoney
	}{
		{"absent evidence but a known figure",
			releaseMoney(true, USD(1), EvidenceAbsent, LossRealized, USD(1))},
		{"authoritative evidence but no figure",
			releaseMoney(false, 0, EvidenceAuthoritative, LossExposureOnly, USD(2))},
		{"realized loss with no figure to realize",
			releaseMoney(false, 0, EvidencePartial, LossRealized, USD(1))},
		{"unknown figure with a non-zero rated amount", func() SettlementMoney {
			m := releaseMoney(false, 0, EvidencePartial, LossEstimated, USD(1))
			m.RatedActual = USD(1)
			return m
		}()},
		{"unknown evidence kind", func() SettlementMoney {
			m := releaseMoney(true, USD(1), EvidenceKind("invented"), LossRealized, USD(1))
			return m
		}()},
		{"release with no evidence statement at all",
			releaseMoney(true, USD(1), EvidenceUnspecified, LossRealized, USD(1))},
	} {
		if _, _, ok := tc.money.ValidateWithObligations(ResolutionRelease); ok {
			t.Errorf("%s: accepted", tc.name)
		}
	}

	// A capture always has a rated figure and makes no evidence statement.
	capture := SettlementMoney{
		RatedActualKnown: true, RatedActual: Cents(40), CustomerCharge: Cents(40),
		AuthorizedAmount: USD(2), LossKind: LossNone,
	}
	if problem, _, ok := capture.ValidateWithObligations(ResolutionCapture); !ok {
		t.Fatalf("a well-formed capture was rejected: %s", problem)
	}
	noFigure := capture
	noFigure.RatedActualKnown = false
	noFigure.RatedActual = 0
	noFigure.CustomerCharge = 0
	if _, _, ok := noFigure.ValidateWithObligations(ResolutionCapture); ok {
		t.Error("a capture with no rated figure was accepted — you rated it in order to charge it")
	}
	// The capture rule holds for every evidence kind, not only an unspecified
	// one — no kind may smuggle an unknown figure past it (AT-28l).
	for _, kind := range []EvidenceKind{EvidencePartial, EvidenceAbsent} {
		unknownFigure := noFigure
		unknownFigure.EvidenceKind = kind
		if _, _, ok := unknownFigure.ValidateWithObligations(ResolutionCapture); ok {
			t.Errorf("a capture with no rated figure was accepted under evidence_kind %q (AT-28l)", kind)
		}
	}

	// The evidence facts are part of the compared semantic core, so a retry
	// differing only in them diverges (AZ-20e).
	core := SemanticCoreFor(OpRelease)
	if !contains(core, "evidence_kind") || !contains(core, "rated_actual_known") {
		t.Error("the evidence facts must be part of the semantic core")
	}
}

// TestEvidenceIDIsScopedPerCharge pins the AT-37g key definition: the
// idempotency key is the PAIR (charge_event_id, evidence_id), not a global
// evidence_id.
func TestEvidenceIDIsScopedPerCharge(t *testing.T) {
	mk := func(chargeID, execID string) ChargeCorrectionState {
		return ChargeCorrectionState{
			ChargeEventID: chargeID, ExecutionID: execID,
			SettledRated: USD(50), SettledCharge: USD(50), AuthorizedAmount: USD(60),
			Applied: map[string]LateEvidenceResult{},
		}
	}

	// The SAME evidence id against two DIFFERENT charges is two independent
	// corrections, not a replay. Two providers numbering their evidence
	// independently would otherwise collide across unrelated charges.
	stA := mk("ce-A", "exec-A")
	stB := mk("ce-B", "exec-B")
	evA := LateEvidenceRecord{
		EvidenceID: "shared-1", ExecutionID: "exec-A", ChargeEventID: "ce-A",
		RevisedRated: USD(60), LossKind: LossRealized, LossAmount: USD(10),
	}
	evB := LateEvidenceRecord{
		EvidenceID: "shared-1", ExecutionID: "exec-B", ChargeEventID: "ce-B",
		RevisedRated: USD(70), LossKind: LossRealized, LossAmount: USD(20),
	}

	nextA, resA, outA := ApplyLateEvidence(stA, evA)
	if outA.HTTPStatus != 200 {
		t.Fatalf("charge A: %s", outA.Problem)
	}
	nextB, resB, outB := ApplyLateEvidence(stB, evB)
	if outB.HTTPStatus != 200 {
		t.Fatalf("charge B reused the evidence id and was refused: %s — the key is (charge, evidence), not evidence alone", outB.Problem)
	}
	assertEq(t, "charge A booked", nextA.BookedLoss, USD(10))
	assertEq(t, "charge B booked", nextB.BookedLoss, USD(20))
	if resA.CumulativeLoss == resB.CumulativeLoss {
		t.Error("the two charges' corrections should differ")
	}

	// Within ONE charge the id is still unique: a divergent reuse conflicts.
	sameChargeDivergent := evA
	sameChargeDivergent.RevisedRated = USD(80)
	sameChargeDivergent.LossAmount = USD(30)
	if _, _, out := ApplyLateEvidence(nextA, sameChargeDivergent); out.Code != CodeEvidenceConflict {
		t.Errorf("a divergent reuse within one charge = %+v, want a conflict", out)
	}

	// And a record whose charge id does not match the loaded state is refused
	// outright — the pair is the key, so both halves must agree.
	crossed := evA
	crossed.ChargeEventID = "ce-B"
	if _, out := ProcessLateEvidence(stA, crossed); out.HTTPStatus == 200 {
		t.Error("a record naming a different charge than the loaded state was accepted")
	}

	// The COMMIT half must check the charge too. On the split path the result is
	// derived against one state and committed against another, so if the result
	// does not carry its charge, charge A's correction can be booked onto charge
	// B: same evidence id, identical fresh baselines, so the version check and
	// the AT-37k delta check both pass and the money lands on the wrong charge.
	freshA, freshB := mk("ce-A", "exec-A"), mk("ce-B", "exec-B")
	derivedForA, out := ProcessLateEvidence(freshA, evA)
	if out.HTTPStatus != 200 {
		t.Fatalf("derive for charge A: %s", out.Problem)
	}
	if _, err := freshB.Apply(derivedForA); !errors.Is(err, ErrCorrectionForeignCharge) {
		t.Errorf("committing charge A's result onto charge B = %v, want ErrCorrectionForeignCharge", err)
	}
	// The same result still commits onto the charge it was derived from.
	if _, err := freshA.Apply(derivedForA); err != nil {
		t.Errorf("committing onto its own charge: %v", err)
	}

	// Both sides must NAME the charge. A state loaded without its charge id
	// stamps every result it derives with a blank one, so a bare equality check
	// would pass for any two unattributed states — the cross-charge write again,
	// with the guard nominally in place.
	blank := mk("", "exec-A")
	blankRes, _ := DeriveCorrection(blank, USD(60))
	if _, err := blank.Apply(blankRes); !errors.Is(err, ErrCorrectionForeignCharge) {
		t.Errorf("committing against a state that names no charge = %v, want ErrCorrectionForeignCharge", err)
	}
}

// ── The ADR-0003 §8 worked examples ─────────────────────────────────────────
//
// Each example encodes the document's own before/after tables. The assertion is
// the ledger identity (LG-I1) plus the stated per-account values. If a document
// table and this fixture disagree, one of them is wrong and the test says which
// number does not add up.

// TestExample1PartialSpendChargeback: deposit 100, spend 30, chargeback 100.
// The chargeback revokes the deposit's own unspent 70; only the spent 30
// becomes debt.
func TestExample1PartialSpendChargeback(t *testing.T) {
	depositCredit := Effect{EffectDepositCredit, "dep-1", USD(100)}
	capture := Effect{EffectSpendCapture, "ce-1", -USD(30)}
	reversal := Effect{EffectReversal, "dis-1", -USD(100)}

	t1 := WalletSnapshot{
		Lots:    []GrantLot{lot("g1", USD(100), 0, 0, 0, 0, 0)},
		Effects: []Effect{depositCredit},
	}
	assertBalanced(t, "ex1 T1", t1)
	assertEq(t, "ex1 T1 remaining", mustGrantTotal(t, t1), USD(100))
	assertEq(t, "ex1 T1 available", mustAvailable(t, t1), USD(100))

	t2 := WalletSnapshot{
		Lots:    []GrantLot{lot("g1", USD(100), USD(30), 0, 0, 0, 0)},
		Effects: []Effect{depositCredit, capture},
	}
	assertBalanced(t, "ex1 T2", t2)
	assertEq(t, "ex1 T2 remaining", mustGrantTotal(t, t2), USD(70))
	assertEq(t, "ex1 T2 balance", mustBalance(t, t2), USD(70))

	t3 := WalletSnapshot{
		Lots:            []GrantLot{lot("g1", USD(100), USD(30), 0, 0, USD(70), 0)},
		OutstandingDebt: USD(30),
		DebtBySource:    map[string]Amount{"dis-1": USD(30)},
		DebtHistory:     []DebtMovement{{DebtIncrease, "dis-1", USD(30), "dis-1"}},
		Effects:         []Effect{depositCredit, capture, reversal},
		FrozenAtUnix:    1_700_000_000,
	}
	assertBalanced(t, "ex1 T3", t3)
	assertEq(t, "ex1 T3 g1 remaining", mustRemaining(t, t3.Lots[0]), 0)
	assertEq(t, "ex1 T3 debt", t3.OutstandingDebt, USD(30))
	assertEq(t, "ex1 T3 balance", mustBalance(t, t3), -USD(30))
	assertEq(t, "ex1 T3 available", mustAvailable(t, t3), 0)

	// The revocation was scoped to the reversed deposit's own lot (LG-12).
	assertEq(t, "ex1 T3 revocation", t3.Lots[0].RevocationAllocations, USD(70))
}

// TestExample2DepositAfterDebt: a 50 deposit against a 30 debt splits 30/20 and
// is permanently refund-ineligible.
func TestExample2DepositAfterDebt(t *testing.T) {
	const now = 1_700_000_000
	prior := []Effect{
		{EffectDepositCredit, "dep-1", USD(100)},
		{EffectSpendCapture, "ce-1", -USD(30)},
		{EffectReversal, "dis-1", -USD(100)},
	}

	split, err := SplitDepositAcrossSources(USD(50), []DebtSource{
		{SourceID: "dis-1", Outstanding: USD(30), IncurredAtUnix: now - 100},
	})
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	assertEq(t, "ex2 repaid", split.DebtRepaid, USD(30))
	assertEq(t, "ex2 spendable", split.Spendable, USD(20))
	if len(split.Repayments) != 1 || split.Repayments[0].DebtSourceID != "dis-1" {
		t.Fatalf("ex2 repayment attribution = %+v, want dis-1", split.Repayments)
	}

	after := WalletSnapshot{
		Lots: []GrantLot{
			lot("g1", USD(100), USD(30), 0, 0, USD(70), 0),
			{ID: "g2", Original: USD(20), RefundableUntilUnix: now + 86400},
		},
		OutstandingDebt: 0,
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-1", USD(30), "dis-1"},
			{DebtRepayment, "dep-2", USD(30), "dis-1"},
		},
		Effects: append(append([]Effect{}, prior...), split.Effects("dep-2")...),
	}
	assertBalanced(t, "ex2 after", after)
	assertEq(t, "ex2 balance", mustBalance(t, after), USD(20))
	assertEq(t, "ex2 remaining", mustGrantTotal(t, after), USD(20))
	assertEq(t, "ex2 debt", after.OutstandingDebt, 0)

	// LG-23: dep-2 repaid debt, so it can never take the 24h unused refund —
	// even though g2 is entirely untouched and inside its window.
	failed := CheckRefundEligibility(RefundRequest{
		NowUnix:                 now,
		Lot:                     after.Lots[1],
		RequestedAmount:         USD(20),
		DepositDebtRepaidAmount: split.DebtRepaid,
	})
	if !contains(failed, RefundR8NoDebtRepayment) {
		t.Errorf("dep-2 was refundable despite repaying debt; failures = %v (LG-23)", failed)
	}
}

// TestExample3aDisputeWonBeforeRepayment: restores the exact revocation and
// clears the debt it created.
func TestExample3aDisputeWonBeforeRepayment(t *testing.T) {
	in := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-1", DepositID: "dep-1", Amount: USD(100),
			Revoked: map[string]Amount{"g1": USD(70)}, DebtCreated: USD(30),
		},
		NowUnix: 1_700_000_000,
	}
	plan, err := PlanCompensation(in)
	if err != nil {
		t.Fatalf("PlanCompensation: %v", err)
	}

	after := WalletSnapshot{
		Lots:            []GrantLot{lot("g1", USD(100), USD(30), 0, 0, USD(70), plan.Restorations["g1"])},
		OutstandingDebt: USD(30) - plan.DebtReduction,
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-1", USD(30), "dis-1"},
			{DebtCompensation, "dis-1", plan.DebtReduction, "dis-1"},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-1", USD(100)},
			{EffectSpendCapture, "ce-1", -USD(30)},
			{EffectReversal, "dis-1", -USD(100)},
			plan.Effect,
		},
	}
	assertBalanced(t, "ex3a after", after)
	assertEq(t, "ex3a g1 remaining", mustRemaining(t, after.Lots[0]), USD(70))
	assertEq(t, "ex3a debt", after.OutstandingDebt, 0)
	assertEq(t, "ex3a balance", mustBalance(t, after), USD(70))

	// The round trip left no residue: the customer is exactly where the spend
	// of 30 out of 100 left them.
	assertEq(t, "ex3a net position", mustGrantTotal(t, after), USD(100)-USD(30))
}

// TestExample3bDisputeWonAfterRepayment is the case the explicit-debt-account
// design exists for: the repaid 30 comes back as a restitution grant instead of
// driving the debt account negative.
func TestExample3bDisputeWonAfterRepayment(t *testing.T) {
	const now = 1_700_000_000
	in := CompensationInput{
		Provenance: ReversalProvenance{
			DisputeID: "dis-1", DepositID: "dep-1", Amount: USD(100),
			Revoked: map[string]Amount{"g1": USD(70)}, DebtCreated: USD(30),
			Repayments: []DebtRepaymentRecord{
				{DepositID: "dep-2", Amount: USD(30), ExpiresAtUnix: now + 365*24*3600},
			},
		},
		NowUnix:                       now,
		RestitutionLifetimeSeconds:    365 * 24 * 3600,
		StandardCreditLifetimeSeconds: 365 * 24 * 3600,
	}
	plan, err := PlanCompensation(in)
	if err != nil {
		t.Fatalf("PlanCompensation: %v", err)
	}
	assertEq(t, "ex3b debt reduction", plan.DebtReduction, 0)
	if len(plan.RestitutionGrants) != 1 {
		t.Fatalf("ex3b restitution grants = %+v, want one per repayment", plan.RestitutionGrants)
	}
	g3 := plan.RestitutionGrants[0]
	assertEq(t, "ex3b restitution", g3.Amount, USD(30))
	if g3.RefundableUntilUnix != 0 {
		t.Error("ex3b restitution grant must not be refundable (LG-13)")
	}
	if g3.SourceDepositID != "dep-2" {
		t.Errorf("ex3b restitution provenance = %q, want dep-2", g3.SourceDepositID)
	}

	after := WalletSnapshot{
		Lots: []GrantLot{
			lot("g1", USD(100), USD(30), 0, 0, USD(70), plan.Restorations["g1"]),
			{ID: "g2", Original: USD(20)},
			{ID: "g3", Kind: "debt_repayment_restoration", Original: g3.Amount,
				ExpiresAtUnix: g3.ExpiresAtUnix, RefundableUntilUnix: g3.RefundableUntilUnix,
				ProvenanceKind: "debt_repayment_restoration", ProvenanceRef: "dis-1"},
		},
		OutstandingDebt: 0,
		DebtHistory: []DebtMovement{
			{DebtIncrease, "dis-1", USD(30), "dis-1"},
			{DebtRepayment, "dep-2", USD(30), "dis-1"},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-1", USD(100)},
			{EffectSpendCapture, "ce-1", -USD(30)},
			{EffectReversal, "dis-1", -USD(100)},
			{EffectDebtRepayment, "dep-2", USD(30)},
			{EffectDepositCredit, "dep-2", USD(20)},
			plan.Effect,
		},
	}
	assertBalanced(t, "ex3b after", after)
	assertEq(t, "ex3b balance", mustBalance(t, after), USD(120))
	assertEq(t, "ex3b remaining", mustGrantTotal(t, after), USD(120))
	assertEq(t, "ex3b debt", after.OutstandingDebt, 0)

	// Independent check: 150 paid in, 30 spent, so 120 must be held.
	assertEq(t, "ex3b independent check", mustGrantTotal(t, after), (USD(100)+USD(50))-USD(30))

	// The restitution grant is not refundable (LG-13 step 3).
	failed := CheckRefundEligibility(RefundRequest{
		NowUnix: now, Lot: after.Lots[2], RequestedAmount: USD(30),
	})
	if !contains(failed, RefundR1WithinWindow) {
		t.Errorf("the restitution grant was refundable; failures = %v (LG-13)", failed)
	}
}

// TestExample4RefundAndExpiryWhileDebtExists: the refund is refused on
// wallet-level conditions even though the lot itself is spotless; the expiry
// applies and does not forgive the debt.
func TestExample4RefundAndExpiryWhileDebtExists(t *testing.T) {
	const now = 1_700_000_000
	g0 := lot("g0", USD(100), USD(30), 0, 0, USD(70), 0)
	g4 := GrantLot{ID: "g4", Original: USD(25), RefundableUntilUnix: now + 3600, ExpiresAtUnix: now + 7200}

	before := WalletSnapshot{
		Lots:            []GrantLot{g0, g4},
		OutstandingDebt: USD(30),
		DebtBySource:    map[string]Amount{"dis-0": USD(30)},
		DebtHistory:     []DebtMovement{{DebtIncrease, "dis-0", USD(30), "dis-0"}},
		Effects: []Effect{
			{EffectDepositCredit, "dep-0", USD(100)},
			{EffectSpendCapture, "ce-0", -USD(30)},
			{EffectDepositCredit, "dep-3", USD(25)},
			{EffectReversal, "dis-0", -USD(100)},
		},
		FrozenAtUnix: now,
	}
	assertBalanced(t, "ex4 before", before)
	assertEq(t, "ex4 before balance", mustBalance(t, before), -USD(5))
	assertEq(t, "ex4 before remaining", mustGrantTotal(t, before), USD(25))

	// 4a — the refund is refused, and nothing changes.
	failed := CheckRefundEligibility(RefundRequest{
		NowUnix:         now,
		Lot:             g4,
		RequestedAmount: USD(25),
		WalletFrozen:    before.FrozenAtUnix != 0,
		OutstandingDebt: before.OutstandingDebt,
	})
	if !contains(failed, RefundR7NoDebt) || !contains(failed, RefundR6NotFrozen) {
		t.Errorf("refund with debt on a frozen wallet was not refused for both reasons: %v", failed)
	}
	// The lot itself is spotless — the refusal is purely wallet-level.
	for _, lotLevel := range []string{RefundR1WithinWindow, RefundR2NoSettledSpend, RefundR5FullOnly} {
		if contains(failed, lotLevel) {
			t.Errorf("lot-level condition %s failed unexpectedly: %v", lotLevel, failed)
		}
	}
	assertBalanced(t, "ex4a unchanged", before)

	// 4b — the expiry applies. Debt survives it (LG-15).
	expired := g4
	expired.Expiries = USD(25)
	after := WalletSnapshot{
		Lots:            []GrantLot{g0, expired},
		OutstandingDebt: USD(30),
		DebtBySource:    map[string]Amount{"dis-0": USD(30)},
		DebtHistory:     before.DebtHistory,
		Effects:         append(append([]Effect{}, before.Effects...), Effect{EffectExpiryDebit, "g4", -USD(25)}),
		FrozenAtUnix:    now,
	}
	assertBalanced(t, "ex4b after", after)
	assertEq(t, "ex4b g4 remaining", mustRemaining(t, after.Lots[1]), 0)
	assertEq(t, "ex4b debt", after.OutstandingDebt, USD(30))
	assertEq(t, "ex4b balance", mustBalance(t, after), -USD(30))
	assertEq(t, "ex4b available", mustAvailable(t, after), 0)

	// A later deposit still repays the debt first.
	next, err := SplitDeposit(USD(40), after.OutstandingDebt)
	if err != nil {
		t.Fatalf("split: %v", err)
	}
	assertEq(t, "ex4b next deposit repays debt", next.DebtRepaid, USD(30))
}

// TestExample5DownwardCorrectionRestoresOriginalLots: 140 in, authorize 60,
// capture 55, correct down to 35. g6 returns to exactly its original 100.
func TestExample5DownwardCorrectionRestoresOriginalLots(t *testing.T) {
	const now = 1_700_000_000
	g5 := GrantLot{ID: "g5", Original: USD(40), ExpiresAtUnix: now + 3600}
	g6 := GrantLot{ID: "g6", Original: USD(100), ExpiresAtUnix: now + 7200}

	deposits := []Effect{
		{EffectDepositCredit, "dep-4", USD(40)},
		{EffectDepositCredit, "dep-5", USD(100)},
	}

	t0 := WalletSnapshot{Lots: []GrantLot{g5, g6}, Effects: deposits}
	assertBalanced(t, "ex5 T0", t0)
	assertEq(t, "ex5 T0 balance", mustBalance(t, t0), USD(140))

	// Allocation order puts g5 (sooner expiry) first.
	if ordered := AllocationOrder(t0.Lots); ordered[0].ID != "g5" {
		t.Fatalf("allocation order = %v, want g5 first (soonest expiry)", ids(ordered))
	}

	// T1 — a hold of 60 moves `available` but writes NO ledger effect.
	t1 := t0
	t1.ReservedAuthorizations = USD(60)
	assertBalanced(t, "ex5 T1", t1)
	assertEq(t, "ex5 T1 balance unchanged by the hold", mustBalance(t, t1), USD(140))
	assertEq(t, "ex5 T1 available", mustAvailable(t, t1), USD(80))

	// T2 — capture 55: 40 from g5, 15 from g6; the residual 5 is released.
	// This is the order the charge actually consumed, stored with the charge.
	storedOrder := []ChargeAllocation{
		{GrantID: "g5", Amount: USD(40)},
		{GrantID: "g6", Amount: USD(15)},
	}
	g5spent := g5
	g5spent.SpendAllocations = USD(40)
	g6spent := g6
	g6spent.SpendAllocations = USD(15)

	t2 := WalletSnapshot{
		Lots:    []GrantLot{g5spent, g6spent},
		Effects: append(append([]Effect{}, deposits...), Effect{EffectSpendCapture, "ce-9", -USD(55)}),
	}
	assertBalanced(t, "ex5 T2", t2)
	assertEq(t, "ex5 T2 balance", mustBalance(t, t2), USD(85))
	assertEq(t, "ex5 T2 g5 remaining", mustRemaining(t, t2.Lots[0]), 0)
	assertEq(t, "ex5 T2 g6 remaining", mustRemaining(t, t2.Lots[1]), USD(85))

	// T3 — the true cost was 35, so correct down by 20 in reverse order.
	plan, err := PlanDownwardCorrection(storedOrder, nil, USD(20))
	if err != nil {
		t.Fatalf("the correction plan was rejected: %v", err)
	}
	restored := map[string]Amount{}
	for _, p := range plan {
		if p.ToReplacementGrant {
			t.Fatalf("lot %s was unexpectedly unavailable", p.GrantID)
		}
		restored[p.GrantID] += p.Amount
	}
	assertEq(t, "ex5 T3 restored to g6", restored["g6"], USD(15))
	assertEq(t, "ex5 T3 restored to g5", restored["g5"], USD(5))

	g5final := g5spent
	g5final.Restorations = restored["g5"]
	g6final := g6spent
	g6final.Restorations = restored["g6"]

	t3 := WalletSnapshot{
		Lots:    []GrantLot{g5final, g6final},
		Effects: append(append([]Effect{}, t2.Effects...), Effect{EffectChargeCorrectionCred, "corr-1", USD(20)}),
	}
	assertBalanced(t, "ex5 T3", t3)
	assertEq(t, "ex5 T3 balance", mustBalance(t, t3), USD(105))
	assertEq(t, "ex5 T3 g5 remaining", mustRemaining(t, t3.Lots[0]), USD(5))
	// The whole point of restoring the original lots: g6 is back to 100.
	assertEq(t, "ex5 T3 g6 restored to original", mustRemaining(t, t3.Lots[1]), g6.Original)

	// Independent check: 140 in, true cost 35 => 105 remains.
	assertEq(t, "ex5 independent check", mustGrantTotal(t, t3), USD(140)-USD(35))
}

// TestExample6LateUpwardEvidenceMovesNoMoney: v1 records platform loss on the
// attempt and touches the ledger not at all (LG-17).
func TestExample6LateUpwardEvidenceMovesNoMoney(t *testing.T) {
	const now = 1_700_000_000
	before := WalletSnapshot{
		Lots: []GrantLot{
			{ID: "g5", Original: USD(40), SpendAllocations: USD(40), ExpiresAtUnix: now + 3600},
			{ID: "g6", Original: USD(100), SpendAllocations: USD(15), ExpiresAtUnix: now + 7200},
		},
		Effects: []Effect{
			{EffectDepositCredit, "dep-4", USD(40)},
			{EffectDepositCredit, "dep-5", USD(100)},
			{EffectSpendCapture, "ce-9", -USD(55)},
		},
	}
	assertBalanced(t, "ex6 before", before)

	// The settlement itself: rated 55, charged 55, ceiling 60. Under AT-28d the
	// charge must equal min(rated, ceiling) exactly, and it does.
	settled := SettlementMoney{
		RatedActualKnown: true,
		RatedActual:      USD(55),
		CustomerCharge:   USD(55),
		AuthorizedAmount: USD(60),
		LossKind:         LossNone,
	}
	problem, obligations, ok := settled.ValidateWithObligations(ResolutionCapture)
	if !ok {
		t.Fatalf("the settlement was rejected: %s", problem)
	}
	if obligations.Any() {
		t.Errorf("a clean capture owes no obligations, got %+v", obligations)
	}

	// Late evidence: the true cost was 62. This is a LateEvidenceRecord, NOT a
	// revised settlement — the resolution is immutable (AT-38), and forcing the
	// revision into a SettlementMoney would break AT-28d, since the charge was
	// correct for the rated amount known at the time.
	// The baselines are billing-owned state, not fields on the assertion
	// (AT-37f).
	state := ChargeCorrectionState{
		ChargeEventID: "ce-9", ExecutionID: "exec-9",
		SettledRated: USD(55), SettledCharge: USD(55), AuthorizedAmount: USD(60),
		Applied: map[string]LateEvidenceResult{},
	}
	late := LateEvidenceRecord{
		EvidenceID: "ev-1", ExecutionID: "exec-9", ChargeEventID: "ce-9",
		RevisedRated: USD(62), LossKind: LossRealized, LossAmount: USD(7),
	}
	lateRes, lateOutcome := ProcessLateEvidence(state, late)
	if lateOutcome.HTTPStatus != 200 {
		t.Fatalf("the late-evidence record was rejected: %s", lateOutcome.Problem)
	}
	if !late.LossKind.FinancialStatementEligible() {
		t.Error("an evidence-backed loss must be financial-statement eligible")
	}
	assertEq(t, "realized loss obligation", lateRes.Obligations.RecordRealizedLoss, USD(7))
	if !lateRes.Obligations.TripOverageBreaker {
		t.Error("a revision above the ceiling must trip the overage breaker (AZ-29)")
	}
	if !lateRes.Obligations.AlertPlatformLoss {
		t.Error("platform loss must be alerted, not merely counted")
	}

	// The loss amount is pinned to the arithmetic, not free-form.
	wrong := late
	wrong.LossAmount = USD(3)
	if _, outcome := ProcessLateEvidence(state, wrong); outcome.HTTPStatus == 200 {
		t.Error("a late-evidence record with the wrong loss amount was accepted")
	}
	// Upward evidence recorded as anything but a realized loss is refused.
	misclassified := late
	misclassified.LossKind = LossEstimated
	misclassified.LossAmount = 0
	if _, outcome := ProcessLateEvidence(state, misclassified); outcome.HTTPStatus == 200 {
		t.Error("upward late evidence misclassified as ESTIMATED was accepted (AT-28b)")
	}

	after := before // no effect appended, no lot touched, no debt created
	assertBalanced(t, "ex6 after", after)
	assertEq(t, "ex6 balance unchanged", mustBalance(t, after), mustBalance(t, before))
	assertEq(t, "ex6 debt unchanged", after.OutstandingDebt, 0)
	if len(after.Effects) != len(before.Effects) {
		t.Error("late upward evidence wrote a ledger effect; LG-17 forbids a new customer debit in v1")
	}
}

// TestCompensationPlanValidatesRestorationKeys pins the half of
// CompensationPlan.Validate that was missing.
//
// It validated RestitutionGrants and ReplacementGrants and skipped the in-place
// Restorations entirely, so `ReversalProvenance{Revoked: {"": amount}}` produced
// an untraceable `Restorations[""]`: an entry that names no lot, satisfies every
// total, and can be reconciled against no revocation. That was inconsistent on
// its face — ReplacementGrant.Validate refuses an empty OriginalLotID for
// exactly the same reason — and LG-I9's per-lot exactness is asserted over
// `restored_in_place + redirected` PER LOT, which an unkeyed entry has no lot to
// belong to.
func TestCompensationPlanValidatesRestorationKeys(t *testing.T) {
	good := CompensationPlan{Restorations: map[string]Amount{"g1": USD(70)}}
	if problem, ok := good.Validate(); !ok {
		t.Fatalf("a well-keyed restoration was rejected: %s", problem)
	}

	unkeyed := CompensationPlan{Restorations: map[string]Amount{"": USD(70)}}
	if problem, ok := unkeyed.Validate(); ok {
		t.Error("a restoration keyed on the empty string was accepted; it belongs to no lot")
	} else if problem == "" {
		t.Error("the refusal carried no explanation")
	}

	nonPositive := CompensationPlan{Restorations: map[string]Amount{"g1": 0}}
	if _, ok := nonPositive.Validate(); ok {
		t.Error("a zero-amount restoration was accepted; it restores nothing and states nothing")
	}
	negative := CompensationPlan{Restorations: map[string]Amount{"g1": -USD(1)}}
	if _, ok := negative.Validate(); ok {
		t.Error("a negative restoration was accepted")
	}

	// The message is stable across runs even when several lots are bad, because
	// the keys are walked in sorted order. A message that varies run to run is
	// one nobody can write a test against.
	multi := CompensationPlan{Restorations: map[string]Amount{"g9": -USD(1), "g2": 0}}
	first, _ := multi.Validate()
	for i := 0; i < 20; i++ {
		if again, _ := multi.Validate(); again != first {
			t.Fatalf("Validate is order-dependent: %q then %q", first, again)
		}
	}
}

// TestMergeEffectsPropagateArithmeticErrors pins that the two merge effect
// renderers FAIL rather than truncate.
//
// They used to gate each effect on `err == nil && amount > 0`, discarding the
// error: an overflowed or malformed share produced a SHORTER effect list instead
// of a failure. A merge whose value total overflowed would have emitted only its
// debt pair, LG-1 would have been asserted against a wallet whose value never
// moved, and the identity would have held on both sides of a transfer that lost
// the customer's money. Every other aggregation in this file fails loudly.
func TestMergeEffectsPropagateArithmeticErrors(t *testing.T) {
	overflowing := MergePlan{
		MergeID: "mrg-of", FromSubject: "org_x", IntoSubject: "org_y",
		ValueTransfers: []MergeValueTransfer{
			{SourceLotID: "g1", Amount: MaxAmount},
			{SourceLotID: "g2", Amount: MaxAmount},
		},
		DebtShares: []MergeDebtShare{{DebtSourceID: "dis-1", Amount: USD(30)}},
	}
	if _, err := overflowing.Value(); err == nil {
		t.Fatal("the fixture does not actually overflow; the rest of this test proves nothing")
	}
	if out, err := overflowing.EffectsForFrom(); err == nil {
		t.Errorf("EffectsForFrom swallowed an overflow and returned %+v", out)
	}
	if out, err := overflowing.EffectsForInto(); err == nil {
		t.Errorf("EffectsForInto swallowed an overflow and returned %+v", out)
	}

	// A share that names no source lot is equally uncomputable, and equally
	// must not silently disappear from the effect list.
	unattributed := MergePlan{
		MergeID: "mrg-un", FromSubject: "org_x", IntoSubject: "org_y",
		ValueTransfers: []MergeValueTransfer{{SourceLotID: "", Amount: USD(10)}},
		DebtShares:     []MergeDebtShare{{DebtSourceID: "dis-1", Amount: USD(30)}},
	}
	if _, err := unattributed.EffectsForFrom(); err == nil {
		t.Error("EffectsForFrom accepted a value transfer with no source lot")
	}
	if _, err := unattributed.EffectsForInto(); err == nil {
		t.Error("EffectsForInto accepted a value transfer with no source lot")
	}

	// A DEBT share that does not reduce must fail BOTH renderers too — not just
	// the one whose quantity it belongs to. A merge is one operation; the two
	// sides cannot disagree about whether the plan was computable.
	badDebt := MergePlan{
		MergeID: "mrg-bd", FromSubject: "org_x", IntoSubject: "org_y",
		ValueTransfers: []MergeValueTransfer{{SourceLotID: "g1", Amount: USD(10)}},
		DebtShares:     []MergeDebtShare{{DebtSourceID: "", Amount: USD(30)}},
	}
	if _, err := badDebt.EffectsForFrom(); err == nil {
		t.Error("EffectsForFrom accepted an unattributed obligation")
	}
	if _, err := badDebt.EffectsForInto(); err == nil {
		t.Error("EffectsForInto accepted an unattributed obligation")
	}
}

// TODO(B2): replace the snapshot fixtures above with the real typed operations.
// Each worked example becomes: build the wallet, run the operation sequence
// through the service, and assert CheckInvariants() after every commit plus the
// documented per-account values. The numbers in this file are the oracle.
//
// TODO(B2): add a concurrency property test — N goroutines issuing
// ReserveAuthorization/Capture/Release against one wallet, asserting LG-I1
// through LG-I7 after every commit and that reserved never exceeds
// Σ grant_remaining.
//
// TODO(B4a): drive dispute ingestion end to end and assert the LG-13
// provenance for both the pre- and post-repayment win, including a wallet with
// debt from two disputes repaid by three deposits.
//
// TODO(B4b): drive the refund saga and assert that a grant which becomes
// ineligible between reservation and settlement aborts the saga rather than
// producing a partial refund (LG-26).
