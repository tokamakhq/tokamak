package billingsettle

import (
	"testing"

	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

// TestShadowNeverTripsTheBreakerOnTheConversionFallback closes the second route
// to the same failure.
//
// `Money.Validate` falls back to `overageObligation` whenever `toContract`
// refuses — which is whenever `RatedActual` is finer than 12 decimals or
// overflows int64. `planShadow` leaves `AuthorizedAmount` at zero and feeds a
// provider-derived rated figure that can legitimately be either, so a shadow
// observation reached this path with `rated > 0` and set TripOverageBreaker,
// closing the AZ-29 breaker for the whole route/provider/pricing-version.
//
// The contract-layer predicate had already been fixed. This one is its second
// copy, and it still mirrored the old rule — which is the hazard of writing a
// rule twice.
func TestShadowNeverTripsTheBreakerOnTheConversionFallback(t *testing.T) {
	// Finer than the 1e-12 storage scale, so toContract refuses and Validate
	// takes the fallback.
	unrepresentable := decimal.RequireFromString("0.0000000000005")

	shadow := Money{
		RatedActualKnown: true,
		RatedActual:      unrepresentable,
		AuthorizedAmount: decimal.Zero, // a shadow attempt authorises nothing
	}
	_, obligations, ok := shadow.Validate(billingcontract.ResolutionShadowObservation)
	if ok {
		t.Fatal("an unrepresentable rated figure must still be refused")
	}
	if obligations.TripOverageBreaker {
		t.Error("a shadow observation tripped the overage breaker through the " +
			"conversion fallback; observational traffic must never close the breaker " +
			"against real ENFORCED admissions (AZ-29)")
	}

	// A non-shadow resolution on the same unrepresentable figure STILL trips it —
	// the exclusion is about the resolution having no ceiling, not about
	// tolerating an unrepresentable overage.
	capture := Money{
		RatedActualKnown: true,
		RatedActual:      unrepresentable,
		AuthorizedAmount: decimal.Zero,
	}
	if _, obligations, _ := capture.Validate(billingcontract.ResolutionCapture); !obligations.TripOverageBreaker {
		t.Error("a capture with an unrepresentable rated cost above its ceiling must " +
			"still trip the breaker")
	}
}
