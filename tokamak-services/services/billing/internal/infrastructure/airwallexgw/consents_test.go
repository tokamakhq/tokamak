package airwallexgw

import (
	"context"
	"net/http"
	"testing"
)

func TestConsentPresenceIsDistinctFromUsability(t *testing.T) {
	for _, status := range []string{"DISABLED", "PAUSED", "PENDING_VERIFICATION", "REQUIRES_PAYMENT_METHOD", "REQUIRES_CUSTOMER_ACTION", "VERIFIED"} {
		t.Run(status, func(t *testing.T) {
			f := newFakeAWX(t)
			consent := map[string]any{"id": "cst_test", "customer_id": "cus_test", "status": status,
				"payment_method": map[string]any{"id": "mtd_test", "type": "card", "card": map[string]any{"last4": "0008"}}}
			f.handlers["GET /api/v1/pa/payment_consents/cst_test"] = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, consent) }
			f.handlers["GET /api/v1/pa/payment_consents"] = func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, map[string]any{"items": []any{consent}, "has_more": false})
			}
			g := testGateway(t, f, nil)
			card, err := g.ReadPaymentMethod(context.Background(), "cst_test")
			if err != nil {
				t.Fatal(err)
			}
			wantPresent, wantUsable := status != "DISABLED", status == "VERIFIED"
			if (card.ID != "") != wantPresent || card.Usable != wantUsable {
				t.Fatalf("wrong presence/usability for %s: %+v", status, card)
			}
			cards, err := g.ListPaymentMethods(context.Background(), "cus_test")
			if err != nil || (len(cards) == 1) != wantPresent {
				t.Fatalf("list disagrees with read for %s: %+v, %v", status, cards, err)
			}
		})
	}
}

func TestUnfilledSetupConsentsAreNotSavedCards(t *testing.T) {
	for _, status := range []string{"REQUIRES_PAYMENT_METHOD", "REQUIRES_CUSTOMER_ACTION"} {
		for _, methodID := range []string{"absent", "", " "} {
			t.Run(status+"/"+methodID, func(t *testing.T) {
				testUnfilledSetupConsent(t, status, methodID)
			})
		}
	}
}

func testUnfilledSetupConsent(t *testing.T, status, methodID string) {
	t.Helper()
	f := newFakeAWX(t)
	empty := map[string]any{"id": "cst_empty", "customer_id": "cus_test", "status": status}
	if methodID != "absent" {
		empty["payment_method"] = map[string]any{"id": methodID}
	}
	paused := map[string]any{"id": "cst_paused", "customer_id": "cus_test", "status": "PAUSED", "payment_method": map[string]any{"id": "mtd_test", "type": "card", "card": map[string]any{"last4": "0008"}}}
	action := map[string]any{"id": "cst_action", "customer_id": "cus_test", "status": "REQUIRES_CUSTOMER_ACTION", "payment_method": map[string]any{"id": "mtd_action", "type": "card", "card": map[string]any{"last4": "0008"}}}
	f.handlers["GET /api/v1/pa/payment_consents"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": []any{empty, paused, action}, "has_more": false})
	}
	f.handlers["GET /api/v1/pa/payment_consents/cst_empty"] = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, empty) }
	f.handlers["GET /api/v1/pa/payment_consents/cst_action"] = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, action) }
	g := testGateway(t, f, nil)
	cards, err := g.ListPaymentMethods(context.Background(), "cus_test")
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 2 || cards[0].ID != "cst_paused" || cards[0].Usable || cards[1].ID != "cst_action" || cards[1].Usable {
		t.Fatalf("cards = %+v", cards)
	}
	card, err := g.ReadPaymentMethod(context.Background(), "cst_empty")
	if err != nil {
		t.Fatal(err)
	}
	if card.ID != "" || card.Usable {
		t.Fatalf("empty setup exposed as card: %+v", card)
	}
	card, err = g.ReadPaymentMethod(context.Background(), "cst_action")
	if err != nil {
		t.Fatal(err)
	}
	if card.ID != "cst_action" || card.Usable {
		t.Fatalf("pending card with a payment method must remain attached and unusable: %+v", card)
	}
}
