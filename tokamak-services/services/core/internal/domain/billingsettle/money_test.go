package billingsettle

import (
	"testing"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingceiling"
)

// ── The conformance test the package note promises ──────────────────────────
//
// billingcontract owns the AT-28 equations over int64 micro-USD; this package
// applies them over decimal.Decimal at the 1e-12 storage scale, by re-scaling and
// delegating. The claim that makes that sound is that every AT-28 rule is a
// HOMOGENEOUS relation — comparisons between the fields, sign tests against zero,
// and exclusivity rules over which field is populated — so it holds under a change
// of units.
//
// A claim about arithmetic deserves an executable check rather than a paragraph.
// This drives BOTH implementations over one case table, building the contract's
// SettlementMoney and this package's Money from the same micro-USD figures, and
// asserts they agree on the verdict AND on every obligation. A divergence is a
// failing test rather than a silent difference between the rule and the code.

// caseRow is one settlement record, written in MICRO-USD so both implementations
// can be built from the same numbers.
type caseRow struct {
	name string
	res  billingcontract.SettlementResolution

	ratedKnown bool
	evidence   billingcontract.EvidenceKind

	rated      int64
	charge     int64
	authorized int64

	lossKind      billingcontract.LossKind
	lossAmount    int64
	lossEstimate  int64
	exposureBound int64
}

func (c caseRow) contract() billingcontract.SettlementMoney {
	return billingcontract.SettlementMoney{
		RatedActualKnown: c.ratedKnown,
		EvidenceKind:     c.evidence,
		RatedActual:      billingcontract.Amount(c.rated),
		CustomerCharge:   billingcontract.Amount(c.charge),
		AuthorizedAmount: billingcontract.Amount(c.authorized),
		LossKind:         c.lossKind,
		LossAmount:       billingcontract.Amount(c.lossAmount),
		LossEstimate:     billingcontract.Amount(c.lossEstimate),
		ExposureBound:    billingcontract.Amount(c.exposureBound),
	}
}

// production converts the same micro-USD figures to this package's type.
//
// The scale shift is the whole point: micro-USD is 1e-6 and Money is 1e-12, so
// every figure is multiplied by 1e6. If the equations were NOT scale-invariant
// the two implementations would disagree here, which is what the test detects.
func (c caseRow) production() Money {
	usd := func(micro int64) decimal.Decimal { return decimal.New(micro, -6) }
	return Money{
		RatedActualKnown: c.ratedKnown,
		EvidenceKind:     c.evidence,
		RatedActual:      usd(c.rated),
		CustomerCharge:   usd(c.charge),
		AuthorizedAmount: usd(c.authorized),
		LossKind:         c.lossKind,
		LossAmount:       usd(c.lossAmount),
		LossEstimate:     usd(c.lossEstimate),
		ExposureBound:    usd(c.exposureBound),
	}
}

