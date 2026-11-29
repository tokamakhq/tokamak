// Package money is the billing service's money type.
//
// # Why a fixed-point integer and not a decimal library
//
// Storage is numeric(24,12) (ADR-0003 preamble), the wire is decimal strings,
// and neither may ever be a float64. [Amount] is an int64 counting units of
// 1e-12 USD — the exact scale of the storage column — so every value that
// round-trips through Postgres round-trips through Go without a rounding step
// to argue about. A decimal library would add a dependency and a second
// representation for the same number; a scaled int64 is exact by construction
// and its overflow is a checked error rather than a wrapped total.
//
// # The relationship to billingcontract.Amount
//
// The protocol projection in services/contract/billingcontract carries its own
// Amount, documented as micro-USD (1e-6). This package's Amount is the SAME
// underlying int64 at a FINER scale (1e-12), and [Amount.Protocol] converts by
// reinterpretation, not by scaling.
//
// That is sound because every validator this service reuses from the
// projection — the AT-28d money equations, the AT-37h correction algebra, the
// payload-equality comparison — is composed exclusively of comparisons and
// checked additions/subtractions. None of them multiplies, divides, or converts
// to a unit, so none of them can observe the scale. Verified rather than
// assumed: the projection's only scale-dependent code (`microPerUSD`,
// `microPerCent`) is confined to its own amount.go, in the `USD`/`Cents`
// constructors — which this service never calls — and in `String`.
//
// `String` therefore needs its own argument, because it appears in two places:
//
//   - the projection's diagnostic `problem` strings, whose figures WOULD be a
//     million times too large. This service never returns one on the wire (the
//     wire carries the stable protocol code plus a message rendered from THIS
//     package's amounts, see internal/http/errors.go) and labels them in logs
//     as `problem_scaled_1e12` so an operator knows what the numbers are.
//   - `ResolutionPayload.SemanticCore`, the field map ADR-0001 §6 compares for
//     payload equality. That one is SAFE, and for a specific reason: `String`
//     is INJECTIVE over int64. It renders `v/1e6` then `v%1e6` zero-padded to
//     exactly six digits, so the pair determines v uniquely and two DIFFERENT
//     amounts can never render to the same string. Equality of the rendered
//     core is therefore equality of the amounts, whatever unit the rendering
//     claims — and both sides of every comparison go through the same
//     renderer. TestSubMicroDivergenceIsDetected pins the consequence that
//     actually matters: two authorizations differing by ONE unit of 1e-12 are
//     detected as divergent, where a genuinely micro-USD core would have
//     compared them equal and silently picked a winner between two intents.
//
// A micro-USD money type was rejected: a charge for a small request is
// routinely sub-micro-dollar (a 1k-token completion at $0.15/1M is 1.5e-7
// USD), so micro-USD would force either a refusal or an implicit rounding of
// the customer's charge — and plan §4.2 widens the hot usage column to
// numeric(24,12) precisely because sub-micro precision is intended.
//
// # Range
//
// int64 at 1e-12 spans ±9,223,372.036854775807 USD. That comfortably bounds
// every PER-OPERATION amount (an authorization ceiling, a charge, a deposit —
// plan D4 caps a purchase at $25k). It does NOT bound a wallet's lifetime
// aggregates, so those are computed and rendered in SQL `numeric(24,12)`,
// which is exact and unbounded, and never funnelled through this type. Where
// an aggregate does reach Go, [Parse] and [Add] return an explicit error
// rather than wrapping: a wrapped money total is the one arithmetic failure
// that makes an invariant checker report "balanced" on a corrupt wallet.
package money

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"tokamak/contract/billingcontract"
)

// Amount is a signed money value in units of 1e-12 USD.
type Amount int64

// Scale is the number of fraction digits Amount and numeric(24,12) share.
const Scale = 12

// unitsPerUSD is 10^Scale.
const unitsPerUSD int64 = 1_000_000_000_000

// Zero is the additive identity, named so call sites read as money.
const Zero Amount = 0

// Errors are values because every caller here is on a money path and must be
// able to refuse rather than continue with a wrong number.
var (
	// ErrOverflow means an addition or subtraction left the representable
	// range. Never silently wrapped.
	ErrOverflow = errors.New("money: amount arithmetic overflowed")
	// ErrMalformed means the input was not a decimal string at all.
	ErrMalformed = errors.New("money: not a decimal amount")
	// ErrPrecision means the input carried more than Scale fraction digits, so
	// storing it would require rounding the customer's money.
	ErrPrecision = fmt.Errorf("money: more than %d fraction digits", Scale)
	// ErrRange means the input is a well-formed decimal outside the
	// representable range.
	ErrRange = errors.New("money: amount out of representable range")
	// ErrNegative means a non-negative amount was required.
	ErrNegative = errors.New("money: amount must be non-negative")
)

