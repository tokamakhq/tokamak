package billingcontract

import (
	"math"
	"testing"
)

// TestAmountRangeIsExact pins the constructor bounds. The bound must be exact,
// not conservative: a needlessly strict limit rejects legitimate ledger totals,
// and a loose one wraps a money constant silently.
func TestAmountRangeIsExact(t *testing.T) {
	maxUSD := int64(math.MaxInt64 / microPerUSD)
	if _, err := NewUSD(maxUSD); err != nil {
		t.Errorf("NewUSD(%d) rejected the largest representable dollar value: %v", maxUSD, err)
	}
	if _, err := NewUSD(maxUSD + 1); err == nil {
		t.Errorf("NewUSD(%d) accepted an unrepresentable value", maxUSD+1)
	}
	minUSD := int64(math.MinInt64 / microPerUSD)
	if _, err := NewUSD(minUSD); err != nil {
		t.Errorf("NewUSD(%d) rejected the smallest representable dollar value: %v", minUSD, err)
	}
	if _, err := NewUSD(minUSD - 1); err == nil {
		t.Errorf("NewUSD(%d) accepted an unrepresentable value", minUSD-1)
	}

	maxCents := int64(math.MaxInt64 / microPerCent)
	if _, err := NewCents(maxCents); err != nil {
		t.Errorf("NewCents(%d) rejected the largest representable value: %v", maxCents, err)
	}
	if _, err := NewCents(maxCents + 1); err == nil {
		t.Error("NewCents accepted an unrepresentable value")
	}
}

// TestAmountStringHandlesMinInt64 pins the sign-flip bug an abs-then-format
// implementation has: negating math.MinInt64 wraps back to itself, so a naive
// String() renders the most negative amount as a positive number.
func TestAmountStringHandlesMinInt64(t *testing.T) {
	got := MinAmount.String()
	if got[0] != '-' {
		t.Fatalf("MinAmount.String() = %q, which is not negative", got)
	}
	if want := "-9223372036854.775808"; got != want {
		t.Fatalf("MinAmount.String() = %q, want %q", got, want)
	}
	if MaxAmount.String() != "9223372036854.775807" {
		t.Fatalf("MaxAmount.String() = %q", MaxAmount.String())
	}
	if USD(-1).String() != "-1.000000" {
		t.Fatalf("USD(-1).String() = %q", USD(-1).String())
	}
	if Cents(1).String() != "0.010000" {
		t.Fatalf("Cents(1).String() = %q", Cents(1).String())
	}
}

// TestCheckedArithmeticRejectsOverflow is the property behind every aggregation
// in this package: a wrapped total is the one failure that would make the
// invariant checker report "balanced" on a corrupt wallet.
func TestCheckedArithmeticRejectsOverflow(t *testing.T) {
	if _, err := AddAmount(MaxAmount, 1); err == nil {
		t.Error("AddAmount(MaxAmount, 1) did not report overflow")
	}
	if _, err := AddAmount(MinAmount, -1); err == nil {
		t.Error("AddAmount(MinAmount, -1) did not report overflow")
	}
	if got, err := AddAmount(MaxAmount, MinAmount); err != nil || got != -1 {
		t.Errorf("AddAmount(Max, Min) = %v, %v; want -1, nil", got, err)
	}

	if _, err := SubAmount(MinAmount, 1); err == nil {
		t.Error("SubAmount(MinAmount, 1) did not report overflow")
	}
	if _, err := SubAmount(0, MinAmount); err == nil {
		t.Error("SubAmount(0, MinAmount) did not report overflow")
	}
	// a - MinInt64 fits exactly when a < 0.
	if got, err := SubAmount(-1, MinAmount); err != nil || got != MaxAmount {
		t.Errorf("SubAmount(-1, MinAmount) = %v, %v; want MaxAmount, nil", got, err)
	}

	if _, err := SumAmounts([]Amount{MaxAmount, MaxAmount}); err == nil {
		t.Error("SumAmounts did not report overflow")
	}
	if got, err := SumAmounts(nil); err != nil || got != 0 {
		t.Errorf("SumAmounts(nil) = %v, %v; want 0, nil", got, err)
	}
	if got, err := SumAmounts([]Amount{USD(1), USD(2), USD(-3)}); err != nil || got != 0 {
		t.Errorf("SumAmounts = %v, %v; want 0, nil", got, err)
	}
}

// TestSubCentFixtures exercises sub-cent precision alongside the whole-dollar
// amounts the worked examples use. Per-token pricing produces amounts far below
// a cent, so an implementation only ever tested on round dollars has never
// exercised its aggregation at the scale it will actually run at.
//
// SCOPE, stated honestly: [Amount] is SIX-decimal micro-USD, so this exercises
// six-decimal precision — not the numeric(24,12) of ADR-0003. An earlier
// version of this test claimed 12-decimal coverage, which the type cannot
// represent; the claim was wrong, not the test. Twelve-decimal behaviour
// (rounding mode, half-way cases, accumulation over millions of rows) belongs
// to B2's decimal type and MUST be tested there — see the TODO below. Asserting
// it here against a six-decimal type would be theatre.
func TestSubCentFixtures(t *testing.T) {
	// One micro-USD is the smallest unit this projection represents.
	if Micro := Amount(1); Micro.String() != "0.000001" {
		t.Fatalf("one micro-USD renders as %q", Micro.String())
	}

	// A realistic per-token charge: 1,234 micro-USD = $0.001234.
	charge := Amount(1_234)
	if charge.String() != "0.001234" {
		t.Fatalf("sub-cent charge renders as %q", charge.String())
	}

	// Sub-cent amounts must aggregate exactly, with no drift: a thousand
	// identical fractional charges sum to precisely a thousand times one.
	many := make([]Amount, 1000)
	for i := range many {
		many[i] = charge
	}
	total, err := SumAmounts(many)
	if err != nil {
		t.Fatalf("summing sub-cent charges failed: %v", err)
	}
	if total != Amount(1_234_000) || total.String() != "1.234000" {
		t.Fatalf("1000 x %s = %s, want 1.234000", charge, total)
	}

	// The ledger identity must hold on a wallet built entirely from sub-cent
	// movements — the realistic shape for inference spend.
	w := WalletSnapshot{
		Lots: []GrantLot{{
			ID: "g", Original: Amount(10_000), SpendAllocations: Amount(1_234),
		}},
		Effects: []Effect{
			{EffectDepositCredit, "dep", Amount(10_000)},
			{EffectSpendCapture, "ce", -Amount(1_234)},
		},
	}
	assertBalanced(t, "sub-cent wallet", w)
	if got := w.Lots[0].RemainingOrZero(); got != Amount(8_766) {
		t.Fatalf("sub-cent remaining = %s, want 0.008766", got)
	}
}

// TODO(B2): the production money type is numeric(24,12) (ADR-0003 preamble).
// Its twelve-decimal behaviour — rounding mode, half-way cases, and drift over
// millions of accumulated rows — cannot be exercised through [Amount], which is
// six-decimal micro-USD. B2 MUST add an equivalent suite against the real
// decimal type, reusing the worked-example numbers in ledger_test.go as the
// oracle and adding half-way cases at the twelfth decimal place.
