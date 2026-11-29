package money

import (
	"errors"
	"math"
)

// The provider bridge.
//
// Stripe speaks integer minor units — cents for USD — and this service speaks
// [Amount], an int64 at 1e-12. Plan §4.2 fixes where the two meet: "Stripe's
// integer minor units are bridged exactly once, at the provider boundary". This
// file is that boundary, and it is the ONLY place in the service that converts
// between the two, so there is exactly one conversion to review and exactly one
// place a rounding decision can hide.
//
// The asymmetry is deliberate:
//
//   - minor → Amount is EXACT and cannot fail except on overflow. A cent is
//     10^10 units of 1e-12, so the conversion is a multiplication.
//   - Amount → minor is LOSSY in general and therefore refuses rather than
//     rounds ([ToMinorExact]). The one caller that legitimately needs to round
//     a computed fee says so at the call site, with an explicit mode
//     ([RoundToMinor]).
//
// There is deliberately no `ToMinor(a)` that rounds silently. A silent
// Amount→cents conversion is how a customer gets charged a number nobody
// computed.

var (
	// ErrNotMinorAligned means an amount carries fractions of a minor unit, so
	// converting it to the provider's integer would change the money.
	ErrNotMinorAligned = errors.New("money: amount is not aligned to the currency's minor unit")
	// ErrScaleUnsupported means the requested minor-unit scale is outside the
	// range this bridge can represent exactly.
	ErrScaleUnsupported = errors.New("money: unsupported minor-unit scale")
)

// RoundingMode names how a fractional minor unit is resolved. The mode is DATA
// (a `fee_schedules` column, plan D4), never a compiled-in default: D4 makes
// rounding a finance-ratified line item, and a mode baked into Go could not be
// ratified without a release.
type RoundingMode string

const (
	// RoundHalfUp is conventional commercial rounding: a remainder of exactly
	// half a minor unit goes AWAY FROM ZERO. The launch schedule's value, and
	// the rule Postgres's own `round(numeric)` applies — which is what keeps a
	// finance spreadsheet's recomputation agreeing with the ledger.
	RoundHalfUp RoundingMode = "half_up"
	// RoundCeil rounds toward +INFINITY, exactly like SQL `ceil()` and
	// [math.Ceil]: 0.001 → 0.01 and -1.1 → -1.
	RoundCeil RoundingMode = "ceil"
	// RoundFloor rounds toward -INFINITY, exactly like SQL `floor()`: 0.009 → 0
	// and -1.1 → -2.
	RoundFloor RoundingMode = "floor"
)

// The two directional modes are defined by DIRECTION ON THE NUMBER LINE, which
// is what their names mean everywhere else — in SQL, in `math`, and in the
// spreadsheet a finance reviewer checks a schedule against.
//
// An earlier version defined them by MAGNITUDE (away from / toward zero). For
// the only quantity this bridge rounds today — a fee, non-negative by
// construction — the two readings coincide, so nothing was mispriced. They
// diverge on negatives, and there the magnitude reading is actively wrong:
// `ceil(-1.1)` returned -2, which is BELOW -1.1, so a mode named after an
// upper bound produced a lower one. A schedule that ever rounds a credit, a
// refund or a negative correction would then move money the wrong way, and the
// name is precisely what a reviewer would have trusted.
//
// `half_up` keeps the away-from-zero reading of the half, because that is what
// commercial half-up rounding means and what SQL `round()` does. The two are
// separate decisions and only the directional pair changed.

// Valid reports whether the mode is one this bridge implements. A schedule row
// carrying an unknown mode must fail closed rather than fall back to a default,
// because the fallback would silently price every purchase differently from what
// finance ratified.
func (m RoundingMode) Valid() bool {
	switch m {
	case RoundHalfUp, RoundCeil, RoundFloor:
		return true
	}
	return false
}

// maxMinorScale bounds the supported minor-unit scale. [Scale] is 12, so a
// scale beyond it could not be represented in an Amount at all; 6 is well past
// every ISO-4217 currency (the largest real exponent is 3) and leaves six
// decimal digits of headroom below an Amount unit.
const maxMinorScale = 6

// unitsPerMinor returns how many Amount units make one minor unit at `scale`.
func unitsPerMinor(scale int) (int64, error) {
	if scale < 0 || scale > maxMinorScale {
		return 0, ErrScaleUnsupported
	}
	v := int64(1)
	for i := 0; i < Scale-scale; i++ {
		v *= 10
	}
	return v, nil
}

