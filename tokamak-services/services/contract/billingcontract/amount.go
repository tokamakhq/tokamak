package billingcontract

import (
	"errors"
	"math"
	"strconv"
)

// Amount is a fixed-point money value in micro-USD (1e-6 USD). It exists so
// this package can assert the ADR-0003 ledger identity with exact integer
// arithmetic and no third-party decimal dependency.
//
// Production storage is numeric(24,12) (ADR-0003 preamble); the wire contract
// bridges Stripe's integer minor units exactly once at the provider boundary.
// Amount is deliberately NOT the production type — it is the type the contract
// tests reason in. Because it is int64, every aggregation in this package is
// overflow-checked: a wrapped money total is the one arithmetic failure that
// would make an invariant checker report "balanced" on a corrupt wallet.
type Amount int64

const (
	microPerUSD  = 1_000_000
	microPerCent = 10_000

	// MaxAmount and MinAmount bound the representable range.
	MaxAmount Amount = math.MaxInt64
	MinAmount Amount = math.MinInt64
)

// Arithmetic errors. They are values, not panics, because the invariant
// checkers must be able to report overflow as a violation rather than abort.
var (
	ErrAmountOverflow = errors.New("billingcontract: amount arithmetic overflowed int64")
	ErrAmountRange    = errors.New("billingcontract: amount out of representable range")
	ErrAmountNegative = errors.New("billingcontract: amount must be non-negative")
)

// USD builds an Amount from whole dollars. It panics on a value that cannot be
// represented — it is a fixture constructor, and a silently wrapped constant
// would poison every assertion built on it. Use NewUSD at a boundary where the
// input is not a literal.
func USD(dollars int64) Amount {
	a, err := NewUSD(dollars)
	if err != nil {
		panic(err)
	}
	return a
}

// NewUSD is the checked form of USD. The bound is exact: anything whose
// micro-USD product fits in an int64 is accepted.
func NewUSD(dollars int64) (Amount, error) {
	if dollars > math.MaxInt64/microPerUSD || dollars < math.MinInt64/microPerUSD {
		return 0, ErrAmountRange
	}
	return Amount(dollars * microPerUSD), nil
}

// Cents builds an Amount from whole cents. Panics on an unrepresentable value.
func Cents(cents int64) Amount {
	a, err := NewCents(cents)
	if err != nil {
		panic(err)
	}
	return a
}

// NewCents is the checked form of Cents.
func NewCents(cents int64) (Amount, error) {
	if cents > math.MaxInt64/microPerCent || cents < math.MinInt64/microPerCent {
		return 0, ErrAmountRange
	}
	return Amount(cents * microPerCent), nil
}

// AddAmount adds with an overflow check. The test is the standard signed-add
// rule: overflow happened iff both operands share a sign and the result does
// not.
func AddAmount(a, b Amount) (Amount, error) {
	s := a + b
	if (a > 0 && b > 0 && s < a) || (a < 0 && b < 0 && s > a) {
		return 0, ErrAmountOverflow
	}
	return s, nil
}

// SubAmount subtracts with an overflow check.
func SubAmount(a, b Amount) (Amount, error) {
	if b == MinAmount {
		// -MinInt64 is not representable, so the negate-then-add form would
		// itself overflow. a - MinInt64 == a + 2^63, which fits iff a < 0.
		if a >= 0 {
			return 0, ErrAmountOverflow
		}
		return Amount(int64(a) - math.MinInt64), nil
	}
	return AddAmount(a, -b)
}

// SumAmounts adds a slice with an overflow check at every step.
func SumAmounts(xs []Amount) (Amount, error) {
	var total Amount
	for _, x := range xs {
		var err error
		total, err = AddAmount(total, x)
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// String renders the amount as a signed decimal USD string with six fraction
// digits, so a failing assertion is readable.
//
// MinAmount is special-cased: negating math.MinInt64 is undefined in the usual
// abs-then-format shape and would render a positive number for the most
// negative value — precisely the kind of silent sign flip a money type must
// never do.
func (a Amount) String() string {
	if a == MinAmount {
		// |MinInt64| = 9223372036854775808 micro-USD.
		return "-9223372036854.775808"
	}
	neg := a < 0
	v := int64(a)
	if neg {
		v = -v
	}
	s := strconv.FormatInt(v/microPerUSD, 10) + "." + pad6(v%microPerUSD)
	if neg {
		return "-" + s
	}
	return s
}

func pad6(v int64) string {
	s := strconv.FormatInt(v, 10)
	for len(s) < 6 {
		s = "0" + s
	}
	return s
}