func conformanceCases() []caseRow {
	return []caseRow{
		{
			name: "an ordinary capture under its ceiling",
			res:  billingcontract.ResolutionCapture,
			// AT-19c/AZ-6b: a CAPTURE makes no evidence statement.
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 1_500_000, charge: 1_500_000, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
		{
			name: "a capture at exactly the ceiling",
			res:  billingcontract.ResolutionCapture,
			// AT-28d is an equality: charge = min(rated, ceiling). Equal is not over.
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 2_000_000, charge: 2_000_000, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
		{
			name: "a CAPPED capture: the excess is realized loss and trips the breaker",
			res:  billingcontract.ResolutionCapture,
			// This is the row AZ-29 and AT-28f are about, and the one whose obligations
			// must survive both the success and the failure path.
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 3_250_000, charge: 2_000_000, authorized: 2_000_000,
			lossKind: billingcontract.LossRealized, lossAmount: 1_250_000,
		},
		{
			name: "a release with an evidenced non-zero cost is realized loss",
			res:  billingcontract.ResolutionRelease,
			// AT-28d forbids loss NONE with a positive rated cost: that was the evasion
			// path where the record looked well-formed and the platform's cost vanished.
			ratedKnown: true, evidence: billingcontract.EvidenceAuthoritative,
			rated: 750_000, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossRealized, lossAmount: 750_000,
		},
		{
			name: "a release with an evidenced ZERO cost is loss NONE",
			res:  billingcontract.ResolutionRelease,
			// The provider told us it cost nothing, which is a positive claim and the one
			// case where NONE is available on a release.
			ratedKnown: true, evidence: billingcontract.EvidenceAuthoritative,
			rated: 0, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
		{
			name: "a release with NO rated figure is EXPOSURE_ONLY at the ceiling",
			res:  billingcontract.ResolutionRelease,
			// AT-28l: on a release, "no loss" is a positive claim, and not knowing the
			// cost is not the same as there being none. AT-28h makes the ceiling the bound.
			ratedKnown: false, evidence: billingcontract.EvidenceAbsent,
			rated: 0, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossExposureOnly, exposureBound: 2_000_000,
		},
		{
			name:       "a release with partial evidence is ESTIMATED, bounded by the ceiling",
			res:        billingcontract.ResolutionRelease,
			ratedKnown: false, evidence: billingcontract.EvidencePartial,
			rated: 0, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossEstimated, lossEstimate: 2_000_000,
		},
		{
			name:       "a shadow observation charges nothing and holds no ceiling",
			res:        billingcontract.ResolutionShadowObservation,
			ratedKnown: true, evidence: billingcontract.EvidenceAuthoritative,
			rated: 1_000_000, charge: 0, authorized: 0,
			lossKind: billingcontract.LossNone,
		},

		// ── The interesting half: records that must be REFUSED ────────────────
		{
			name: "a capture over the ceiling that under-books its loss",
			res:  billingcontract.ResolutionCapture,
			// The excess is real; the record claims none of it. This is the malformed
			// capped capture AT-28f is about: refused AND still owing the trip.
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 3_000_000, charge: 2_000_000, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
		{
			name:       "a capture charging more than the ceiling",
			res:        billingcontract.ResolutionCapture,
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 3_000_000, charge: 3_000_000, authorized: 2_000_000,
			lossKind: billingcontract.LossRealized, lossAmount: 0,
		},
		{
			name:       "a release that charges the customer",
			res:        billingcontract.ResolutionRelease,
			ratedKnown: true, evidence: billingcontract.EvidenceAuthoritative,
			rated: 500_000, charge: 500_000, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
		{
			name: "an unknown rated figure carrying a non-zero rated amount",
			res:  billingcontract.ResolutionRelease,
			// AT-28l: with no figure the column is zero, never a stale value somebody
			// could aggregate.
			ratedKnown: false, evidence: billingcontract.EvidenceAbsent,
			rated: 900_000, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossExposureOnly, exposureBound: 2_000_000,
		},
		{
			name:       "EXPOSURE_ONLY whose bound is not the ceiling",
			res:        billingcontract.ResolutionRelease,
			ratedKnown: false, evidence: billingcontract.EvidenceAbsent,
			rated: 0, charge: 0, authorized: 2_000_000,
			lossKind: billingcontract.LossExposureOnly, exposureBound: 1_000_000,
		},
		{
			name:       "a negative charge",
			res:        billingcontract.ResolutionCapture,
			ratedKnown: true, evidence: billingcontract.EvidenceUnspecified,
			rated: 1_000_000, charge: -1_000_000, authorized: 2_000_000,
			lossKind: billingcontract.LossNone,
		},
	}
}

// TestMoneyAgreesWithTheContractProjection is the conformance check.
func TestMoneyAgreesWithTheContractProjection(t *testing.T) {
	for _, tc := range conformanceCases() {
		t.Run(tc.name, func(t *testing.T) {
			wantProblem, wantObl, wantOK := tc.contract().ValidateWithObligations(tc.res)
			_, gotObl, gotOK := tc.production().Validate(tc.res)

			if gotOK != wantOK {
				t.Fatalf("verdict diverged: contract ok=%v (%s), production ok=%v — the AT-28 "+
					"rules are homogeneous relations, so a divergence under a change of scale "+
					"means one implementation is not applying them",
					wantOK, wantProblem, gotOK)
			}
			if gotObl.TripOverageBreaker != wantObl.TripOverageBreaker {
				t.Errorf("TripOverageBreaker diverged: contract=%v production=%v",
					wantObl.TripOverageBreaker, gotObl.TripOverageBreaker)
			}
			if gotObl.AlertPlatformLoss != wantObl.AlertPlatformLoss {
				t.Errorf("AlertPlatformLoss diverged: contract=%v production=%v",
					wantObl.AlertPlatformLoss, gotObl.AlertPlatformLoss)
			}
			// The realized-loss figure is compared as an AMOUNT rather than as a string:
			// the two carry different scales by design, and the point is that they
			// describe the same money.
			wantLoss := decimal.New(int64(wantObl.RecordRealizedLoss), -6)
			if !gotObl.RecordRealizedLoss.Equal(wantLoss) {
				t.Errorf("RecordRealizedLoss diverged: contract=%s production=%s",
					wantLoss, gotObl.RecordRealizedLoss)
			}
		})
	}
}

// TestTheBreakerObligationSurvivesARefusal is AT-28f, stated as a test because it
// is the one obligation a validator is tempted to drop.
//
// "A capped capture that fails validation still owes the trip — the mispricing is
// real whether or not the record was well-formed." Dropping it would leave a
// mispriced route serving forever on the strength of a formatting error.
func TestTheBreakerObligationSurvivesARefusal(t *testing.T) {
	malformed := Money{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceUnspecified,
		RatedActual:      decimal.RequireFromString("3.000000000000"),
		CustomerCharge:   decimal.RequireFromString("2.000000000000"),
		AuthorizedAmount: decimal.RequireFromString("2.000000000000"),
		// The excess is real and the record claims no loss at all.
		LossKind: billingcontract.LossNone,
	}
	_, obl, ok := malformed.Validate(billingcontract.ResolutionCapture)
	if ok {
		t.Fatal("a capped capture that books no loss must be refused (AT-28d)")
	}
	if !obl.TripOverageBreaker {
		t.Fatal("the refused record still owes its AZ-29 trip (AT-28f); dropping it leaves a " +
			"mispriced route serving with the evidence of the mispricing already banked")
	}
	if got := obl.Excess.String(); got != "1" {
		t.Fatalf("the excess recorded against the breaker is %s, want 1 — rated minus "+
			"authorized, derived under the same predicate that decided to trip", got)
	}
}

// TestAnUnderCeilingErrorTripsNothing is the other half of AT-28f, and it is the
// half that prevents a self-inflicted outage.
//
// Taking a route offline over a formatting error is an outage with no pricing
// defect behind it.
func TestAnUnderCeilingErrorTripsNothing(t *testing.T) {
	malformed := Money{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceUnspecified,
		RatedActual:      decimal.RequireFromString("1.000000000000"),
		// A release that charges the customer: malformed, and nowhere near the ceiling.
		CustomerCharge:   decimal.RequireFromString("1.000000000000"),
		AuthorizedAmount: decimal.RequireFromString("5.000000000000"),
		LossKind:         billingcontract.LossNone,
	}
	_, obl, ok := malformed.Validate(billingcontract.ResolutionRelease)
	if ok {
		t.Fatal("a release that debits the customer must be refused")
	}
	if obl.TripOverageBreaker {
		t.Fatal("an under-ceiling formatting error must trip NOTHING (AT-28f): the breaker " +
			"exists to stop a mispriced route, and firing it here fails every subsequent " +
			"ENFORCED admission for a reason unrelated to pricing")
	}
}

// TestAmountsFinerThanStorageAreRefusedRatherThanRounded.
//
// A value with a 13th fraction digit is one numeric(24,12) rounds on the way in,
// so the figure validated and the figure stored would differ — and every later
// comparison against the stored one (billing's AT-20 check, AT-28d's cap) would be
// against a number this side never checked.
func TestAmountsFinerThanStorageAreRefusedRatherThanRounded(t *testing.T) {
	m := Money{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceUnspecified,
		RatedActual:      decimal.RequireFromString("0.0000000000005"),
		CustomerCharge:   decimal.RequireFromString("0.0000000000005"),
		AuthorizedAmount: decimal.RequireFromString("1"),
		LossKind:         billingcontract.LossNone,
	}
	problem, obl, ok := m.Validate(billingcontract.ResolutionCapture)
	if ok {
		t.Fatal("an amount finer than the 12-digit storage scale must be refused")
	}
	if problem == "" {
		t.Fatal("the refusal must say why")
	}
	// It is UNDER its ceiling, so it trips nothing: the breaker exists to stop a
	// mispriced route, not to punish a rounding error.
	if obl.TripOverageBreaker || !obl.RecordRealizedLoss.IsZero() {
		t.Fatal("an under-ceiling conversion failure must trip NOTHING; AZ-28j keys the trip " +
			"on a genuine overage")
	}
}

// TestAnUnrepresentableOverageStillTripsTheBreaker closes the gap the earlier
// version of Validate left.
//
// It dropped EVERY obligation when the conversion failed, on the argument that a
// failed conversion establishes nothing about the record. That is right about the
// equations and wrong about this one field: AZ-28j's predicate is a COMPARISON, so
// decimal answers it exactly whether or not either amount fits in an int64 — and
// the case the drop covered was the worst one to be silent about. A rated cost
// large enough to overflow the money type is an enormous ceiling overage, and the
// mispriced route would have kept serving with nothing tripped.
func TestAnUnrepresentableOverageStillTripsTheBreaker(t *testing.T) {
	huge := MaxRepresentable.Mul(decimal.NewFromInt(3))
	m := Money{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceUnspecified,
		RatedActual:      huge,
		CustomerCharge:   decimal.RequireFromString("2"),
		AuthorizedAmount: decimal.RequireFromString("2"),
		LossKind:         billingcontract.LossRealized,
		LossAmount:       huge.Sub(decimal.RequireFromString("2")),
	}
	problem, obl, ok := m.Validate(billingcontract.ResolutionCapture)
	if ok {
		t.Fatal("an amount beyond the representable range must be refused")
	}
	if problem == "" {
		t.Fatal("the refusal must say why")
	}
	if !obl.TripOverageBreaker || !obl.AlertPlatformLoss {
		t.Fatal("a rated cost that overflows the money type is an enormous ceiling overage " +
			"and still owes its AZ-29 trip (AT-28f)")
	}
	if !obl.Excess.Equal(huge.Sub(decimal.RequireFromString("2"))) {
		t.Errorf("the excess is %s, want rated minus authorized computed in decimal", obl.Excess)
	}
}

// TestAmountsBeyondTheRepresentableRangeAreRefusedRatherThanWrapped.
//
// A wrapped total is the one arithmetic failure that makes an invariant checker
// report "balanced" on a corrupt record.
func TestAmountsBeyondTheRepresentableRangeAreRefusedRatherThanWrapped(t *testing.T) {
	over := MaxRepresentable.Add(decimal.NewFromInt(1))
	m := Money{
		RatedActualKnown: true,
		EvidenceKind:     billingcontract.EvidenceUnspecified,
		RatedActual:      over,
		CustomerCharge:   over,
		AuthorizedAmount: over,
		LossKind:         billingcontract.LossNone,
	}
	if _, _, ok := m.Validate(billingcontract.ResolutionCapture); ok {
		t.Fatalf("an amount above %s must be refused rather than wrapped", MaxRepresentable)
	}
}

// TestCanonicalRendersAtTheProtocolScale.
//
// ADR-0001 §6 compares operations as STRINGS. decimal.String trims trailing
// zeros, so a value of 5 would render "5" while billing, reading the same amount
// out of numeric(24,12), produces "5.000000000000" — and a legitimate redelivery
// would then be classified DIVERGENT and answered 409 with a page (AZ-13). A
// paged incident manufactured by formatting.
func TestCanonicalRendersAtTheProtocolScale(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"5", "5.000000000000"},
		{"0", "0.000000000000"},
		{"0.5", "0.500000000000"},
		{"1.000000000001", "1.000000000001"},
	} {
		if got := Canonical(decimal.RequireFromString(tc.in)); got != tc.want {
			t.Errorf("Canonical(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestTheAdmissionBoundMatchesTheSettlementBound is the anti-drift check for the one
// constant this package shares with billingceiling.
//
// AZ-27 now refuses a ceiling above MaxRepresentable at ADMISSION, because a hold
// this package cannot settle is a hold no finalizer can clear either — the refusal
// is deterministic, so it repeats forever. billingceiling restates the constant
// rather than importing it (the ceiling is computed long before a settlement exists,
// and the import would be a cycle), so the conformance is pinned here instead.
//
// If this fails, the two are out of step and the gap between them is a range of
// authorizations that can be created and never resolved.
func TestTheAdmissionBoundMatchesTheSettlementBound(t *testing.T) {
	if !billingceiling.MaxSettleableAmount().Equal(MaxRepresentable) {
		t.Fatalf("admission refuses above %s and settlement refuses above %s; the gap is a "+
			"range of authorizations that can be created and never resolved",
			billingceiling.MaxSettleableAmount(), MaxRepresentable)
	}
}
