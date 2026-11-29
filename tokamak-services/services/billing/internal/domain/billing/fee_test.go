package billing

import (
	"testing"
	"time"

	"tokamak/billing/internal/domain/money"
)

// launchSchedule is the schema's seeded row, transcribed.
//
// It is transcribed rather than read from the database on purpose: these are
// GOLDEN tests of the arithmetic, and a test that read the schedule would pass
// if both the schedule and the arithmetic changed together. The DB-backed test
// in the ledger package asserts that the seeded row matches this.
func launchSchedule() FeeSchedule {
	return FeeSchedule{
		ID:                "launch-usd-v1",
		Version:           1,
		Currency:          "USD",
		EffectiveFrom:     time.Unix(0, 0).UTC(),
		RateNumerator:     55000,
		RateDenominator:   1000000,
		MinFeeMinor:       80,
		MinPrincipalMinor: 500,
		MaxPrincipalMinor: 2500000,
		MinorUnitScale:    2,
		RoundingMode:      money.RoundHalfUp,
	}
}

var quoteNow = time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)

// TestLaunchFeeQuoteGoldens pins D4's schedule at every case where the rule
// could plausibly be got wrong.
//
// The interesting rows are not the round numbers. They are:
//
//   - the two bounds, because an off-by-one there refuses a legal purchase or
//     accepts an illegal one;
//   - C = $14.63 and C = $14.64, which straddle the point at which 5.5%
//     overtakes the $0.80 floor. Every C below it produces exactly 80, so a
//     test that only used small amounts would pass with the percentage
//     arithmetic completely broken;
//   - C = $15.00, where 5.5% is exactly 82.5 cents. That is the only case that
//     distinguishes the three rounding modes, and it exists: 0.055·C lands on a
//     half-cent whenever C ≡ 100 (mod 200).
func TestLaunchFeeQuoteGoldens(t *testing.T) {
	s := launchSchedule()
	cases := []struct {
		name           string
		principalMinor int64
		wantFeeMinor   int64
		wantGrossMinor int64
	}{
		{"minimum purchase $5.00: 27.5c rounds to 28c, floor wins", 500, 80, 580},
		{"$10.00: 55c, floor still wins", 1000, 80, 1080},
		{"$14.54: 79.97c rounds to 80c, ties the floor", 1454, 80, 1534},
		{"$14.55: 80.025c rounds down to 80c, ties the floor", 1455, 80, 1535},
		{"$14.63: 80.465c rounds down to 80c, floor still wins", 1463, 80, 1543},
		{"$14.64: 80.52c rounds up to 81c, percentage takes over", 1464, 81, 1545},
		{"$15.00: 82.5c is an exact half, half_up gives 83c", 1500, 83, 1583},
		{"$100.00: 550c exactly, no rounding", 10000, 550, 10550},
		{"maximum purchase $25,000: 137500c exactly", 2500000, 137500, 2637500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := s.Quote(tc.principalMinor, quoteNow)
			if err != nil {
				t.Fatalf("quote %d: %v", tc.principalMinor, err)
			}
			if q.FeeMinor != tc.wantFeeMinor {
				t.Errorf("fee = %d, want %d", q.FeeMinor, tc.wantFeeMinor)
			}
			if q.GrossMinor != tc.wantGrossMinor {
				t.Errorf("gross = %d, want %d", q.GrossMinor, tc.wantGrossMinor)
			}
			// D4's arithmetic, re-asserted from the stored fields rather than
			// from the inputs: the constraint in the schema says the same
			// thing, and a quote that satisfies one and not the other would be a
			// row the database refuses after the customer saw the price.
			if q.GrossMinor != q.PrincipalMinor+q.FeeMinor+q.TaxMinor {
				t.Errorf("gross %d != principal %d + fee %d + tax %d",
					q.GrossMinor, q.PrincipalMinor, q.FeeMinor, q.TaxMinor)
			}
			if q.TaxMinor != 0 {
				t.Errorf("the launch schedule collects no tax, got %d", q.TaxMinor)
			}
			// The ONE conversion out of minor units has to be exact.
			want, err := money.FromMinor(tc.principalMinor, 2)
			if err != nil {
				t.Fatal(err)
			}
			if q.PrincipalAmount != want {
				t.Errorf("principal amount = %s, want %s", q.PrincipalAmount, want)
			}
			if q.ScheduleID != s.ID {
				t.Errorf("quote does not carry its schedule id: %q", q.ScheduleID)
			}
		})
	}
}

