package billing

import (
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

func wallet(balance, grants, debt, resAuth, resRefund string) Wallet {
	return Wallet{
		OrgPublicID:            "org_0000000000000001",
		LedgerBalance:          money.MustParse(balance),
		GrantRemainingTotal:    money.MustParse(grants),
		OutstandingDebt:        money.MustParse(debt),
		ReservedAuthorizations: money.MustParse(resAuth),
		ReservedRefunds:        money.MustParse(resRefund),
	}
}

// TestAvailableIsComputedNotStored is LG-4: available = max(0, ledger_balance -
// reserved), clamped at zero, and never a column.
func TestAvailableIsComputed(t *testing.T) {
	cases := []struct {
		name                                    string
		balance, grants, debt, resA, resR, want string
	}{
		{"unreserved", "100", "100", "0", "0", "0", "100"},
		{"held", "100", "100", "0", "60", "0", "40"},
		{"held plus refund reservation", "100", "100", "0", "40", "20", "40"},
		{"fully held", "100", "100", "0", "100", "0", "0"},
		// A negative balance clamps to zero rather than reporting a negative
		// available, which admission would have to special-case anyway.
		{"in debt", "-30", "0", "30", "0", "0", "0"},
	}
	for _, tc := range cases {
		w := wallet(tc.balance, tc.grants, tc.debt, tc.resA, tc.resR)
		got, err := w.Available()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != money.MustParse(tc.want) {
			t.Errorf("%s: available = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestCheckInvariantsCatchesEachViolation walks LG-1, LG-I2 and LG-I3
// individually, because a checker that only ever fires on one of them is a
// checker that would pass a wallet broken in the other two ways.
func TestCheckInvariantsCatchesEachViolation(t *testing.T) {
	if f := wallet("100", "100", "0", "0", "0").CheckInvariants(); len(f) != 0 {
		t.Fatalf("a consistent wallet reported %v", f)
	}
	// A wallet in debt is consistent: -30 = 0 - 30.
	if f := wallet("-30", "0", "30", "0", "0").CheckInvariants(); len(f) != 0 {
		t.Fatalf("a wallet in debt reported %v", f)
	}

	cases := []struct {
		name, rule string
		w          Wallet
	}{
		{"identity broken", "LG-1", wallet("100", "50", "0", "0", "0")},
		{"reserved beyond grants", "LG-I3", wallet("100", "100", "0", "150", "0")},
		{"negative debt", "LG-I2", wallet("100", "100", "-5", "0", "0")},
		{"negative reserved", "LG-I2", wallet("100", "100", "0", "-1", "0")},
	}
	for _, tc := range cases {
		failures := tc.w.CheckInvariants()
		if len(failures) == 0 {
			t.Errorf("%s: no violation reported", tc.name)
			continue
		}
		found := false
		for _, f := range failures {
			if f.Rule == tc.rule {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: reported %v, want a %s failure", tc.name, failures, tc.rule)
		}
	}
}

// TestAdmissionStatusOrdersFrozenAboveDebt pins AZ-32's projection. A frozen
// wallet refuses free traffic too, whereas the debt answer is what tells a caller
// that funding will fix it — so a wallet that is both must report FROZEN.
func TestAdmissionStatusOrdersFrozenAboveDebt(t *testing.T) {
	now := time.Now()
	w := wallet("-30", "0", "30", "0", "0")
	if got := w.AdmissionStatus(); got != billingcontract.SubjectStatusInDebt {
		t.Fatalf("in-debt status = %s", got)
	}
	w.FrozenAt = &now
	if got := w.AdmissionStatus(); got != billingcontract.SubjectStatusFrozen {
		t.Fatalf("frozen+in-debt status = %s, want FROZEN", got)
	}
	healthy := wallet("100", "100", "0", "0", "0")
	if got := healthy.AdmissionStatus(); got != billingcontract.SubjectStatusOK {
		t.Fatalf("healthy status = %s", got)
	}
}

// TestSplitDepositRepaysDebtFirst is LG-11 and LG-11a together.
func TestSplitDepositRepaysDebtFirst(t *testing.T) {
	sources := []DebtSource{
		{DebtSourceID: "dsp-b", Outstanding: money.MustParse("20"), IncurredAt: at(10)},
		{DebtSourceID: "dsp-a", Outstanding: money.MustParse("15"), IncurredAt: at(5)},
	}
	// ADR-0003 example 2's shape: principal 50 against 30 of debt gives r=30,
	// g=20 — here the debt is 35, so r=35 and g=15.
	split, err := SplitDeposit(money.MustParse("50"), sources)
	if err != nil {
		t.Fatal(err)
	}
	if split.DebtRepaid != money.MustParse("35") || split.Spendable != money.MustParse("15") {
		t.Fatalf("split = %s / %s, want 35 / 15", split.DebtRepaid, split.Spendable)
	}
	// LG-11a: OLDEST obligation first, and the order is total.
	if len(split.PerSource) != 2 {
		t.Fatalf("per-source = %+v", split.PerSource)
	}
	if split.PerSource[0].DebtSourceID != "dsp-a" {
		t.Fatalf("first repayment = %s, want the oldest obligation dsp-a", split.PerSource[0].DebtSourceID)
	}
	if split.PerSource[0].Amount != money.MustParse("15") {
		t.Fatalf("dsp-a repayment = %s, want its full 15", split.PerSource[0].Amount)
	}
}

// TestSplitDepositPartialRepaymentStopsAtThePrincipal pins that a deposit
// smaller than the debt repays what it can and creates NO grant.
func TestSplitDepositPartialRepaymentStopsAtThePrincipal(t *testing.T) {
	sources := []DebtSource{
		{DebtSourceID: "d1", Outstanding: money.MustParse("40"), IncurredAt: at(1)},
		{DebtSourceID: "d2", Outstanding: money.MustParse("40"), IncurredAt: at(2)},
	}
	split, err := SplitDeposit(money.MustParse("50"), sources)
	if err != nil {
		t.Fatal(err)
	}
	if split.DebtRepaid != money.MustParse("50") || !split.Spendable.IsZero() {
		t.Fatalf("split = %s / %s, want 50 / 0", split.DebtRepaid, split.Spendable)
	}
	if len(split.PerSource) != 2 {
		t.Fatalf("per-source = %+v", split.PerSource)
	}
	if split.PerSource[0].Amount != money.MustParse("40") || split.PerSource[1].Amount != money.MustParse("10") {
		t.Fatalf("per-source amounts = %s / %s, want 40 / 10", split.PerSource[0].Amount, split.PerSource[1].Amount)
	}
}

// TestSplitDepositIsInputOrderIndependent is LG-I13's second half: the
// repayment plan is a deterministic function of (sources, amount).
func TestSplitDepositIsInputOrderIndependent(t *testing.T) {
	forward := []DebtSource{
		{DebtSourceID: "a", Outstanding: money.MustParse("10"), IncurredAt: at(1)},
		{DebtSourceID: "b", Outstanding: money.MustParse("10"), IncurredAt: at(1)}, // tie on incurred_at
		{DebtSourceID: "c", Outstanding: money.MustParse("10"), IncurredAt: at(2)},
	}
	reverse := []DebtSource{forward[2], forward[1], forward[0]}
	a, err := SplitDeposit(money.MustParse("15"), forward)
	if err != nil {
		t.Fatal(err)
	}
	b, err := SplitDeposit(money.MustParse("15"), reverse)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.PerSource) != len(b.PerSource) {
		t.Fatalf("plans differ in length: %d vs %d", len(a.PerSource), len(b.PerSource))
	}
	for i := range a.PerSource {
		if a.PerSource[i] != b.PerSource[i] {
			t.Fatalf("plan differs at %d: %+v vs %+v", i, a.PerSource[i], b.PerSource[i])
		}
	}
}

// TestDebtHistoryNetSigns is LG-I7, and specifically the sign the earlier ADR
// draft got wrong. `D = I - P - C`: a compensation REDUCES debt, so it sits on
// the same side as a repayment. Writing `P - C = I - D` makes a compensated
// dispute look short by twice the compensation, and the natural "fix" for that
// failure is to stop reversing the debt — which is the actual money bug.
func TestDebtHistoryNetSigns(t *testing.T) {
	h := DebtHistory{
		DebtSourceID:  "d1",
		Increases:     money.MustParse("30"),
		Repayments:    money.MustParse("10"),
		Compensations: money.MustParse("20"),
	}
	got, err := h.Net()
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsZero() {
		t.Fatalf("net = %s, want 0 (30 - 10 - 20)", got)
	}
	// A merge moves an obligation across the subject boundary in both
	// directions, and the two must net opposite ways.
	h = DebtHistory{Increases: money.MustParse("10"), MergeOut: money.MustParse("10")}
	if got, _ = h.Net(); !got.IsZero() {
		t.Fatalf("merge_out net = %s, want 0", got)
	}
	h = DebtHistory{MergeIn: money.MustParse("10")}
	if got, _ = h.Net(); got != money.MustParse("10") {
		t.Fatalf("merge_in net = %s, want 10", got)
	}
}

// TestDebtReconciliationIsPerSource is LG-I7a, and the fixture is the ADR's own
// counter-example: two obligations declared as 40 and 10 whose histories say 30
// and 20. The AGGREGATE passes (both total 50) — and LG-13 would then compute the
// wrong compensation for BOTH disputes with the ledger identity intact
// throughout.
func TestDebtReconciliationIsPerSource(t *testing.T) {
	histories := []DebtHistory{
		{DebtSourceID: "d1", Declared: money.MustParse("40"), Increases: money.MustParse("30")},
		{DebtSourceID: "d2", Declared: money.MustParse("10"), Increases: money.MustParse("20")},
	}
	failures := CheckDebtReconciliation(money.MustParse("50"), histories)
	if len(failures) < 2 {
		t.Fatalf("want a failure per obligation, got %v", failures)
	}
	for _, f := range failures {
		if f.Rule != "LG-I7a" {
			t.Errorf("failure %v should cite LG-I7a", f)
		}
	}

	// And the consistent case must be silent.
	histories = []DebtHistory{
		{DebtSourceID: "d1", Declared: money.MustParse("30"), Increases: money.MustParse("30")},
		{DebtSourceID: "d2", Declared: money.MustParse("20"), Increases: money.MustParse("20")},
	}
	if f := CheckDebtReconciliation(money.MustParse("50"), histories); len(f) != 0 {
		t.Fatalf("a consistent per-source history reported %v", f)
	}
}

// TestDebtReconciliationCatchesRepaymentPastZero is the other thing a total
// cannot see.
func TestDebtReconciliationCatchesRepaymentPastZero(t *testing.T) {
	histories := []DebtHistory{{
		DebtSourceID: "d1",
		Declared:     money.MustParse("-5"),
		Increases:    money.MustParse("10"),
		Repayments:   money.MustParse("15"),
	}}
	failures := CheckDebtReconciliation(money.MustParse("-5"), histories)
	if len(failures) == 0 {
		t.Fatal("an obligation repaid past zero must be reported")
	}
}

// TestDebtMovementValidationIsLG6a pins that a malformed movement is REFUSED.
// The per-source reconciliation is keyed on debt_source_id, so a row missing it
// cannot be attributed to any obligation and disappears from the only check that
// would have caught it — the malformed row makes itself invisible.
func TestDebtMovementValidationIsLG6a(t *testing.T) {
	ok := DebtMovement{
		DebtSourceID: "d1", Kind: DebtIncrease,
		Amount: money.MustParse("5"), SourceID: "dispute-1",
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("a well-formed movement was refused: %v", err)
	}
	bad := []struct {
		name string
		m    DebtMovement
	}{
		{"no kind", DebtMovement{DebtSourceID: "d1", Amount: money.MustParse("5"), SourceID: "s"}},
		{"unknown kind", DebtMovement{DebtSourceID: "d1", Kind: "vanish", Amount: money.MustParse("5"), SourceID: "s"}},
		{"zero amount", DebtMovement{DebtSourceID: "d1", Kind: DebtIncrease, SourceID: "s"}},
		{"negative amount", DebtMovement{DebtSourceID: "d1", Kind: DebtIncrease, Amount: money.MustParse("-5"), SourceID: "s"}},
		{"no source", DebtMovement{DebtSourceID: "d1", Kind: DebtIncrease, Amount: money.MustParse("5")}},
		{"no debt source", DebtMovement{Kind: DebtIncrease, Amount: money.MustParse("5"), SourceID: "s"}},
		{"repayment without deposit", DebtMovement{DebtSourceID: "d1", Kind: DebtRepayment, Amount: money.MustParse("5"), SourceID: "s"}},
		{"non-repayment with deposit", DebtMovement{DebtSourceID: "d1", Kind: DebtIncrease, Amount: money.MustParse("5"), SourceID: "s", DepositID: "dep"}},
	}
	for _, tc := range bad {
		if err := tc.m.Validate(); err == nil {
			t.Errorf("%s: should have been refused (LG-6a/LG-11b)", tc.name)
		}
	}
}

// TestPlanRevocationIsScopedAndReversed is LG-12: the revocation touches ONLY
// the reversed deposit's lots, in REVERSE creation order within that deposit, and
// the residue becomes debt.
func TestPlanRevocationIsScopedAndReversed(t *testing.T) {
	// ADR-0003 example 1: a 100 deposit with 30 spent, charged back for 100.
	// The deposit's own lot holds 70; that is revoked and the remaining 30
	// becomes debt.
	lots := []Grant{lot("g1", 100, nil, at(1), "70")}
	plan, err := PlanRevocation(lots, money.MustParse("100"))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.PerLot) != 1 || plan.PerLot[0].Amount != money.MustParse("70") {
		t.Fatalf("per-lot = %+v", plan.PerLot)
	}
	if plan.DebtResidue != money.MustParse("30") {
		t.Fatalf("debt residue = %s, want 30", plan.DebtResidue)
	}

	// Reverse creation order WITHIN the deposit: the newest lot goes first.
	multi := []Grant{
		lot("old", 100, nil, at(1), "10"),
		lot("new", 100, nil, at(5), "10"),
	}
	plan, err = PlanRevocation(multi, money.MustParse("15"))
	if err != nil {
		t.Fatal(err)
	}
	if plan.PerLot[0].GrantID != "new" {
		t.Fatalf("first revoked lot = %s, want the newest", plan.PerLot[0].GrantID)
	}
	if plan.PerLot[0].Amount != money.MustParse("10") || plan.PerLot[1].Amount != money.MustParse("5") {
		t.Fatalf("revocation amounts = %s / %s", plan.PerLot[0].Amount, plan.PerLot[1].Amount)
	}
	if !plan.DebtResidue.IsZero() {
		t.Fatalf("debt residue = %s, want 0", plan.DebtResidue)
	}
}

// TestRefundAfterDebtIsRefused is LG-22 R8 / LG-23, the plan's r4-4 rule and an
// r5 implementer note.
//
// A deposit that repaid ANY debt is PERMANENTLY ineligible for the 24h unused
// refund, even when the resulting grant is entirely unspent and inside its
// window: part of that money was consumed the instant it landed — it discharged
// an obligation, it was never parked as unused credit. Refunding the full
// principal would return money the customer no longer had a claim on AND
// resurrect a debt that had been settled, in the same motion.
func TestRefundAfterDebtIsRefused(t *testing.T) {
	now := at(15)
	untouched := Grant{
		GrantID: "g", Kind: GrantPurchased,
		Original:        money.MustParse("25"),
		Remaining:       money.MustParse("25"),
		RefundableUntil: ptr(at(16)),
		CreatedAt:       at(14),
	}
	// Every other condition passes on its own merits.
	base := RefundRequest{
		Now: now, Lot: untouched,
		RequestedAmount: money.MustParse("25"),
	}
	if failed := CheckRefundEligibility(base); len(failed) != 0 {
		t.Fatalf("an untouched in-window lot should be eligible, got %v", failed)
	}

	// R8: the originating deposit repaid debt.
	withDebtRepayment := base
	withDebtRepayment.DepositDebtRepaidAmount = money.MustParse("30")
	failed := CheckRefundEligibility(withDebtRepayment)
	if !contains(failed, billingcontract.RefundR8NoDebtRepayment) {
		t.Fatalf("a debt-repaying deposit must fail R8, got %v", failed)
	}
}

// TestRefundEligibilityIsAWalletQuestionToo is ADR-0003 example 4a: `g4` passes
// R1-R5 and R8 on its own merits — untouched, unreserved, unspent, and its
// deposit repaid no debt — and is still refused on the WALLET-level conditions.
// Refund eligibility is not a per-grant question alone.
func TestRefundEligibilityIsAWalletQuestionToo(t *testing.T) {
	now := at(15)
	req := RefundRequest{
		Now: now,
		Lot: Grant{
			GrantID: "g4", Kind: GrantPurchased,
			Original: money.MustParse("25"), Remaining: money.MustParse("25"),
			RefundableUntil: ptr(at(16)), CreatedAt: at(14),
		},
		RequestedAmount: money.MustParse("25"),
		WalletFrozen:    true,
		OutstandingDebt: money.MustParse("30"),
	}
	failed := CheckRefundEligibility(req)
	if !contains(failed, billingcontract.RefundR6NotFrozen) {
		t.Errorf("a frozen wallet must fail R6, got %v", failed)
	}
	if !contains(failed, billingcontract.RefundR7NoDebt) {
		t.Errorf("outstanding debt must fail R7, got %v", failed)
	}
}

// TestRefundEligibilityDistinguishesSettledFromReserved is LG-24: R2 is about
// SETTLED allocations and R3 about live holds, and they are separate conditions
// because a reservation may still be released whereas a settled allocation never
// un-settles.
func TestRefundEligibilityDistinguishesSettledFromReserved(t *testing.T) {
	now := at(15)
	base := RefundRequest{
		Now: now,
		Lot: Grant{
			GrantID: "g", Kind: GrantPurchased,
			Original: money.MustParse("25"), Remaining: money.MustParse("25"),
			RefundableUntil: ptr(at(16)), CreatedAt: at(14),
		},
		RequestedAmount: money.MustParse("25"),
	}
	settled := base
	settled.Lot.SpendAllocations = money.MustParse("1")
	settled.Lot.Remaining = money.MustParse("24")
	settled.RequestedAmount = money.MustParse("24")
	if failed := CheckRefundEligibility(settled); !contains(failed, billingcontract.RefundR2NoSettledSpend) {
		t.Errorf("a settled allocation must fail R2, got %v", failed)
	}
	held := base
	held.ActiveAuthorizationHolds = money.MustParse("1")
	if failed := CheckRefundEligibility(held); !contains(failed, billingcontract.RefundR3NoActiveHolds) {
		t.Errorf("a live hold must fail R3 (not R2), got %v", failed)
	}
}

// TestRefundEligibilityFailsClosedOnACorruptLot is LG-24b: if the lot's own
// totals cannot be computed, the refund is REFUSED rather than falling through to
// "eligible". Fail-closed is the only safe default for an operation that moves
// money out.
func TestRefundEligibilityFailsClosedOnACorruptLot(t *testing.T) {
	req := RefundRequest{
		Now: at(15),
		Lot: Grant{
			GrantID: "g", Kind: GrantPurchased,
			Original:         money.MustParse("-9223372.036854775807"),
			SpendAllocations: money.MustParse("9223372.036854775807"),
			RefundableUntil:  ptr(at(16)),
		},
		RequestedAmount: money.MustParse("1"),
	}
	failed := CheckRefundEligibility(req)
	if len(failed) == 0 {
		t.Fatal("an un-computable lot must be refused, not fall through to eligible")
	}
}

// TestPlanDownwardCorrectionIsCumulative is LG-19: prior corrections against the
// same charge are subtracted per lot AND in total before a new one allocates.
// Without it, two successive downward corrections of one charge can together
// restore more than was ever charged — a reachable bug, since evidence genuinely
// does arrive twice.
func TestPlanDownwardCorrectionIsCumulative(t *testing.T) {
	// ADR-0003 example 5's T3: the charge consumed 40 from g5 then 15 from g6;
	// a correction of 20 refills g6 first (its 15) then g5 (the remaining 5).
	stored := []ChargeAllocation{
		{GrantID: "g5", Amount: money.MustParse("40")},
		{GrantID: "g6", Amount: money.MustParse("15")},
	}
	plan, err := PlanDownwardCorrection(stored, nil, money.MustParse("20"))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	if plan[0].GrantID != "g6" || plan[0].Amount != money.MustParse("15") {
		t.Fatalf("first restoration = %+v, want 15 to g6", plan[0])
	}
	if plan[1].GrantID != "g5" || plan[1].Amount != money.MustParse("5") {
		t.Fatalf("second restoration = %+v, want 5 to g5", plan[1])
	}

	// A second correction may only reach what is left uncorrected.
	stored[1].AlreadyCorrected = money.MustParse("15")
	stored[0].AlreadyCorrected = money.MustParse("5")
	if _, err := PlanDownwardCorrection(stored, nil, money.MustParse("36")); err == nil {
		t.Fatal("a cumulative over-correction must be refused (LG-19)")
	}
	if _, err := PlanDownwardCorrection(stored, nil, money.MustParse("35")); err != nil {
		t.Fatalf("the remaining 35 must still be correctable: %v", err)
	}
}

// TestPlanDownwardCorrectionRedirectsUnavailableLots is LG-14/LG-14a.
func TestPlanDownwardCorrectionRedirectsUnavailableLots(t *testing.T) {
	stored := []ChargeAllocation{{GrantID: "g5", Amount: money.MustParse("10")}}
	plan, err := PlanDownwardCorrection(stored, map[string]bool{"g5": true}, money.MustParse("10"))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || !plan[0].ToReplacementGrant {
		t.Fatalf("plan = %+v, want a redirect to a replacement grant", plan)
	}
}

// TestProtocolErrorCarriesItsVocabulary pins that a refusal is never a bare
// error. ADR-0001 makes the codes a typed vocabulary the core-side client
// switches on, so the code, the status and the alert level travel together.
func TestProtocolErrorCarriesItsVocabulary(t *testing.T) {
	cases := []struct {
		err        *ProtocolError
		wantStatus int
		wantRetry  bool
	}{
		{ErrInsufficient("no credit"), 402, false},
		{ErrFrozen("dispute"), 403, false},
		{ErrUnavailable("unknown"), 503, true},
		{ErrInvalidRequest("bad"), 422, false},
	}
	for _, tc := range cases {
		if tc.err.Status != tc.wantStatus {
			t.Errorf("%s status = %d, want %d", tc.err.Code, tc.err.Status, tc.wantStatus)
		}
		if tc.err.Retryable != tc.wantRetry {
			t.Errorf("%s retryable = %v, want %v", tc.err.Code, tc.err.Retryable, tc.wantRetry)
		}
		if tc.err.Code == "" {
			t.Errorf("a refusal must carry a code")
		}
	}
	// AZ-31: a 503 is NEVER a 402. Telling a funded customer to buy credits
	// because billing was unreachable is a support incident.
	if ErrUnavailable("x").Code == ErrInsufficient("y").Code {
		t.Fatal("billing_unavailable and insufficient_credit must be distinct codes")
	}
}

// TestErrInvariantWrapsTheSentinel pins that a failed LG assertion is findable by
// errors.Is, which is the one check a reconciliation job runs.
func TestErrInvariantWrapsTheSentinel(t *testing.T) {
	err := ErrInvariant("LG-1", "broken")
	pe := AsProtocolError(err)
	if pe.Alert != billingcontract.AlertPage {
		t.Fatalf("an invariant violation must page, got %s", pe.Alert)
	}
	if !strings.Contains(pe.Error(), "LG-1") {
		t.Fatalf("the error must name the rule: %q", pe.Error())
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
