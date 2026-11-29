package billing

import (
	"net/http"
	"time"

	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// FeeSchedule is one versioned, effective-dated fee policy (plan D4, LG-27).
//
// Every number that decides what a customer pays lives here as DATA, including
// the rounding mode. D4 makes the fee schedule and its rounding
// finance-ratified line items, so a change has to be expressible as a new row
// rather than a release — and a quote has to be re-derivable from the exact row
// that produced it, which is why a deposit stores the schedule id beside the
// computed figures.
type FeeSchedule struct {
	ID       string
	Version  int
	Currency string
	// AppliesTo is the schedule's TIER (P2): `any`, `personal` or
	// `organization`. Empty reads as `any` for a row written before the column
	// existed.
	AppliesTo string

	EffectiveFrom time.Time
	// EffectiveTo is the exclusive end of the window; nil is the open-ended
	// current schedule (at most one per currency).
	EffectiveTo *time.Time

	// RateNumerator and RateDenominator express the percentage as an exact
	// rational rather than a float.
	//
	// 5.5% arrives from the database as the decimal string "0.055000", and it is
	// held as 55000/1000000 — never as 0.055 in a float64, and never as an
	// integer number of basis points. Both alternatives lose: a float cannot
	// represent 0.055 exactly, so `rate * C` would be off by a fraction of a
	// cent that rounding sometimes turns into a whole cent; basis points cannot
	// represent a rate finance might state as 5.45% without rounding the RATE,
	// which changes every fee rather than one.
	//
	// With a rational, `fee = C * num / den` is one integer multiplication and
	// one integer division, and the remainder is exactly the quantity
	// [money.RoundToMinor] resolves.
	RateNumerator   int64
	RateDenominator int64

	MinFeeMinor       int64
	MinPrincipalMinor int64
	MaxPrincipalMinor int64
	MinorUnitScale    int
	RoundingMode      money.RoundingMode
	CollectsTax       bool
}

// FeeQuote is the snapshot a deposit stores. Every field is persisted, because
// re-deriving any of them later would mean re-rating a purchase the customer
// already agreed to.
type FeeQuote struct {
	ScheduleID string
	Currency   string
	// PrincipalMinor is C: the cent-aligned credit the customer buys.
	PrincipalMinor int64
	FeeMinor       int64
	// TaxMinor is 0 under every launch schedule. It is part of the quote rather
	// than a comment because the settlement command reconciles `gross_minor`
	// against Stripe's `amount_total`, and Stripe puts tax in that total.
	TaxMinor int64
	// GrossMinor is what Stripe charges: principal + fee + tax (D4).
	GrossMinor int64
	// PrincipalAmount is the ledger's view of C — the ONE conversion out of
	// minor units, made here and never repeated.
	PrincipalAmount money.Amount
	MinorUnitScale  int
	QuotedAt        time.Time
}

// Deposit-side protocol codes. The authorization codes come from the projection
// (billingcontract.Code*); these are B3's own.
const (
	CodeAmountOutOfRange     = "deposit_amount_out_of_range"
	CodeAmountNotCentAligned = "deposit_amount_not_cent_aligned"
	CodeNoFeeSchedule        = "no_fee_schedule"
	CodePurchaseKeyConflict  = "purchase_key_conflict"
	CodeDepositNotFound      = "deposit_not_found"
	CodeDepositTerminal      = "deposit_already_terminal"
	CodeProviderUnavailable  = "payment_provider_unavailable"
	CodeVerificationFailed   = "provider_payment_verification_failed"
	CodeInvalidCapability    = "invalid_capability_token"
	// CodeOperatorReview is a deposit the machine deliberately stops driving.
	// It is not a failure of the provider and not a failure of ours — it is a
	// state where the safe automatic action is "none", and the recovery is a
	// human with the ops surface.
	CodeOperatorReview = "deposit_requires_operator_review"
)

// Quote computes the fee for a principal under this schedule.
//
// The whole D4 rule in one place: C must be inside the bounds and aligned to the
// currency's minor unit, and `fee = max(rate·C, min_fee)` with the fractional
// part of `rate·C` resolved by the schedule's own rounding mode.
//
// The ORDER of round-then-max matters and is not arbitrary. Rounding first and
// taking the max second means the floor is compared against a real charge; the
// other order would compare against a fraction of a cent and could then round
// the FLOOR itself, producing a fee below the ratified minimum. At the launch
// numbers the two agree everywhere, which is exactly why the order has to be
// pinned by a test rather than left to whoever edits this next.
func (s FeeSchedule) Quote(principalMinor int64, now time.Time) (FeeQuote, error) {
	if err := s.Validate(); err != nil {
		return FeeQuote{}, err
	}
	if principalMinor < s.MinPrincipalMinor || principalMinor > s.MaxPrincipalMinor {
		return FeeQuote{}, &ProtocolError{
			Code: CodeAmountOutOfRange, Status: http.StatusUnprocessableEntity,
			Message: "a purchase must be between " +
				renderMinor(s.MinPrincipalMinor, s.MinorUnitScale) + " and " +
				renderMinor(s.MaxPrincipalMinor, s.MinorUnitScale) + " " + s.Currency,
			Rule: "D4", Alert: billingcontract.AlertNone, NoStore: true,
		}
	}

	// rate·C as an exact rational in Amount units, so the remainder the rounding
	// mode resolves is the true one rather than one a float already mangled.
	//
	// The product is computed in Amount space (1e-12) rather than in minor
	// units, because C·num in minor units would be a bare int64 multiplication
	// whose intermediate can overflow long before the money does.
	principalAmount, err := money.FromMinor(principalMinor, s.MinorUnitScale)
	if err != nil {
		return FeeQuote{}, ErrInvalidRequest("principal " +
			renderMinor(principalMinor, s.MinorUnitScale) + " is not representable: " + err.Error())
	}
	rated, err := mulDiv(principalAmount, s.RateNumerator, s.RateDenominator)
	if err != nil {
		return FeeQuote{}, ErrInternal("fee rate arithmetic overflowed", err)
	}
	percentageFeeMinor, err := money.RoundToMinor(rated, s.MinorUnitScale, s.RoundingMode)
	if err != nil {
		return FeeQuote{}, ErrInternal("round percentage fee", err)
	}

	feeMinor := percentageFeeMinor
	if s.MinFeeMinor > feeMinor {
		feeMinor = s.MinFeeMinor
	}

	// Tax is quoted at 0 and the launch schedules do not collect it. A schedule
	// that claims to collect tax cannot be quoted by this function at all — the
	// gross would be a guess, and the settlement command compares the gross for
	// exact equality against what Stripe charged.
	if s.CollectsTax {
		return FeeQuote{}, ErrInternal(
			"fee schedule "+s.ID+" declares collects_tax; provider-computed tax is not implemented (plan D4)", nil)
	}
	grossMinor := principalMinor + feeMinor
	if grossMinor < principalMinor {
		return FeeQuote{}, ErrInternal("gross amount overflowed", nil)
	}

	return FeeQuote{
		ScheduleID:      s.ID,
		Currency:        s.Currency,
		PrincipalMinor:  principalMinor,
		FeeMinor:        feeMinor,
		TaxMinor:        0,
		GrossMinor:      grossMinor,
		PrincipalAmount: principalAmount,
		MinorUnitScale:  s.MinorUnitScale,
		QuotedAt:        now,
	}, nil
}

// Validate rejects a schedule row this code cannot price against.
//
// It fails CLOSED on every field, including the rounding mode: a row with an
// unrecognised mode means the database holds a policy this binary does not
// implement, and pricing it with a default would charge every customer something
// finance did not ratify.
func (s FeeSchedule) Validate() error {
	switch {
	case s.ID == "":
		return ErrInternal("fee schedule has no id", nil)
	case s.RateDenominator <= 0:
		return ErrInternal("fee schedule "+s.ID+" has a non-positive rate denominator", nil)
	case s.RateNumerator < 0 || s.RateNumerator >= s.RateDenominator:
		return ErrInternal("fee schedule "+s.ID+" has a rate outside [0,1)", nil)
	case s.MinFeeMinor < 0:
		return ErrInternal("fee schedule "+s.ID+" has a negative minimum fee", nil)
	case s.MinPrincipalMinor <= 0 || s.MaxPrincipalMinor < s.MinPrincipalMinor:
		return ErrInternal("fee schedule "+s.ID+" has inverted or non-positive principal bounds", nil)
	case s.MinorUnitScale < 0 || s.MinorUnitScale > 6:
		return ErrInternal("fee schedule "+s.ID+" has an unsupported minor-unit scale", nil)
	case !s.RoundingMode.Valid():
		return ErrInternal("fee schedule "+s.ID+" carries unknown rounding mode "+
			string(s.RoundingMode)+"; refusing to price against a policy this binary does not implement", nil)
	case len(s.Currency) != 3:
		return ErrInternal("fee schedule "+s.ID+" has a malformed currency", nil)
	}
	return nil
}

// mulDiv computes a*num/den in Amount units without overflowing the product.
//
// The naive `a*num` overflows for a $25,000 principal against a denominator of
// 1e6 (2.5e16 units times 55000 is 1.4e21, well past int64), so the
// multiplication is split as a*num/den = (a/den)*num + ((a%den)*num)/den. Only
// the remainder term is multiplied, and |a%den| < den keeps it small.
//
// The split is EXACT whenever `den` divides 10^12, which holds for every
// decimal rate a schedule can express (numeric(9,6) gives den = 10^6). For an
// exotic denominator the final division truncates a fraction of one 1e-12 unit,
// twelve orders of magnitude below the cent the result is then rounded to — so
// it cannot move a rounding decision, and it is bounded rather than unbounded,
// which is the property a float multiplication would not have given.
func mulDiv(a money.Amount, num, den int64) (money.Amount, error) {
	if den <= 0 {
		return 0, money.ErrOverflow
	}
	v := int64(a)
	q, r := v/den, v%den
	// q*num
	if num != 0 && (q > maxInt64/num || q < minInt64/num) {
		return 0, money.ErrOverflow
	}
	hi := q * num
	// r*num, with |r| < den, so this is the term that stays small.
	if num != 0 && (r > maxInt64/num || r < minInt64/num) {
		return 0, money.ErrOverflow
	}
	lo := (r * num) / den
	if (lo > 0 && hi > maxInt64-lo) || (lo < 0 && hi < minInt64-lo) {
		return 0, money.ErrOverflow
	}
	return money.Amount(hi + lo), nil
}

const (
	maxInt64 = int64(^uint64(0) >> 1)
	minInt64 = -maxInt64 - 1
)

// renderMinor formats an integer minor amount as a decimal string, for the
// message a refused purchase carries. It is display-only; nothing computes with
// the result.
func renderMinor(minor int64, scale int) string {
	a, err := money.FromMinor(minor, scale)
	if err != nil {
		return "an unrepresentable amount"
	}
	s := a.String()
	// money.Amount.String renders all 12 fraction digits, which is right for a
	// wire amount and wrong for a sentence. Trim to the currency's own scale.
	if dot := len(s) - money.Scale - 1; dot > 0 && scale >= 0 {
		if scale == 0 {
			return s[:dot]
		}
		return s[:dot+1+scale]
	}
	return s
}
