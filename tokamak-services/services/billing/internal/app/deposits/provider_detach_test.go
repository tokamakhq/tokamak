package deposits_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

type detachConsentProvider struct {
	stubProvider
	cards map[string]billing.ProviderPaymentMethod
}

func (*detachConsentProvider) Name() billing.ProviderName { return billing.ProviderAirwallex }
func (p *detachConsentProvider) ListPaymentMethods(context.Context, string) ([]billing.ProviderPaymentMethod, error) {
	out := []billing.ProviderPaymentMethod{}
	for _, c := range p.cards {
		if c.ID != "" {
			out = append(out, c)
		}
	}
	return out, nil
}
func (p *detachConsentProvider) ReadPaymentMethod(_ context.Context, id string) (billing.ProviderPaymentMethod, error) {
	return p.cards[id], nil
}
func (p *detachConsentProvider) ChargeableHandlesForDetachedMethod(context.Context, string, string) ([]string, error) {
	out := []string{}
	for id := range p.cards {
		if id != "cst_unrelated" {
			out = append(out, id)
		}
	}
	return out, nil
}
func (*detachConsentProvider) Classify(billing.ProviderEvent) (billing.EventClassification, error) {
	return billing.EventClassification{Kind: billing.EventKindPaymentMethod, PaymentMethodAction: billing.PaymentMethodDetach, PaymentMethodID: "mtd_target", CustomerID: "cus_detach", Actionable: true}, nil
}

// Exercise the provider port against the real ledger. Adapter HTTP mapping is
// independently pinned by TestConsentPresenceIsDistinctFromUsability.
func TestAirwallexMethodDetachPreservesPresentConsents(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x3012)
	stripeCard := h.saveCard(t, subject, "stripe-survives", "visa", "4242")
	const customer = "cus_detach"
	_, _, err := h.store.EnsureProviderCustomer(ctx, subject, billing.ProviderAirwallex, bindWith(func(context.Context) (string, error) { return customer, nil }))
	if err != nil {
		t.Fatal(err)
	}
	states := []string{"DISABLED", "PAUSED", "PENDING_VERIFICATION", "REQUIRES_PAYMENT_METHOD", "REQUIRES_CUSTOMER_ACTION", "VERIFIED"}
	gateway := &detachConsentProvider{cards: map[string]billing.ProviderPaymentMethod{}}
	consents := gateway.cards
	for _, state := range append(states, "UNRELATED") {
		id := "cst_" + strings.ToLower(state)
		consents[id] = billing.ProviderPaymentMethod{Provider: billing.ProviderAirwallex, ID: id, CustomerID: customer, Usable: true, Brand: "visa", Last4: "0008", ExpMonth: 12, ExpYear: 2030}
	}
	registry, err := billing.NewProviderRegistry(billing.ProviderStripe, h.gw, gateway)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := deposits.New(h.store, registry, h.depositConfig(), nil, h.clock)
	if err != nil {
		t.Fatal(err)
	}
	// The service's direct return must retain both providers, without duplicates.
	cards, err := svc.ListPaymentMethods(ctx, subject)
	if err != nil || len(cards) != len(consents)+1 {
		t.Fatalf("cross-provider listing: %+v, %v", cards, err)
	}
	seen := map[string]bool{}
	for _, card := range cards {
		if seen[card.PaymentMethodID] {
			t.Fatal("duplicated card")
		}
		seen[card.PaymentMethodID] = true
	}
	if !seen[stripeCard.PaymentMethodID] {
		t.Fatal("Stripe card disappeared from combined listing")
	}
	for _, state := range states {
		id := "cst_" + strings.ToLower(state)
		card := consents[id]
		card.Usable = state == "VERIFIED"
		if state == "DISABLED" {
			card.ID = ""
		}
		consents[id] = card
	}
	payload := json.RawMessage(`{"id":"evt_method_detached","name":"payment_method.detached","data":{"object":{"id":"mtd_target","customer_id":"cus_detach"}}}`)
	ev := billing.ProviderEvent{Provider: billing.ProviderAirwallex, ID: "evt_method_detached", Type: "payment_method.detached", Payload: payload, ReceivedAt: h.now}
	if _, err := svc.Ingest(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.Drain(ctx, deposits.DrainOptions{Owner: "test-detach", Lease: time.Minute, Limit: 10}); err != nil || n != 1 {
		t.Fatalf("drain: %d, %v", n, err)
	}
	// Read the ledger directly before a list reconciliation could hide a bad event.
	cards, err = h.store.ListPaymentMethods(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	present := map[string]bool{}
	for _, card := range cards {
		present[card.ProviderPaymentMethodID] = true
	}
	if len(cards) != len(consents) || present["cst_disabled"] {
		t.Fatalf("disabled consent stayed attached: %+v", cards)
	}
	for _, state := range append(states[1:], "UNRELATED") {
		if !present["cst_"+strings.ToLower(state)] {
			t.Fatalf("present %s consent was detached", state)
		}
	}
	if !present[stripeCard.ProviderPaymentMethodID] {
		t.Fatal("detach crossed providers")
	}
	// A subsequent provider refresh keeps paused/pending cards present; their
	// authoritative usability is checked again when a purchase names the card.
	cards, err = svc.ListPaymentMethods(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	for _, card := range cards {
		if card.Provider == billing.ProviderAirwallex {
			wantUsable := card.ProviderPaymentMethodID == "cst_verified" || card.ProviderPaymentMethodID == "cst_unrelated"
			facts, err := gateway.ReadPaymentMethod(ctx, card.ProviderPaymentMethodID)
			if err != nil || facts.Usable != wantUsable {
				t.Fatalf("wrong usability: %+v", card)
			}
		}
	}
}
