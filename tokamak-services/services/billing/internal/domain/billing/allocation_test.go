package billing

import (
	"errors"
	"math"
	"math/rand"
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
)

func at(day int) time.Time {
	return time.Date(2026, 8, day, 0, 0, 0, 0, time.UTC)
}

func ptr(t time.Time) *time.Time { return &t }

func lot(id string, priority int, expires *time.Time, created time.Time, remaining string) Grant {
	return Grant{
		GrantID:   id,
		Kind:      GrantPurchased,
		Original:  money.MustParse(remaining),
		Remaining: money.MustParse(remaining),

		SpendPriority: priority,
		ExpiresAt:     expires,
		CreatedAt:     created,
	}
}

// TestAllocationOrderIsLG10 pins the tuple:
//
//	(spend_priority ASC, expires_at ASC NULLS LAST, created_at ASC, grant_id ASC)
//
// Every component is exercised, and NULLS LAST is exercised in BOTH directions,
// because the natural Go comparison of two *time.Time puts nil FIRST and that is
// the opposite of what the rule (and the SQL index) says.
func TestAllocationOrderIsLG10(t *testing.T) {
	lots := []Grant{
		lot("g-purchased-old", 100, ptr(at(20)), at(1), "10"),
		lot("g-promo-late", 10, ptr(at(30)), at(2), "10"),
		lot("g-promo-soon", 10, ptr(at(5)), at(3), "10"),
		lot("g-promo-never", 10, nil, at(4), "10"),
		lot("g-promo-tie-b", 10, ptr(at(5)), at(3), "10"),
	}
	got := SortAllocationOrder(lots)
	want := []string{
		"g-promo-soon",    // priority 10, expires day 5, created day 3, id sorts before tie-b
		"g-promo-tie-b",   // identical priority/expiry/created; grant_id breaks the tie
		"g-promo-late",    // priority 10, expires day 30
		"g-promo-never",   // priority 10, NULL expiry sorts LAST within its priority
		"g-purchased-old", // priority 100 sorts after every priority-10 lot
	}
	for i, id := range want {
		if got[i].GrantID != id {
			t.Fatalf("position %d = %s, want %s (full order: %v)", i, got[i].GrantID, id, ids(got))
		}
	}
}

// TestAllocationOrderIsTotalAndInputIndependent is LG-I13: every allocation plan
// is a deterministic function of (wallet state, amount) and does NOT depend on
// the caller's iteration order. The lots are shuffled repeatedly; the plan must
// be byte-identical every time.
func TestAllocationOrderIsTotalAndInputIndependent(t *testing.T) {
	base := []Grant{
		lot("a", 10, ptr(at(5)), at(1), "3"),
		lot("b", 10, ptr(at(5)), at(1), "3"), // total tie except grant_id
		lot("c", 10, nil, at(1), "3"),
		lot("d", 100, ptr(at(2)), at(1), "3"),
		lot("e", 10, ptr(at(4)), at(9), "3"),
	}
	want, err := PlanAllocation(base, nil, money.MustParse("11"))
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		shuffled := make([]Grant, len(base))
		copy(shuffled, base)
		rng.Shuffle(len(shuffled), func(x, y int) { shuffled[x], shuffled[y] = shuffled[y], shuffled[x] })
		got, gerr := PlanAllocation(shuffled, nil, money.MustParse("11"))
		if gerr != nil {
			t.Fatal(gerr)
		}
		if len(got) != len(want) {
			t.Fatalf("shuffle %d changed the plan length: %d vs %d", i, len(got), len(want))
		}
		for j := range got {
			if got[j].GrantID != want[j].GrantID || got[j].Amount != want[j].Amount {
				t.Fatalf("shuffle %d changed the plan at %d: %+v vs %+v", i, j, got[j], want[j])
			}
		}
	}
}

// TestPlanAllocationRespectsHolds pins the reason holds are an INPUT: a hold is
// not a debit, so it does not reduce `remaining` (LG-3), but it must reduce what
// a new allocation may take — otherwise two concurrent authorizations are each
// issued against the same money and LG-I3 breaks.
func TestPlanAllocationRespectsHolds(t *testing.T) {
	lots := []Grant{lot("a", 10, nil, at(1), "10")}
	holds := map[string]money.Amount{"a": money.MustParse("7")}

	plan, err := PlanAllocation(lots, holds, money.MustParse("3"))
	if err != nil {
		t.Fatalf("3 of the 3 free units must allocate: %v", err)
	}
	if len(plan) != 1 || plan[0].Amount != money.MustParse("3") {
		t.Fatalf("plan = %+v", plan)
	}
	if _, err := PlanAllocation(lots, holds, money.MustParse("4")); !errors.Is(err, ErrInsufficientCredit) {
		t.Fatalf("4 units must be refused with only 3 free, got %v", err)
	}
}

