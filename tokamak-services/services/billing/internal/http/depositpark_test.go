package httpapi

import (
	"encoding/json"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestAParkedDepositTellsTheCallerItNeedsAHuman is plan §5 E5's caller-facing
// half.
//
// Parking is the machine admitting it has no safe automatic action left, and it
// is NOT a payment status: the provider has said nothing, and what happened is
// that we stopped asking. So the derived display status of a parked deposit is
// `pending` — which is correct, and which rendered in the customer UI as a
// spinner that would never resolve. "Pending, and a machine is still working on
// it" and "pending, and nothing will ever look at this again" were the same two
// words, and the second one is somebody's money.
//
// The assertion goes through JSON rather than through the struct on purpose: the
// wire shape is the contract, and a field the encoder drops is a field the
// customer does not have.
func TestAParkedDepositTellsTheCallerItNeedsAHuman(t *testing.T) {
	parkedAt := time.Date(2026, 2, 24, 9, 30, 0, 0, time.UTC)
	dep := billing.Deposit{
		DepositID:     "dep_parked",
		SubjectID:     "org_0000000000000001",
		PaymentStatus: billing.PaymentCheckoutCreated,
		ParkedAt:      &parkedAt,
		ParkReason: "the provider's idempotency retention lapsed before the crashed create " +
			"could be re-driven",
		CreatedAt: parkedAt.Add(-2 * time.Hour),
		UpdatedAt: parkedAt,
	}

	body := encodeDTO(t, depositToDTO(dep))
	if status, _ := body["status"].(string); status != "pending" {
		t.Fatalf("derived status = %q, want \"pending\": if a park has become a display "+
			"status, this test is testing the wrong thing", status)
	}
	needs, ok := body["needs_attention"]
	if !ok {
		t.Fatal("the caller-facing deposit carries no park indicator, so a payment that " +
			"needs a human is indistinguishable from one that is merely in flight")
	}
	if needs != true {
		t.Errorf("needs_attention = %v, want true", needs)
	}
	since, ok := body["needs_attention_since"].(string)
	if !ok {
		t.Fatal("needs_attention_since is missing; a customer told to contact support " +
			"cannot say since when")
	}
	if got, err := time.Parse(time.RFC3339Nano, since); err != nil {
		t.Errorf("needs_attention_since = %q, which is not a timestamp: %v", since, err)
	} else if !got.Equal(parkedAt) {
		t.Errorf("needs_attention_since = %s, want the park time %s", got, parkedAt)
	}

	// The park REASON stays on the ops surface. It is machine text about our own
	// idempotency window and provider bookkeeping, and this view does not publish
	// the sweep's internals (see the type comment on depositResponse).
	if _, leaked := body["park_reason"]; leaked {
		t.Error("the machine's park reason leaked onto the caller-facing view")
	}
}

// TestAnUnparkedDepositSaysSoExplicitly pins the other value.
//
// `needs_attention` is NOT `omitempty`: a consumer has to be able to read `false`
// as "checked, and no". An absent field would make "this build does not publish
// the flag" and "this payment is fine" the same bytes, which is the ambiguity the
// flag was added to remove.
func TestAnUnparkedDepositSaysSoExplicitly(t *testing.T) {
	body := encodeDTO(t, depositToDTO(billing.Deposit{
		DepositID:     "dep_healthy",
		PaymentStatus: billing.PaymentCheckoutCreated,
	}))
	needs, ok := body["needs_attention"]
	if !ok {
		t.Fatal("needs_attention is absent on a healthy deposit; false has to be on the wire")
	}
	if needs != false {
		t.Errorf("needs_attention = %v, want false", needs)
	}
	if _, present := body["needs_attention_since"]; present {
		t.Error("needs_attention_since is present on a deposit that was never parked")
	}
}

// TestTheOperatorViewStillCarriesTheParkReason keeps the ops surface whole: the
// customer gets a boolean, an operator gets the reason and the timestamp, and
// adding the first must not have replaced the second.
func TestTheOperatorViewStillCarriesTheParkReason(t *testing.T) {
	parkedAt := time.Date(2026, 2, 24, 9, 30, 0, 0, time.UTC)
	body := encodeDTO(t, opsDepositToDTO(billing.Deposit{
		DepositID:     "dep_parked",
		PaymentStatus: billing.PaymentCheckoutCreated,
		ParkedAt:      &parkedAt,
		ParkReason:    "no session recorded and the idempotency key has expired",
		CreatedAt:     parkedAt.Add(-time.Hour),
	}, parkedAt.Add(time.Hour)))
	if body["needs_attention"] != true {
		t.Error("the ops view lost the park indicator it embeds")
	}
	if body["park_reason"] == nil {
		t.Error("the ops view lost the park reason")
	}
	if body["parked_at"] == nil {
		t.Error("the ops view lost parked_at")
	}
}

func encodeDTO(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal the deposit view: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode the deposit view: %v", err)
	}
	return out
}

// TestAClosedParkedDepositNeedsNobody.
//
// `CloseDepositManually` does not clear `parked_at` — only the credit path
// does — so a deposit an operator has already ruled on keeps its park stamp
// forever. Deriving the caller-facing indicator from the stamp alone therefore
// told the customer "support has been notified" about a purchase support had
// already finished with, indefinitely, alongside the "closed by support" note
// in the same row.
//
// It also disagreed with the gauge an operator is paged from: `DepositGauges`
// applies `AND manually_closed_at IS NULL` to both parked subqueries, so the
// row was counted by nobody and announced to the customer.
func TestAClosedParkedDepositNeedsNobody(t *testing.T) {
	parkedAt := time.Date(2026, 2, 24, 9, 30, 0, 0, time.UTC)
	closedAt := parkedAt.Add(48 * time.Hour)
	dep := billing.Deposit{
		DepositID:         "dep_parked_then_closed",
		SubjectID:         "org_0000000000000001",
		PaymentStatus:     billing.PaymentCheckoutCreated,
		ParkedAt:          &parkedAt,
		ParkReason:        "the provider's idempotency retention lapsed",
		ManuallyClosedAt:  &closedAt,
		ManualCloseReason: "confirmed with the customer: the card was never charged",
		CreatedAt:         parkedAt.Add(-2 * time.Hour),
		UpdatedAt:         closedAt,
	}

	body := encodeDTO(t, depositToDTO(dep))
	if needs := body["needs_attention"]; needs != false {
		t.Errorf("needs_attention = %v, want false: an operator has already ruled on this "+
			"purchase, and a queue that still counts what somebody has dealt with only "+
			"ever grows", needs)
	}
	// The park is still VISIBLE — it is history, and support needs it — it just no
	// longer asks for anything.
	if since, ok := body["needs_attention_since"].(string); !ok || since == "" {
		t.Errorf("needs_attention_since = %v, want the park timestamp retained: withholding "+
			"the flag must not erase when the machine gave up", body["needs_attention_since"])
	}
	if reason, _ := body["manual_close_reason"].(string); reason == "" {
		t.Error("the manual close reason vanished from the caller's answer")
	}
}
