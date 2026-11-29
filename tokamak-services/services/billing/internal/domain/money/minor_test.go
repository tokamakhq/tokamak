package money

import (
	"errors"
	"math"
	"testing"
)

// TestMinorRoundTripIsExact pins the direction that must never lose anything.
//
// Every provider READ takes it — a Stripe `amount_total` is an int64 of cents —
// so a lossy conversion here would be a wrong credit for the whole purchase.
func TestMinorRoundTripIsExact(t *testing.T) {
	for _, minor := range []int64{0, 1, 80, 500, 1455, 2500000, 900_000_000, -1, -2500000} {
		a, err := FromMinor(minor, 2)
		if err != nil {
			t.Fatalf("FromMinor(%d): %v", minor, err)
		}
		back, err := ToMinorExact(a, 2)
		if err != nil {
			t.Fatalf("ToMinorExact(%s): %v", a, err)
		}
		if back != minor {
			t.Errorf("%d round-tripped to %d", minor, back)
		}
	}
}

// TestToMinorExactRefusesSubCentAmounts pins that the WRITE direction refuses
// rather than rounds.
//
// This is the direction a customer gets charged in. A silent conversion here is
// how a charge becomes a number nobody computed, so there is deliberately no
// rounding path — the purchase endpoint requires a cent-aligned principal
// precisely so that this call can be exact.
func TestToMinorExactRefusesSubCentAmounts(t *testing.T) {
	for _, s := range []string{"5.005", "0.000000000001", "1.001", "-2.5010"} {
		a := MustParse(s)
		if _, err := ToMinorExact(a, 2); !errors.Is(err, ErrNotMinorAligned) {
			t.Errorf("ToMinorExact(%s) = %v, want ErrNotMinorAligned", s, err)
		}
		if IsMinorAligned(a, 2) {
			t.Errorf("IsMinorAligned(%s) should be false", s)
		}
	}
	for _, s := range []string{"5.00", "5", "0.01", "-25000.00"} {
		if !IsMinorAligned(MustParse(s), 2) {
			t.Errorf("IsMinorAligned(%s) should be true", s)
		}
	}
}

// TestRoundToMinorModes pins the ONE rounding point.
//
// The half cases are the ones that matter, and both signs are covered. The
// directional modes are defined by DIRECTION ON THE NUMBER LINE — `ceil` is an
// upper bound and `floor` a lower one, the same as SQL's and `math`'s — so the
// negative rows are not symmetric with the positive ones and that asymmetry is
// the property under test.
//
// B3 only ever rounds a fee, which is non-negative, so the negative rows are
// about the NAME being trustworthy for the first schedule that rounds a credit,
// a refund or a downward correction. A `ceil` that returned a value below its
// input would move that money the wrong way, and the name is exactly what a
// finance reviewer would have relied on.
func TestRoundToMinorModes(t *testing.T) {
	cases := []struct {
		amount string
		scale  int
		half   int64
		ceil   int64
		floor  int64
	}{
		{"0.825", 2, 83, 83, 82},   // exact half
		{"0.80025", 2, 80, 81, 80}, // just above a cent
		{"0.8049", 2, 80, 81, 80},
		{"0.805", 2, 81, 81, 80}, // exact half again
		{"0.80", 2, 80, 80, 80},  // already aligned: every mode agrees
		// Negatives. ceil is toward +infinity (the value nearer zero for a
		// negative amount) and floor is toward -infinity (further from zero).
		{"-0.825", 2, -83, -82, -83},
		{"-0.80025", 2, -80, -80, -81},
		{"-0.8049", 2, -80, -80, -81},
		{"-0.805", 2, -81, -80, -81}, // exact half, away from zero
		{"-0.80", 2, -80, -80, -80},  // aligned: no mode may move it
		// The case the review named, at whole-unit scale: for -1.1, ceil is -1
		// and floor is -2. The pre-fix code returned them the other way round.
		{"-1.1", 0, -1, -1, -2},
		{"1.1", 0, 1, 2, 1},
		{"-1.5", 0, -2, -1, -2},
		{"1.5", 0, 2, 2, 1},
		{"-1", 0, -1, -1, -1},
		// Three-decimal currency, so the scale is not silently assumed to be 2.
		{"-0.0015", 3, -2, -1, -2},
		{"0.0015", 3, 2, 2, 1},
	}
	for _, tc := range cases {
		a := MustParse(tc.amount)
		for mode, want := range map[RoundingMode]int64{
			RoundHalfUp: tc.half, RoundCeil: tc.ceil, RoundFloor: tc.floor,
		} {
			got, err := RoundToMinor(a, tc.scale, mode)
			if err != nil {
				t.Fatalf("%s %s: %v", tc.amount, mode, err)
			}
			if got != want {
				t.Errorf("RoundToMinor(%s, scale %d, %s) = %d, want %d",
					tc.amount, tc.scale, mode, got, want)
			}
		}
	}
}

