package stripegw

import (
	"encoding/json"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// The MP-7 mappings: Stripe's words onto the domain's states. The domain never
// parses these words; this package is the only place they appear.

func TestRefundStatusToStateMapsExactlyStripesWords(t *testing.T) {
	for raw, want := range map[string]billing.RefundState{
		"succeeded": billing.RefundSucceeded, " SUCCEEDED ": billing.RefundSucceeded,
		"pending": billing.RefundPending, "requires_action": billing.RefundPending,
		"failed": billing.RefundFailed, "canceled": billing.RefundCanceled, "cancelled": billing.RefundCanceled,
		"": "", "a_status_from_the_future": "", "SETTLED": "",
	} {
		if got := RefundStatusToState(raw); got != want {
			t.Errorf("RefundStatusToState(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPaymentIntentStatusToStateAndSetup(t *testing.T) {
	for raw, want := range map[string]billing.PaymentIntentState{
		"succeeded": billing.PaymentIntentSucceeded, "canceled": billing.PaymentIntentCanceled,
		"requires_action": billing.PaymentIntentRequiresAction, "requires_confirmation": billing.PaymentIntentRequiresAction,
		"requires_payment_method": billing.PaymentIntentRequiresPaymentMethod,
		"processing":              billing.PaymentIntentProcessing, "requires_capture": billing.PaymentIntentProcessing,
		"something_new": billing.PaymentIntentProcessing,
	} {
		if got := PaymentIntentStatusToState(raw); got != want {
			t.Errorf("PaymentIntentStatusToState(%q) = %q, want %q", raw, got, want)
		}
	}
	if PaymentIntentStatusToPayment("requires_payment_method") != billing.PaymentCheckoutCreated {
		t.Fatal("an intent waiting for a card is an open checkout")
	}
	for raw, want := range map[string]billing.SetupState{
		"succeeded": billing.SetupSucceeded, "canceled": billing.SetupCanceled,
		"requires_action": billing.SetupRequiresAction, "requires_payment_method": billing.SetupRequiresAction,
		"processing": billing.SetupProcessing, "new": billing.SetupProcessing,
	} {
		if got := SetupIntentStatusToState(raw); got != want {
			t.Errorf("SetupIntentStatusToState(%q) = %q, want %q", raw, got, want)
		}
	}
}

// TestClassifyCarriesTheDomainAction pins MP-6: a payment-method event carries
// an explicit attach/detach action, so the drain never has to know a provider's
// event names.
func TestClassifyCarriesTheDomainAction(t *testing.T) {
	g := &Gateway{band: BandTest}
	event := func(typ string, object map[string]any) billing.ProviderEvent {
		body, err := json.Marshal(map[string]any{
			"id": "evt_1", "object": "event", "type": typ, "livemode": false,
			"api_version": "2024-06-20.acacia", "created": time.Now().Unix(),
			"data": map[string]any{"object": object},
		})
		if err != nil {
			t.Fatal(err)
		}
		return billing.ProviderEvent{Provider: billing.ProviderStripe, ID: "evt_1", Type: typ, Payload: body}
	}
	class, err := g.Classify(event("payment_method.detached", map[string]any{"id": "pm_1", "object": "payment_method"}))
	if err != nil {
		t.Fatal(err)
	}
	if class.Kind != billing.EventKindPaymentMethod || class.PaymentMethodAction != billing.PaymentMethodDetach || class.PaymentMethodID != "pm_1" {
		t.Fatalf("detach classification = %+v", class)
	}
	class, err = g.Classify(event("setup_intent.succeeded", map[string]any{"id": "seti_1", "status": "succeeded", "customer": "cus_1"}))
	if err != nil {
		t.Fatal(err)
	}
	if class.PaymentMethodAction != billing.PaymentMethodAttach || class.SetupIntentID != "seti_1" || class.CustomerID != "cus_1" {
		t.Fatalf("attach classification = %+v", class)
	}
	class, err = g.Classify(event("payment_intent.payment_failed", map[string]any{
		"id": "pi_1", "status": "requires_payment_method", "amount": 100, "currency": "usd",
		"last_payment_error": map[string]any{"code": "card_declined", "message": "declined"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	// Stripe's intent does not outlive a failed attempt the way Airwallex's does
	// (MP-16 is the other adapter's rule): a failure is a STATUS, not a re-read.
	if class.ReReadRequested || class.StatusHint != billing.PaymentFailed || class.FailureCode != "card_declined" {
		t.Fatalf("failure classification = %+v", class)
	}
	if _, err := g.Classify(billing.ProviderEvent{ID: "evt_x", Payload: json.RawMessage(`not json`)}); err == nil {
		t.Fatal("an unparseable stored payload is refused")
	}
}

// TestVerifyWebhookRefusesWithoutASecret pins presence-gates-mounting's
// assertion at the adapter.
func TestVerifyWebhookRefusesWithoutASecret(t *testing.T) {
	g := &Gateway{band: BandTest}
	if g.WebhookConfigured() {
		t.Fatal("no secret, no webhook")
	}
	if _, err := g.VerifyWebhook(billing.WebhookEnvelope{Body: []byte(`{}`)}); err == nil {
		t.Fatal("verification with no secret must be refused")
	}
	if g.Name() != billing.ProviderStripe || !g.Capabilities().HostedSessions || g.Capabilities().SeparateConfirm {
		t.Fatal("stripe declares hosted sessions and a single-call confirm")
	}
}