// FromMinor converts an integer minor-unit amount to an exact Amount.
//
// This is the direction every provider READ takes: a Stripe `amount_total` is
// an int64 of cents, and turning it into ledger money must not lose anything.
func FromMinor(minor int64, scale int) (Amount, error) {
	per, err := unitsPerMinor(scale)
	if err != nil {
		return 0, err
	}
	if minor != 0 {
		// Checked rather than assumed: at scale 2 the multiplier is 1e10, so a
		// minor amount above ~9.2e8 cents ($9.2M) overflows. That is above the
		// $25k purchase cap, but the check is what makes the bound a refusal
		// instead of a wrapped total.
		if minor > math.MaxInt64/per || minor < math.MinInt64/per {
			return 0, ErrRange
		}
	}
	return Amount(minor * per), nil
}

// ToMinorExact converts an Amount to integer minor units, or refuses.
//
// It refuses on anything that would need rounding, which is the point: this is
// the direction a provider WRITE takes, and a write is the moment a customer is
// charged. An amount that is not minor-aligned at this boundary is a bug
// upstream — the purchase endpoint requires a cent-aligned principal (plan D4)
// precisely so that this conversion can be exact.
func ToMinorExact(a Amount, scale int) (int64, error) {
	per, err := unitsPerMinor(scale)
	if err != nil {
		return 0, err
	}
	if int64(a)%per != 0 {
		return 0, ErrNotMinorAligned
	}
	return int64(a) / per, nil
}

// IsMinorAligned reports whether the amount can be expressed exactly in the
// currency's minor units. Used by the request validator so a misaligned amount
// is a 422 naming the rule rather than a refusal deep in the Stripe bridge.
func IsMinorAligned(a Amount, scale int) bool {
	per, err := unitsPerMinor(scale)
	if err != nil {
		return false
	}
	return int64(a)%per == 0
}

// RoundToMinor resolves a fractional Amount to integer minor units under an
// explicit mode. It is the ONE rounding point plan §4.5 asks for.
//
// Its only caller is the fee computation: `rate · C` is fractional in cents for
// most C (5.5% of $14.55 is 80.025 cents), so a mode has to be chosen and it
// has to be visible. Nothing else in the service rounds money.
func RoundToMinor(a Amount, scale int, mode RoundingMode) (int64, error) {
	if !mode.Valid() {
		return 0, errors.New("money: unknown rounding mode " + string(mode))
	}
	per, err := unitsPerMinor(scale)
	if err != nil {
		return 0, err
	}
	q, r := int64(a)/per, int64(a)%per
	if r == 0 {
		// Already aligned. Every mode agrees, including on a negative amount —
		// which is why the sign handling below only has to reason about a real
		// remainder.
		return q, nil
	}
	// Go's integer division truncates TOWARD ZERO, so `q` is the magnitude-floor
	// of `a` and `r` carries the sign of `a`. Concretely, for a = -1.1 at scale
	// 0: q = -1 and r = -0.1. So `q` is the value nearer +infinity for a
	// negative amount and nearer -infinity for a positive one, and each named
	// direction is either "keep q" or "step q by one".
	negative := r < 0
	// magnitude of the remainder, for the half comparison. |r| < per <= 1e12, so
	// the negation cannot overflow.
	mag := r
	if negative {
		mag = -mag
	}
	toPlusInfinity := func() (int64, error) {
		if negative {
			return q, nil // truncation already rounded up
		}
		if q == math.MaxInt64 {
			return 0, ErrOverflow
		}
		return q + 1, nil
	}
	toMinusInfinity := func() (int64, error) {
		if !negative {
			return q, nil // truncation already rounded down
		}
		if q == math.MinInt64 {
			return 0, ErrOverflow
		}
		return q - 1, nil
	}
	switch mode {
	case RoundHalfUp:
		// `2*mag >= per` written without the multiplication, so a large
		// remainder cannot overflow the comparison. mag < per and per <= 1e12,
		// so 2*mag would in fact fit — but writing it this way means the check
		// stays correct if maxMinorScale ever changes.
		if mag < per-mag {
			return q, nil // nearer to zero: truncation is the nearest value
		}
		// A half or more, resolved AWAY FROM ZERO.
		if negative {
			return toMinusInfinity()
		}
		return toPlusInfinity()
	case RoundCeil:
		return toPlusInfinity()
	case RoundFloor:
		return toMinusInfinity()
	}
	// Unreachable: mode.Valid() was checked above.
	return 0, errors.New("money: unknown rounding mode " + string(mode))
}
