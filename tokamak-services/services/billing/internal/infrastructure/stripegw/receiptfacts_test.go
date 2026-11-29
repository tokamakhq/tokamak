package stripegw

import (
	"testing"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// TestReceiptFactsComeOnlyFromAnExpandedCharge pins the guard on
// applyChargeReceiptFacts. An unexpanded charge is an id-only stub; the first
// guard let one through whenever it carried a receipt URL, and then read the
// card facts off a nil PaymentMethodDetails as empty strings — receipt facts
// that were half a stub. Created is the discriminator, alone.
func TestReceiptFactsComeOnlyFromAnExpandedCharge(t *testing.T) {
	var f billing.ProviderPaymentFacts
	applyChargeReceiptFacts(&f, &stripe.Charge{ID: "ch_stub", ReceiptURL: "https://r/1"})
	if f.ReceiptURL != "" || f.CardBrand != "" || f.CardLast4 != "" {
		t.Fatalf("a stub with Created == 0 must contribute no facts, got %+v", f)
	}

	applyChargeReceiptFacts(&f, &stripe.Charge{
		ID: "ch_full", Created: 1_700_000_000, ReceiptURL: "https://r/2",
		PaymentMethodDetails: &stripe.ChargePaymentMethodDetails{
			Card: &stripe.ChargePaymentMethodDetailsCard{Brand: "visa", Last4: "4242"},
		},
	})
	if f.ReceiptURL != "https://r/2" || f.CardBrand != "visa" || f.CardLast4 != "4242" {
		t.Fatalf("an expanded charge must contribute its facts, got %+v", f)
	}
}