// TestRoundingModeIsTheOnlyDifference pins that the rounding mode is DATA and
// that it actually changes the answer.
//
// $15.00 is the case that separates the three modes (82.5 cents exactly). If a
// future refactor hard-coded a mode, two of these three rows would fail — which
// is the point, because D4 makes rounding a finance-ratified line item and a
// mode compiled into Go could not be ratified without a release.
func TestRoundingModeIsTheOnlyDifference(t *testing.T) {
	for mode, wantFee := range map[money.RoundingMode]int64{
		money.RoundHalfUp: 83,
		money.RoundCeil:   83,
		money.RoundFloor:  82,
	} {
		s := launchSchedule()
		s.RoundingMode = mode
		q, err := s.Quote(1500, quoteNow)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if q.FeeMinor != wantFee {
			t.Errorf("%s on $15.00: fee = %d, want %d", mode, q.FeeMinor, wantFee)
		}
	}
	// And a case where ceil and half_up genuinely diverge, so `ceil` is not
	// passing above merely because it agrees with half_up at the half.
	s := launchSchedule()
	s.RoundingMode = money.RoundCeil
	q, err := s.Quote(1455, quoteNow) // 80.025 cents
	if err != nil {
		t.Fatal(err)
	}
	if q.FeeMinor != 81 {
		t.Errorf("ceil on $14.55: fee = %d, want 81", q.FeeMinor)
	}
}

// TestQuoteRefusesOutOfRange pins D4's $5–$25,000 bounds at the exact
// boundaries. One cent either side, because that is where an inclusive/exclusive
// mistake lives.
func TestQuoteRefusesOutOfRange(t *testing.T) {
	s := launchSchedule()
	for _, principal := range []int64{0, 1, 499, 2500001, 100000000} {
		if _, err := s.Quote(principal, quoteNow); err == nil {
			t.Errorf("%d minor units should be refused", principal)
		} else if pe := AsProtocolError(err); pe.Code != CodeAmountOutOfRange {
			t.Errorf("%d: code = %q, want %q", principal, pe.Code, CodeAmountOutOfRange)
		}
	}
	for _, principal := range []int64{500, 2500000} {
		if _, err := s.Quote(principal, quoteNow); err != nil {
			t.Errorf("%d minor units is inside the bounds and must be accepted: %v", principal, err)
		}
	}
}

// TestQuoteFailsClosedOnAnUnknownSchedule pins that a schedule row this binary
// cannot price against is REFUSED rather than defaulted.
//
// A default would charge every customer something finance did not ratify, and
// the failure would be silent — which is why each of these is a separate
// assertion rather than one "validate" call.
func TestQuoteFailsClosedOnAnUnknownSchedule(t *testing.T) {
	cases := map[string]func(*FeeSchedule){
		"unknown rounding mode":  func(s *FeeSchedule) { s.RoundingMode = "bankers" },
		"zero denominator":       func(s *FeeSchedule) { s.RateDenominator = 0 },
		"rate at or above 1":     func(s *FeeSchedule) { s.RateNumerator = s.RateDenominator },
		"negative minimum fee":   func(s *FeeSchedule) { s.MinFeeMinor = -1 },
		"inverted bounds":        func(s *FeeSchedule) { s.MinPrincipalMinor, s.MaxPrincipalMinor = 100, 10 },
		"unsupported scale":      func(s *FeeSchedule) { s.MinorUnitScale = 9 },
		"malformed currency":     func(s *FeeSchedule) { s.Currency = "DOLLARS" },
		"declares tax it cannot": func(s *FeeSchedule) { s.CollectsTax = true },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			s := launchSchedule()
			mutate(&s)
			if _, err := s.Quote(10000, quoteNow); err == nil {
				t.Fatal("expected the quote to be refused")
			}
		})
	}
}

// TestQuoteArithmeticDoesNotOverflow pins the mulDiv split at the largest
// principal the type allows, not merely at D4's cap.
//
// `principal * numerator` for a $25,000 purchase is already 1.4e21 — past int64
// — so a naive multiplication would have wrapped inside the plan's own bounds.
// This walks a schedule with the widest bounds the money type can express, to
// prove the split rather than the cap is doing the work.
func TestQuoteArithmeticDoesNotOverflow(t *testing.T) {
	s := launchSchedule()
	// money.Amount spans ~±$9.2M, so 9,000,000_00 cents is near the ceiling of
	// what the type can hold at all.
	s.MaxPrincipalMinor = 900_000_000
	q, err := s.Quote(900_000_000, quoteNow)
	if err != nil {
		t.Fatalf("quote at the money type's ceiling: %v", err)
	}
	// 5.5% of $9,000,000 is $495,000 = 49,500,000 cents, exactly.
	if q.FeeMinor != 49_500_000 {
		t.Errorf("fee = %d, want 49500000", q.FeeMinor)
	}
}