// TestPlanAllocationRefusesPartial pins that a short plan is never returned. A
// hold for less than the requested ceiling is not a smaller authorization, it is
// an authorization for an amount nobody asked for — and it would let admission
// proceed against a ceiling the provider can exceed.
func TestPlanAllocationRefusesPartial(t *testing.T) {
	lots := []Grant{lot("a", 10, nil, at(1), "2")}
	if _, err := PlanAllocation(lots, nil, money.MustParse("5")); !errors.Is(err, ErrInsufficientCredit) {
		t.Fatalf("want ErrInsufficientCredit, got %v", err)
	}
}

func TestPlanAllocationSpansLotsInOrder(t *testing.T) {
	// ADR-0003 example 5's T1: authorize 60 against a 40 lot (earlier expiry)
	// and a 100 lot. The hold must be 40 from the first and 20 from the second.
	lots := []Grant{
		lot("g5", 100, ptr(at(10)), at(1), "40"),
		lot("g6", 100, ptr(at(20)), at(2), "100"),
	}
	plan, err := PlanAllocation(lots, nil, money.MustParse("60"))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 2 {
		t.Fatalf("plan = %+v", plan)
	}
	if plan[0].GrantID != "g5" || plan[0].Amount != money.MustParse("40") {
		t.Fatalf("first allocation = %+v", plan[0])
	}
	if plan[1].GrantID != "g6" || plan[1].Amount != money.MustParse("20") {
		t.Fatalf("second allocation = %+v", plan[1])
	}
}

// TestComputeRemainingIsLG2 walks the equation, including the one additive term.
func TestComputeRemainingIsLG2(t *testing.T) {
	g := Grant{
		Original:              money.MustParse("100"),
		SpendAllocations:      money.MustParse("30"),
		Refunds:               money.MustParse("5"),
		Expiries:              money.MustParse("2"),
		RevocationAllocations: money.MustParse("10"),
		MergeTransfersOut:     money.MustParse("3"),
		Restorations:          money.MustParse("20"),
	}
	got, err := g.ComputeRemaining()
	if err != nil {
		t.Fatal(err)
	}
	// 100 - 30 - 5 - 2 - 10 - 3 + 20 = 70
	if got != money.MustParse("70") {
		t.Fatalf("remaining = %s, want 70", got)
	}
}

// TestRemainingMayExceedOriginal pins the consequence ADR-0003 warns every
// reader to expect: `restorations` is ADDITIVE rather than a decrement of
// `spend_allocations`, so a fully-corrected charge can leave remaining above
// original. Keeping every column additive is what makes `spend_allocations` stay
// the record of what was actually charged.
func TestRemainingMayExceedOriginal(t *testing.T) {
	g := Grant{Original: money.MustParse("10"), Restorations: money.MustParse("4")}
	got, err := g.ComputeRemaining()
	if err != nil {
		t.Fatal(err)
	}
	if got != money.MustParse("14") {
		t.Fatalf("remaining = %s, want 14", got)
	}
}

