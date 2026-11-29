package billingsettle

import (
	"fmt"
	"math"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

// ── The four money fields (ADR-0002 §6, AT-27) ──────────────────────────────
//
// Four DISTINCT, TAGGED meanings that must not be collapsed and must not be
// aggregated together:
//
//	rated_actual       what the observed usage costs at pricing_version
//	customer_charge    what the customer is debited — the ONLY value usage.cost
//	                   exposes (AT-30)
//	authorized_amount  the risk CEILING. Never an invoice, never a default charge
//	loss / exposure    what the platform absorbed, tagged by epistemic status
//
// # Why the equations are not reimplemented here
//
// billingcontract owns them (SettlementMoney.Validate is the executable
// projection of AT-28, and the schema's CHECK set is the same rules
// restated where no writer can skip them). Two implementations of a money rule
// is exactly the drift the projection exists to prevent, and the one that
// decides money would be whichever writer got there first.
//
// The obstacle is UNITS, not rules. billingcontract.Amount is int64 micro-USD,
// chosen so the contract's invariant checks are exact integer arithmetic with no
// decimal dependency; production storage is numeric(24,12), and the figures that
// reach a settlement really are finer than a micro-dollar — billingceiling prices
// a token line as `micro_usd_per_1k × tokens / 1000`, which lands on 1e-9 USD
// routinely. Rounding to micro-USD before validating would make the AT-28d
// equation `customer_charge = min(rated, ceiling)` fail on values that satisfy it
// exactly.
//
// # The resolution: every rule is SCALE-INVARIANT
//
// Read AT-28 as a set of relations and not one of them mentions an absolute
// amount. They are comparisons between the fields (`charge <= authorized`,
// `charge = min(rated, authorized)`, `loss_amount = rated - charge`,
// `estimate <= rated`, `bound = authorized`), sign tests against zero, and
// exclusivity rules over which field is populated. A set of homogeneous relations
// holds under a change of units.
//
// So this package converts the four fields to int64 AT THE 1e-12 SCALE — the
// storage scale, where every value is exactly representable — hands them to the
// contract, and converts the obligations back. The contract stays the single
// source of the equations; production stays exact; nothing is rounded before a
// money decision.
//
// TWO CONSEQUENCES, both handled explicitly below:
//
//   - the RANGE narrows, and it narrows GENUINELY rather than nominally. int64 at
//     1e-12 tops out near $9.22M, while numeric(24,12) storage holds ~$1e12 and the
//     contract's own micro-USD int64 holds ~$9.22e12. An earlier note claimed the
//     three bounds were equivalent; they are not, and the difference is a settlement
//     this adapter refuses that both the database and the normative contract would
//     accept.
//
//     It is kept rather than widened because the bound is unreachable in practice
//     and reaching it would be a different bug: AZ-27 refuses a request whose ceiling
//     cannot be bounded, admission's per-subject exposure cap defaults to $250, and a
//     $9.22M ceiling on ONE generation is a mispriced catalog rather than a customer.
//     The refusal is loud, the attempt stays visible and unsettled, and the operator
//     sees a figure that should never have been authorized.
//
//     It is checked and refused rather than wrapped, because a wrapped total is the
//     one arithmetic failure that makes an invariant checker report "balanced" on a
//     corrupt record.
//   - the contract's PROBLEM TEXT renders amounts at its documented 1e-6 unit, so
//     a verbatim copy would put a figure a million times too large in front of an
//     operator. It is logged with the scale labelled and never returned on the
//     wire, exactly as the billing service handles the same text.

// Scale is the number of fraction digits every amount here carries. It matches
// numeric(24,12) storage and the canonical wire scale of ADR-0001 §6.
const Scale int32 = 12

// scaleFactor is 10^Scale, as a decimal, so the conversion is exact rather than
// float arithmetic.
var scaleFactor = decimal.New(1, Scale)

// MaxRepresentable is the largest amount this package can validate: int64's ceiling
// at Scale digits, about $9.22M.
//
// IT IS NARROWER THAN BOTH NEIGHBOURS — numeric(24,12) storage holds ~$1e12 and
// billingcontract's micro-USD int64 holds ~$9.22e12 — so it is this adapter's bound
// and not the system's. See the package note for why it is kept: a single generation
// authorized above it is a mispriced catalog, and a loud refusal that leaves the
// attempt visible is the right answer to one.
var MaxRepresentable = decimal.NewFromInt(math.MaxInt64).Div(scaleFactor)

// Money is the four tagged meanings in production precision.
type Money struct {
	// RatedActualKnown says whether a rated figure EXISTS at all (AT-28l).
	//
	// It is a separate field because "the provider reported zero cost" and "we
	// never obtained a rated figure" are different facts that both leave
	// RatedActual at zero. Conflating them let a KNOWN-ZERO result be dressed as
	// a positive ESTIMATED loss — claiming the platform lost money on an
	// interaction the provider had said was free.
	RatedActualKnown bool
	EvidenceKind     billingcontract.EvidenceKind

	RatedActual      decimal.Decimal
	CustomerCharge   decimal.Decimal
	AuthorizedAmount decimal.Decimal

	LossKind      billingcontract.LossKind
	LossAmount    decimal.Decimal
	LossEstimate  decimal.Decimal
	ExposureBound decimal.Decimal
}

// Obligations are the side effects a validated settlement MUST discharge
// (AT-28e).
//
// They are RETURNED AS DATA rather than exposed as a predicate the caller may or
// may not consult: a boolean method is an invitation to forget, and the thing
// being forgotten here is the circuit breaker that stops a mispriced route from
// bleeding indefinitely.
//
// The two AT-37 correction obligations — ReduceBookedLoss and
// IssueCustomerCredit — are deliberately ABSENT. A fresh settlement is the
// baseline a correction is measured against, so it can neither reduce a booked
// loss nor owe a credit; those arise only from late evidence, which is the
// billing service's ApplyLateEvidence path. Carrying always-zero fields here
// would invite a caller to plumb them somewhere.
type Obligations struct {
	// TripOverageBreaker requires invalidating this (route, provider,
	// pricing_version) triple and failing subsequent ENFORCED admissions closed
	// until reviewed (AZ-29).
	//
	// Set ONLY for a genuine ceiling overage (AZ-28j). A malformed or
	// misclassified record that stayed under its ceiling must trip nothing:
	// taking a route offline over a formatting error is a self-inflicted outage
	// with no pricing defect behind it.
	TripOverageBreaker bool

	// RecordRealizedLoss is the evidence-backed amount to book as platform loss.
	// Zero means none.
	RecordRealizedLoss decimal.Decimal

	// AlertPlatformLoss requires a human-visible alert, not just a counter.
	AlertPlatformLoss bool

	// Excess is the realized overage (rated − authorized) the breaker is keyed
	// on. It is carried separately from RecordRealizedLoss because the two are
	// different figures on a capped capture: the loss booked is `rated − charge`,
	// and the excess the breaker records is `rated − authorized`. They coincide
	// today because a capped capture charges exactly the ceiling, and writing
	// them as one field would make that coincidence load-bearing.
	Excess decimal.Decimal
}

// Validate checks the AT-28 money record against the contract's own rules and
// returns the obligations it owes.
//
// The `problem` string is the CONTRACT's diagnostic, and it renders its amounts at
// billingcontract.Amount's documented 1e-6 unit while these amounts are 1e-12.
// The caller logs it with the scale labelled (see Settler.settle) and never
// returns it on the wire — a verbatim copy would show a figure a million times
// too large.
// THE OBLIGATIONS COME BACK ON THE FAILURE PATH TOO, and that is not
// defensiveness. AT-28f is explicit: "a capped capture that fails validation
// still owes the trip — the mispricing is real whether or not the record was
// well-formed." The contract's own validator returns the trip alongside its
// refusal for exactly that reason, and dropping it here would leave a mispriced
// route serving forever on the strength of a formatting error. The caller
// discharges a trip carried by a refused record before it returns the refusal.
func (m Money) Validate(res billingcontract.SettlementResolution) (problem string, obligations Obligations, ok bool) {
	cm, err := m.toContract()
	if err != nil {
		// Out of representable range, or finer than storage holds. It is a REFUSAL
		// rather than a truncation: this is the one arithmetic failure that would let
		// an invariant checker report "balanced" on a corrupt record.
		//
		// THE OVERAGE OBLIGATION STILL TRAVELS WITH IT, and an earlier version dropped
		// it on the argument that a failed conversion establishes nothing about the
		// record. That argument is wrong about this one field. AZ-28j's predicate is
		// `rated > authorized`, which is a COMPARISON — it needs neither field to be
		// representable as an int64, and decimal answers it exactly. So the case the
		// drop covered was the worst one to be silent about: a rated cost so large it
		// overflows the money type is an enormous ceiling overage, and it would have
		// left the mispriced route serving with nothing tripped.
		return err.Error(), m.overageObligation(res), false
	}
	rawProblem, rawObligations, valid := cm.ValidateWithObligations(res)
	out := Obligations{
		TripOverageBreaker: rawObligations.TripOverageBreaker,
		AlertPlatformLoss:  rawObligations.AlertPlatformLoss,
		RecordRealizedLoss: fromContractAmount(rawObligations.RecordRealizedLoss),
	}
	// The excess is derived here rather than read from the contract, because the
	// contract has no field for it: AZ-29a's obligation is the TRIP, and AZ-28j
	// keys it on `rated > authorized`. Deriving it under the same predicate the
	// contract used means the figure recorded against the breaker cannot disagree
	// with the decision to trip.
	if out.TripOverageBreaker {
		out.Excess = m.RatedActual.Sub(m.AuthorizedAmount)
	}
	if !valid {
		return rawProblem, out, false
	}
	// A settlement does not owe a CORRECTION obligation: ValidateWithObligations
	// sets ReduceBookedLoss and IssueCustomerCredit nowhere, because they come only
	// from DeriveCorrection on the AT-37 late-evidence path. The guard is here so
	// that a contract change which starts producing one is a FAILING settlement
	// rather than an obligation this path silently drops — it has nowhere to
	// discharge either of them.
	if rawObligations.ReduceBookedLoss != 0 || rawObligations.IssueCustomerCredit != 0 {
		return fmt.Sprintf(
			"the settlement projection returned a correction obligation (reduce_booked_loss=%d, "+
				"issue_customer_credit=%d, both at the projection's 1e-6 scale) on a FIRST "+
				"settlement; those arise only from late evidence (AT-37) and this path has nowhere "+
				"to discharge them",
			rawObligations.ReduceBookedLoss, rawObligations.IssueCustomerCredit), out, false
	}
	return "", out, true
}

// overageObligation is the AZ-28j predicate answered in DECIMAL, for the records
// the conversion cannot represent.
//
// It mirrors billingcontract.SettlementMoney.tripsOverageBreaker exactly —
// `rated > authorized`, with no presence guard, because AT-28l already forces a
// zero rated figure when none is known — so the two implementations agree on the
// trip for every record either of them can evaluate.
//
// INCLUDING THE SHADOW EXCLUSION, which is why it takes the resolution. Mirroring
// the contract predicate is the whole contract of this function, and for a while
// it mirrored the OLD one: the contract layer stopped shadow observations
// tripping the breaker and this fallback did not, so the same failure survived on
// the one path that reaches it. That path is not exotic — `Validate` falls back
// here whenever `toContract` refuses, which is whenever `RatedActual` is finer
// than 12 decimals or overflows int64, and `planShadow` feeds a provider-derived
// rated figure that can legitimately be either while leaving AuthorizedAmount at
// zero. So a shadow observation with an unrepresentable rated cost still closed
// the AZ-29 breaker for the whole route/provider/pricing-version.
//
// The two implementations have to move together. They are the same rule written
// twice, and the second copy is only safe while it is kept identical.
func (m Money) overageObligation(res billingcontract.SettlementResolution) Obligations {
	if res == billingcontract.ResolutionShadowObservation {
		return Obligations{}
	}
	if !m.RatedActual.GreaterThan(m.AuthorizedAmount) {
		return Obligations{}
	}
	return Obligations{
		TripOverageBreaker: true,
		AlertPlatformLoss:  true,
		Excess:             m.RatedActual.Sub(m.AuthorizedAmount),
	}
}

// toContract converts to the projection's type at the 1e-12 scale.
//
// It refuses rather than rounds on two conditions, and both are the same
// argument: a settlement this function cannot represent exactly is one whose
// validation would be about different numbers than the ones being stored.
func (m Money) toContract() (billingcontract.SettlementMoney, error) {
	out := billingcontract.SettlementMoney{
		RatedActualKnown: m.RatedActualKnown,
		EvidenceKind:     m.EvidenceKind,
		LossKind:         m.LossKind,
	}
	for _, f := range []struct {
		dst  *billingcontract.Amount
		name string
		v    decimal.Decimal
	}{
		{&out.RatedActual, "rated_actual", m.RatedActual},
		{&out.CustomerCharge, "customer_charge", m.CustomerCharge},
		{&out.AuthorizedAmount, "authorized_amount", m.AuthorizedAmount},
		{&out.LossAmount, "loss_amount", m.LossAmount},
		{&out.LossEstimate, "loss_estimate", m.LossEstimate},
		{&out.ExposureBound, "exposure_bound", m.ExposureBound},
	} {
		a, err := toContractAmount(f.v)
		if err != nil {
			return billingcontract.SettlementMoney{}, fmt.Errorf("%s: %w", f.name, err)
		}
		*f.dst = a
	}
	return out, nil
}

// toContractAmount converts one amount, exactly or not at all.
func toContractAmount(v decimal.Decimal) (billingcontract.Amount, error) {
	// MORE PRECISION THAN STORAGE HOLDS is a refusal, not a rounding. A value with
	// a 13th fraction digit is one numeric(24,12) will round on the way in, so the
	// figure validated here and the figure stored would differ — and every later
	// comparison against the stored one (billing's AT-20 settlement validation,
	// AT-28d's cap) would be against a number this side never checked.
	if v.Exponent() < -Scale {
		return 0, fmt.Errorf(
			"%s carries more precision than the %d-digit scale storage holds, so validating it "+
				"would check a different figure from the one stored", v, Scale)
	}
	scaled := v.Mul(scaleFactor)
	if !scaled.IsInteger() {
		// Unreachable given the exponent check above; kept because the two together
		// are what make the conversion provably exact, and an unreachable guard on a
		// money conversion is cheaper than the alternative.
		return 0, fmt.Errorf("%s does not scale to an integer at %d digits", v, Scale)
	}
	if scaled.Abs().GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return 0, fmt.Errorf(
			"%s is outside the representable money range (±%s); it is refused rather than "+
				"wrapped, because a wrapped total is the one arithmetic failure that makes an "+
				"invariant check report balanced on a corrupt record", v, MaxRepresentable)
	}
	return billingcontract.Amount(scaled.IntPart()), nil
}

// fromContractAmount converts back. It is exact by construction: the value came
// from arithmetic over integers this package produced at the same scale.
func fromContractAmount(a billingcontract.Amount) decimal.Decimal {
	return decimal.New(int64(a), -Scale)
}

// Canonical renders an amount for the wire at the canonical scale.
//
// It is StringFixed rather than String, and that is a protocol requirement rather
// than formatting: ADR-0001 §6 compares operations as STRINGS, and
// decimal.Decimal.String trims trailing zeros — so a value of 5 would render as
// "5" while billing, rendering the same amount from its numeric(24,12) column,
// produces "5.000000000000". Those two strings are unequal, so a legitimate
// redelivery would be classified DIVERGENT and answered 409 with an alert
// (AZ-13): a paged incident manufactured by formatting.
func Canonical(v decimal.Decimal) string { return v.StringFixed(Scale) }
