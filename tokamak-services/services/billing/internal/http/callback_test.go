package httpapi

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// TestCheckoutOutcomeWithholdsOrgFinancialState pins what the UNAUTHENTICATED
// redirect leg is allowed to say.
//
// Its credential is a capability, not an identity: it proves "you were sent here
// by the checkout we created", and nothing about who you are. A link pasted into
// a chat, or a `session_id` visible in a browser history on a shared machine, is
// enough to fetch it — so the response must carry only what the person who just
// paid needs to see.
//
// The support-grade deposit view is a different thing entirely. It goes to a
// caller holding a delegation JWT with `org.billing.view`, and it publishes the
// org's financial state: `debt_repaid_amount` says the organisation had a
// chargeback or an adjustment against it, `reversible_exposure` and
// `refunded_total` say how much has been clawed back, and the provider object
// ids are joinable against a Stripe dashboard. None of that belongs behind a
// capability.
func TestCheckoutOutcomeWithholdsOrgFinancialState(t *testing.T) {
	credited := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	dep := billing.Deposit{
		DepositID:            "dep-1",
		SubjectID:            "org_000000000000abcd",
		WalletID:             "wallet-1",
		PaymentStatus:        billing.PaymentSucceeded,
		CreditedPrincipal:    money.MustParse("25.00"),
		CreditedAt:           &credited,
		DebtRepaidAmount:     money.MustParse("20.00"),
		RefundedTotal:        money.MustParse("5.00"),
		ReversibleExposure:   money.MustParse("20.00"),
		GrantID:              "grant-1",
		ProviderSessionID:    "cs_secret",
		ProviderPaymentID:    "pi_secret",
		ProviderChargeID:     "ch_secret",
		ProviderSettlementID: "txn_secret",
		CallbackTokenHash:    "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Quote: billing.FeeQuote{
			ScheduleID: "launch-usd-v1", Currency: "USD",
			PrincipalMinor: 2500, FeeMinor: 138, GrossMinor: 2638,
			PrincipalAmount: money.MustParse("25.00"), MinorUnitScale: 2,
		},
	}

	body, err := json.Marshal(checkoutOutcomeToDTO(dep))
	if err != nil {
		t.Fatal(err)
	}
	rendered := string(body)

	// Every one of these is a fact about the ORGANISATION rather than about this
	// purchase, or a value that is useful to an attacker holding it.
	for field, secret := range map[string]string{
		"the org's billing subject":   dep.SubjectID,
		"the internal wallet id":      dep.WalletID,
		"the debt-repayment snapshot": "debt_repaid",
		"the refunded total":          "refunded_total",
		"the reversible exposure":     "reversible_exposure",
		"the Stripe checkout session": "cs_secret",
		"the Stripe payment intent":   "pi_secret",
		"the Stripe charge":           "ch_secret",
		"the Stripe balance txn":      "txn_secret",
		"the capability hash":         dep.CallbackTokenHash,
		"the internal grant id":       "grant-1",
	} {
		if contains(rendered, secret) {
			t.Errorf("the checkout outcome leaks %s (%q): %s", field, secret, rendered)
		}
	}

	// And it must still say enough to be useful: what happened, and how much
	// credit the customer now has from this purchase.
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deposit_id", "status", "credited"} {
		if _, ok := out[want]; !ok {
			t.Errorf("the checkout outcome omits %q, which the customer needs: %s", want, rendered)
		}
	}
	if out["status"] != "partially_refunded" {
		t.Errorf("status = %v, want the derived display status", out["status"])
	}
	if out["credited"] != "25.000000000000" {
		t.Errorf("credited = %v, want the credited principal as a decimal string", out["credited"])
	}
}

// TestCheckoutOutcomeOnAnUnpaidDepositSaysSo pins that the pending case is
// distinguishable, so a customer whose async payment has not settled is not
// shown "credited".
func TestCheckoutOutcomeOnAnUnpaidDepositSaysSo(t *testing.T) {
	dep := billing.Deposit{DepositID: "dep-2", PaymentStatus: billing.PaymentCheckoutCreated}
	body, _ := json.Marshal(checkoutOutcomeToDTO(dep))
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out["status"] != "pending" {
		t.Errorf("status = %v, want pending", out["status"])
	}
	if out["credited"] != "0.000000000000" {
		t.Errorf("credited = %v, want zero", out["credited"])
	}
}

func contains(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	return strings.Contains(haystack, needle)
}
