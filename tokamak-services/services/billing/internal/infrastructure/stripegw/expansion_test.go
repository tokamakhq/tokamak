package stripegw

import (
	"testing"

	stripe "github.com/stripe/stripe-go/v84"
)

// TestUnexpandedChargeStubKeepsTheCredentialBand pins the expansion rule: an
// ID-only `*stripe.Charge` — what the SDK materializes for an UNEXPANDED
// `"charge": "ch_..."` — must never override the credential-derived band with
// its zero-value Livemode. On live credentials that zero value read a live
// refund as test mode: a false cross-band refusal that strands a bound refund.
func TestUnexpandedChargeStubKeepsTheCredentialBand(t *testing.T) {
	g, err := New(Config{SecretKey: "sk_live_expansiontest", Band: BandLive})
	if err != nil {
		t.Fatal(err)
	}
	if !g.Livemode() {
		t.Fatal("fixture: a live-band gateway must report livemode")
	}

	stub := &stripe.Refund{
		ID:     "re_stub",
		Charge: &stripe.Charge{ID: "ch_only_an_id"}, // Created == 0: unexpanded
	}
	out := g.refundResultOf(stub)
	if out.ChargeID != "ch_only_an_id" {
		t.Fatalf("the charge ID must still be extracted, got %q", out.ChargeID)
	}
	if !out.Livemode {
		t.Fatal("an ID-only charge stub overrode the live credential's band with its zero value")
	}

	expanded := &stripe.Refund{
		ID: "re_expanded",
		Charge: &stripe.Charge{
			ID: "ch_expanded", Created: 1700000000, Livemode: false,
		},
	}
	out = g.refundResultOf(expanded)
	if out.Livemode {
		t.Fatal("an EXPANDED charge's band is the stronger statement and must win — " +
			"a live credential answering with a test-mode charge is what the verifier refuses")
	}
}