// TestAvailabilityIsAFactAboutCurrentState pins LG-14a's input: the planner
// cannot infer which lots are still available, so Grant.Available answers it and
// every unavailable shape is covered.
func TestAvailabilityIsAFactAboutCurrentState(t *testing.T) {
	now := at(15)
	cases := []struct {
		name string
		g    Grant
		want bool
	}{
		{"live", Grant{Original: money.MustParse("10")}, true},
		{"future expiry", Grant{Original: money.MustParse("10"), ExpiresAt: ptr(at(20))}, true},
		{"expired", Grant{Original: money.MustParse("10"), ExpiresAt: ptr(at(10))}, false},
		{"expires exactly now", Grant{Original: money.MustParse("10"), ExpiresAt: ptr(now)}, false},
		{"refunded", Grant{Original: money.MustParse("10"), RefundReservation: RefundReservationDone}, false},
		{"fully refunded", Grant{Original: money.MustParse("10"), Refunds: money.MustParse("10")}, false},
		{"fully revoked", Grant{Original: money.MustParse("10"), RevocationAllocations: money.MustParse("10")}, false},
		{"partly revoked", Grant{Original: money.MustParse("10"), RevocationAllocations: money.MustParse("4")}, true},
		// LG-28c: value that left on a merge is debited through its OWN column,
		// never `expiries`, because the money still exists on another subject.
		// ComputeRemaining subtracts merge_transfers_out symmetrically with every
		// other disposal column, and Available skipped it — so a lot whose value
		// had wholly left read as a valid restoration target while a lot wholly
		// refunded or wholly revoked did not. corrections.go and compensation.go
		// use this as the SOLE oracle for restoring value in place.
		{"fully transferred away", Grant{Original: money.MustParse("10"), MergeTransfersOut: money.MustParse("10")}, false},
		// Partly transferred stays available, on the same terms as partly
		// revoked: the lot still holds value of its own to restore into.
		{"partly transferred", Grant{Original: money.MustParse("10"), MergeTransfersOut: money.MustParse("4")}, true},
		// The disposal columns are summed, not compared one at a time. A lot
		// disposed of by TWO mechanisms has an LG-2 remaining of zero while no
		// single column reaches `original` — so a per-column check called it
		// available on the strength of a lot that holds nothing.
		{"revoked and transferred to exactly zero", Grant{
			Original:              money.MustParse("10"),
			RevocationAllocations: money.MustParse("4"),
			MergeTransfersOut:     money.MustParse("6"),
		}, false},
		{"refunded and expired to exactly zero", Grant{
			Original: money.MustParse("10"),
			Refunds:  money.MustParse("7"),
			Expiries: money.MustParse("3"),
		}, false},
		{"disposals that still leave value", Grant{
			Original:              money.MustParse("10"),
			Refunds:               money.MustParse("2"),
			RevocationAllocations: money.MustParse("3"),
			MergeTransfersOut:     money.MustParse("1"),
		}, true},
		// spend_allocations is NOT a disposal: LG-18 restores INTO a spent lot
		// (ADR-0003 example 5 refills g5 after it was fully consumed). Counting
		// spend here would break downward corrections outright.
		{"fully spent is still a restoration target", Grant{
			Original:         money.MustParse("10"),
			SpendAllocations: money.MustParse("10"),
		}, true},
		// LG-24b: a lot whose disposal total does not reduce fails CLOSED. The
		// restoration is redirected to a replacement grant, so the customer keeps
		// the money either way.
		{"overflowing disposal columns fail closed", Grant{
			Original:              money.MustParse("10"),
			Refunds:               money.Amount(math.MaxInt64),
			RevocationAllocations: money.Amount(math.MaxInt64),
		}, false},
		{"a negative disposal column fails closed", Grant{
			Original: money.MustParse("10"),
			Refunds:  -money.MustParse("1"),
		}, false},
	}
	for _, tc := range cases {
		if got := tc.g.Available(now); got != tc.want {
			t.Errorf("%s: Available = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSpendPriorityOrdersPromoBeforePurchased pins the policy LG-10 delegates:
// promotional credit is spent before purchased credit, because purchased credit
// is the only kind the customer paid cash for and the only kind a refund can
// reach. An unknown kind must NOT sort first.
func TestSpendPriorityOrdersPromoBeforePurchased(t *testing.T) {
	if DefaultSpendPriority(GrantPromotional) >= DefaultSpendPriority(GrantPurchased) {
		t.Fatal("promotional credit must be spent before purchased credit")
	}
	if DefaultSpendPriority(GrantKind("something_new")) <= DefaultSpendPriority(GrantPurchased) {
		t.Fatal("an unknown grant kind must not sort ahead of purchased credit")
	}
}

// TestRefundEligibleKinds pins LG-13/LG-14/LG-28d: a restitution, a correction
// credit and a transferred lot are not unused purchases, so no refund window may
// attach to them.
func TestRefundEligibleKinds(t *testing.T) {
	for _, k := range []GrantKind{GrantPurchased, GrantPromotional} {
		if !k.RefundEligibleKind() {
			t.Errorf("%s should be refund-eligible", k)
		}
	}
	for _, k := range []GrantKind{
		GrantCorrectionCredit, GrantDebtRepaymentRestoration, GrantMergeTransfer, GrantManualCredit,
	} {
		if k.RefundEligibleKind() {
			t.Errorf("%s must never carry a refund window", k)
		}
	}
}

func ids(lots []Grant) []string {
	out := make([]string, 0, len(lots))
	for _, l := range lots {
		out = append(out, l.GrantID)
	}
	return out
}