// Parse converts a decimal string to an Amount, exactly or not at all.
//
// Accepted: an optional sign, at least one integer digit, an optional
// fractional part of at most [Scale] digits. Rejected: exponents, thousands
// separators, currency symbols, whitespace inside the number, an empty
// fractional part after the point, and anything needing more than Scale
// digits. There is deliberately no "round to nearest" path — a wire amount
// that cannot be represented exactly is a caller error, not something to
// silently adjust.
func Parse(s string) (Amount, error) {
	if s == "" {
		return 0, ErrMalformed
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
	}
	if intPart == "" || !allDigits(intPart) {
		return 0, ErrMalformed
	}
	if strings.IndexByte(s, '.') >= 0 && (fracPart == "" || !allDigits(fracPart)) {
		return 0, ErrMalformed
	}
	if len(fracPart) > Scale {
		// Trailing zeros beyond the scale are not a precision loss, so accept
		// "1.0000000000000" (13 digits, all zero past 12) while refusing
		// "1.0000000000001".
		for _, c := range fracPart[Scale:] {
			if c != '0' {
				return 0, ErrPrecision
			}
		}
		fracPart = fracPart[:Scale]
	}
	// Accumulated as an UNSIGNED magnitude, because the negative range is one
	// wider than the positive one. Capping the magnitude at MaxInt64 rejected
	// exactly one valid value — the most negative Amount — so `Parse(a.String())`
	// failed for it while String rendered it correctly. A money type whose
	// round trip has a hole is a money type with a value nobody can persist.
	magnitude, err := parseDigitsU(intPart)
	if err != nil {
		return 0, err
	}
	const maxMagnitude = uint64(math.MaxInt64) + 1 // |math.MinInt64|
	if magnitude > maxMagnitude/uint64(unitsPerUSD) {
		return 0, ErrRange
	}
	magnitude *= uint64(unitsPerUSD)
	if fracPart != "" {
		frac, ferr := parseDigitsU(fracPart + strings.Repeat("0", Scale-len(fracPart)))
		if ferr != nil {
			return 0, ferr
		}
		if magnitude > maxMagnitude-frac {
			return 0, ErrRange
		}
		magnitude += frac
	}
	if neg {
		if magnitude == maxMagnitude {
			return Amount(math.MinInt64), nil
		}
		return Amount(-int64(magnitude)), nil
	}
	if magnitude > uint64(math.MaxInt64) {
		return 0, ErrRange
	}
	return Amount(magnitude), nil
}

// MustParse is for fixtures and constants only. It panics, because a wrapped
// or truncated constant would poison every assertion built on it.
func MustParse(s string) Amount {
	a, err := Parse(s)
	if err != nil {
		panic(fmt.Sprintf("money.MustParse(%q): %v", s, err))
	}
	return a
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseDigitsU accumulates an unsigned decimal with an overflow check at every
// step. strconv.ParseUint would do this too, but it would also accept forms
// (leading whitespace, underscores, sign) this grammar deliberately refuses.
//
// The accumulator is uint64 rather than int64 so the magnitude of the most
// negative Amount is representable during parsing; Parse converts back to a
// signed value once it knows the sign.
func parseDigitsU(s string) (uint64, error) {
	var v uint64
	for i := 0; i < len(s); i++ {
		d := uint64(s[i] - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, ErrRange
		}
		v = v*10 + d
	}
	return v, nil
}

// String renders the amount as a signed decimal with exactly [Scale] fraction
// digits — the same textual form Postgres gives numeric(24,12).
//
// A FIXED number of digits, not a trimmed one, because these strings are
// compared for equality in the ADR-0001 §6 semantic core. "1.5" and
// "1.500000000000" are the same money and must not be two different cores, and
// pinning the rendering is cheaper than normalising at every comparison site.
func (a Amount) String() string {
	neg := a < 0
	var u uint64
	if neg {
		// -math.MinInt64 is not representable; go via uint64.
		u = uint64(-(int64(a) + 1)) + 1 //nolint:gosec // G115: a is negative here, so -(a+1) is non-negative and fits uint64
	} else {
		u = uint64(a)
	}
	whole := u / uint64(unitsPerUSD)
	frac := u % uint64(unitsPerUSD)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(formatUint(whole))
	b.WriteByte('.')
	fs := formatUint(frac)
	for i := len(fs); i < Scale; i++ {
		b.WriteByte('0')
	}
	b.WriteString(fs)
	return b.String()
}

func formatUint(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// Add returns a+b, or ErrOverflow. It delegates to the projection's checked
// arithmetic so the two cannot disagree about what overflow means.
func Add(a, b Amount) (Amount, error) {
	sum, err := billingcontract.AddAmount(a.Protocol(), b.Protocol())
	if err != nil {
		return 0, ErrOverflow
	}
	return FromProtocol(sum), nil
}

// Sub returns a-b, or ErrOverflow.
func Sub(a, b Amount) (Amount, error) {
	d, err := billingcontract.SubAmount(a.Protocol(), b.Protocol())
	if err != nil {
		return 0, ErrOverflow
	}
	return FromProtocol(d), nil
}

// Sum adds a slice with an overflow check at every step.
func Sum(xs ...Amount) (Amount, error) {
	var total Amount
	for _, x := range xs {
		var err error
		if total, err = Add(total, x); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// Min returns the smaller of two amounts. Named because
// `min(rated, ceiling)` is a normative expression (AT-28d) and reads better
// than an inline conditional at the call sites that must implement it exactly.
func Min(a, b Amount) Amount {
	if a < b {
		return a
	}
	return b
}

// Max returns the larger of two amounts.
func Max(a, b Amount) Amount {
	if a > b {
		return a
	}
	return b
}

// IsZero, IsPositive and IsNegative exist so sign checks read as money rather
// than as integer comparisons.
func (a Amount) IsZero() bool     { return a == 0 }
func (a Amount) IsPositive() bool { return a > 0 }
func (a Amount) IsNegative() bool { return a < 0 }

// Neg returns -a, or ErrOverflow for the single unrepresentable value.
func (a Amount) Neg() (Amount, error) {
	if a == Amount(math.MinInt64) {
		return 0, ErrOverflow
	}
	return -a, nil
}

// Protocol reinterprets the amount as a billingcontract.Amount so the
// projection's validators can be reused. See the package doc: the conversion
// is a reinterpretation of the same int64 at a finer scale, and it is sound
// because every reused validator is scale-agnostic.
func (a Amount) Protocol() billingcontract.Amount { return billingcontract.Amount(a) }

// FromProtocol is Protocol's inverse.
func FromProtocol(a billingcontract.Amount) Amount { return Amount(a) }
