package ledger

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestUpsertPaymentMethodReportsInsertedFromTheStatementItself pins the
// `RETURNING (xmax = 0)` answer directly. It was previously exercised only
// through the deposits package's list-before-webhook test, which proves the
// default-card rule and not the boolean. The boolean is what the service uses to
// tell "a new card was attached" from "a known card was refreshed", so it gets a
// test of its own: true on the first insert, false on a conflicting upsert of the
// same provider id, and the refresh actually lands — including in the same clock
// instant, which is exactly the case an attached_at-based inference got wrong.
func TestUpsertPaymentMethodReportsInsertedFromTheStatementItself(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 1)
	ctx := context.Background()
	card := billing.ProviderPaymentMethod{
		Provider: billing.ProviderStripe,
		ID:       "pm_first", Brand: "visa", Last4: "4242", ExpMonth: 1, ExpYear: 2030, Created: fixedNow,
	}

	first, inserted, err := h.store.UpsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
		SubjectID: subject, Card: card, MakeDefaultIfFirst: true, Now: fixedNow,
	})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if !inserted {
		t.Fatal("the first upsert of a provider id must report inserted=true")
	}
	if !first.IsDefault || first.Last4 != "4242" {
		t.Fatalf("first card = %+v, want the default with last4 4242", first)
	}

	// The same provider id, same instant, fresher details: an UPDATE, and the
	// statement says so.
	card.Last4, card.ExpYear = "4243", 2031
	second, inserted, err := h.store.UpsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
		SubjectID: subject, Card: card, MakeDefaultIfFirst: true, Now: fixedNow,
	})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if inserted {
		t.Fatal("a conflicting upsert of a known provider id must report inserted=false")
	}
	if second.PaymentMethodID != first.PaymentMethodID {
		t.Fatalf("the upsert minted a new row (%s vs %s) instead of refreshing the known one",
			second.PaymentMethodID, first.PaymentMethodID)
	}
	if second.Last4 != "4243" || second.ExpYear != 2031 {
		t.Fatalf("the refresh did not land: %+v", second)
	}
	if !second.IsDefault {
		t.Fatal("a refresh must not demote the default card")
	}

	// A DIFFERENT provider id on the same wallet is an insert again, and with a
	// default already present it is not promoted.
	third, inserted, err := h.store.UpsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
		SubjectID: subject, MakeDefaultIfFirst: true, Now: fixedNow.Add(time.Second),
		Card: billing.ProviderPaymentMethod{Provider: billing.ProviderStripe, ID: "pm_second", Brand: "mastercard", Last4: "5555", ExpMonth: 2, ExpYear: 2032},
	})
	if err != nil {
		t.Fatalf("third upsert: %v", err)
	}
	if !inserted {
		t.Fatal("a new provider id must report inserted=true")
	}
	if third.IsDefault {
		t.Fatal("a second card must not be promoted while a default exists")
	}

	// The same provider id from ANOTHER wallet is refused, not re-pointed.
	other := h.subject(t, 2)
	if _, _, err := h.store.UpsertPaymentMethod(ctx, billing.UpsertPaymentMethodCommand{
		SubjectID: other, Card: card, Now: fixedNow,
	}); err == nil {
		t.Fatal("a provider id recorded on another wallet must be refused")
	}
}