// TestCeilAndFloorBracketTheInput is the property the two directional modes are
// NAMED after, asserted rather than transcribed.
//
// floor(x) <= x <= ceil(x) in minor units, for every sign, and the two differ
// by exactly one minor unit unless x was already aligned. A table of expected
// integers can be transcribed wrongly in both the code and the test; this
// cannot, because it re-derives the bound from the input.
func TestCeilAndFloorBracketTheInput(t *testing.T) {
	for _, scale := range []int{0, 2, 3} {
		for _, amount := range []string{
			"0", "1.1", "-1.1", "0.825", "-0.825", "12.345", "-12.345",
			"0.000000000001", "-0.000000000001", "25000", "-25000",
		} {
			a := MustParse(amount)
			ceil, err := RoundToMinor(a, scale, RoundCeil)
			if err != nil {
				t.Fatalf("ceil(%s, %d): %v", amount, scale, err)
			}
			floor, err := RoundToMinor(a, scale, RoundFloor)
			if err != nil {
				t.Fatalf("floor(%s, %d): %v", amount, scale, err)
			}
			ceilAmount, err := FromMinor(ceil, scale)
			if err != nil {
				t.Fatalf("FromMinor(%d, %d): %v", ceil, scale, err)
			}
			floorAmount, err := FromMinor(floor, scale)
			if err != nil {
				t.Fatalf("FromMinor(%d, %d): %v", floor, scale, err)
			}
			if ceilAmount < a {
				t.Errorf("ceil(%s, scale %d) = %s, which is BELOW its input",
					amount, scale, ceilAmount)
			}
			if floorAmount > a {
				t.Errorf("floor(%s, scale %d) = %s, which is ABOVE its input",
					amount, scale, floorAmount)
			}
			aligned := IsMinorAligned(a, scale)
			if aligned && ceil != floor {
				t.Errorf("an aligned amount (%s, scale %d) must not move: ceil %d, floor %d",
					amount, scale, ceil, floor)
			}
			if !aligned && ceil-floor != 1 {
				t.Errorf("ceil(%s, scale %d) - floor = %d, want exactly 1 minor unit",
					amount, scale, ceil-floor)
			}
			// half_up always lands on one of the two brackets, whichever is
			// nearer, so it can never escape them.
			half, err := RoundToMinor(a, scale, RoundHalfUp)
			if err != nil {
				t.Fatalf("half_up(%s, %d): %v", amount, scale, err)
			}
			if half != ceil && half != floor {
				t.Errorf("half_up(%s, scale %d) = %d, outside [floor %d, ceil %d]",
					amount, scale, half, floor, ceil)
			}
		}
	}
}

// TestRoundToMinorRefusesAnUnknownMode pins the fail-closed behaviour. A mode
// this binary does not implement means the database holds a policy it cannot
// price against, and rounding it "somehow" would charge every customer
// something finance did not ratify.
func TestRoundToMinorRefusesAnUnknownMode(t *testing.T) {
	if _, err := RoundToMinor(MustParse("0.825"), 2, RoundingMode("bankers")); err == nil {
		t.Fatal("an unknown rounding mode must be refused")
	}
	for _, m := range []RoundingMode{RoundHalfUp, RoundCeil, RoundFloor} {
		if !m.Valid() {
			t.Errorf("%s should be valid", m)
		}
	}
	if RoundingMode("").Valid() {
		t.Error("the empty mode must not be valid: an unset column is not a default")
	}
}

// TestUnsupportedScaleIsRefused pins that the scale is validated rather than
// assumed. A scale beyond Scale could not be represented in an Amount at all.
func TestUnsupportedScaleIsRefused(t *testing.T) {
	for _, scale := range []int{-1, 7, 13, 100} {
		if _, err := FromMinor(1, scale); !errors.Is(err, ErrScaleUnsupported) {
			t.Errorf("FromMinor at scale %d = %v, want ErrScaleUnsupported", scale, err)
		}
		if _, err := ToMinorExact(1, scale); !errors.Is(err, ErrScaleUnsupported) {
			t.Errorf("ToMinorExact at scale %d = %v, want ErrScaleUnsupported", scale, err)
		}
	}
}

// TestFromMinorRefusesRatherThanWraps pins the overflow check.
//
// At scale 2 the multiplier is 1e10, so a minor amount above ~9.2e8 cents
// ($9.2M) leaves the range. A wrapped total is the one arithmetic failure that
// makes an invariant checker report "balanced" on a corrupt wallet, so this must
// be an error and not a large negative number.
func TestFromMinorRefusesRatherThanWraps(t *testing.T) {
	for _, minor := range []int64{1e10, math.MaxInt64, math.MinInt64} {
		if _, err := FromMinor(minor, 2); !errors.Is(err, ErrRange) {
			t.Errorf("FromMinor(%d) = %v, want ErrRange", minor, err)
		}
	}
	// One cent below the ceiling still works, so the check is a boundary and not
	// a blanket refusal.
	if _, err := FromMinor(922_337_203, 2); err != nil {
		t.Errorf("FromMinor near the ceiling should succeed: %v", err)
	}
}
