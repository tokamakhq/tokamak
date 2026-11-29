package ledger

import (
	"context"
	"fmt"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestDisputeDiscoveryWatermarkRoundTrips pins the store half of plan §5.7: one
// row per provider, absent until the first pass writes it, and the window's
// CHECK refused with a message.
func TestDisputeDiscoveryWatermarkRoundTrips(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, found, err := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderAirwallex); err != nil || found {
		t.Fatalf("a provider with no pass yet has no watermark: found=%v err=%v", found, err)
	}
	at := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	wm := billing.DisputeDiscoveryWatermark{Provider: billing.ProviderAirwallex, UpdatedAt: at, Window: billing.DisputeDiscoveryWindowStart}
	if err := h.store.PutDisputeDiscoveryWatermark(ctx, wm); err != nil {
		t.Fatal(err)
	}
	got, found, err := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderAirwallex)
	if err != nil || !found {
		t.Fatalf("read after put: found=%v err=%v", found, err)
	}
	if !got.UpdatedAt.Equal(at) || got.Window != billing.DisputeDiscoveryWindowStart || got.AdvancedAt != nil {
		t.Fatalf("watermark = %+v", got)
	}
	advanced := at.Add(time.Hour)
	wm.UpdatedAt = at.Add(7 * 24 * time.Hour)
	wm.Window = time.Hour
	wm.AdvancedAt = &advanced
	if err := h.store.PutDisputeDiscoveryWatermark(ctx, wm); err != nil {
		t.Fatal(err)
	}
	got, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderAirwallex)
	if !got.UpdatedAt.Equal(wm.UpdatedAt) || got.Window != time.Hour || got.AdvancedAt == nil || !got.AdvancedAt.Equal(advanced) {
		t.Fatalf("advanced watermark = %+v", got)
	}
	// A STALE write — an overlapping pass or a retry carrying an earlier
	// watermark — never moves it backwards.
	stale := wm
	stale.UpdatedAt = wm.UpdatedAt.Add(-time.Hour)
	stale.Window = 2 * time.Hour
	if err := h.store.PutDisputeDiscoveryWatermark(ctx, stale); err != nil {
		t.Fatal(err)
	}
	got, _, _ = h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderAirwallex)
	if !got.UpdatedAt.Equal(wm.UpdatedAt) || got.Window != time.Hour {
		t.Fatalf("a stale write moved the watermark: %+v", got)
	}
	if _, found, _ := h.store.ReadDisputeDiscoveryWatermark(ctx, billing.ProviderStripe); found {
		t.Fatal("watermarks are per provider")
	}
	if err := h.store.PutDisputeDiscoveryWatermark(ctx, billing.DisputeDiscoveryWatermark{Provider: billing.ProviderStripe, UpdatedAt: at}); err == nil {
		t.Fatal("a zero window must be refused")
	}
	if err := h.store.PutDisputeDiscoveryWatermark(ctx, billing.DisputeDiscoveryWatermark{Provider: "paypal", UpdatedAt: at, Window: time.Hour}); err == nil {
		t.Fatal("an unknown provider must be refused")
	}
}

// TestBindParkedProviderCustomerOnlyMovesAParkedRow pins plan §5.5's operator
// verb: a parked row binds and audits in one transaction; anything else refuses.
func TestBindParkedProviderCustomerOnlyMovesAParkedRow(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 1)
	w := h.wallet(t, subject)
	pool := h.rawPool(t)
	cmd := billing.BindProviderCustomerCommand{
		SubjectID: subject, Provider: billing.ProviderAirwallex, CustomerID: "cus_found",
		Actor: "oncall", OnBehalfOf: "ticket-1", Reason: "found at the provider", Now: fixedNow,
	}
	// No row at all: refused, nothing written.
	if err := h.store.BindParkedProviderCustomer(ctx, cmd); billing.AsProtocolError(err) == nil ||
		billing.AsProtocolError(err).Code != billing.CodeOperatorReview {
		t.Fatalf("no binding row must refuse with operator_review, got %v", err)
	}
	// A creating row: refused (it recovers on the next purchase).
	if _, err := pool.Exec(ctx, fmt.Sprintf(`INSERT INTO %q.wallet_provider_customers
  (wallet_id, provider, state, attempts, created_at, updated_at)
VALUES ($1::uuid, 'airwallex', 'creating', 1, now(), now())`, h.schema), w.WalletID); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BindParkedProviderCustomer(ctx, cmd); err == nil {
		t.Fatal("a creating row must not be bound by hand")
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`UPDATE %q.wallet_provider_customers
SET state = 'parked', attempts = 3, park_reason = 'ambiguous thrice' WHERE wallet_id = $1::uuid`, h.schema), w.WalletID); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BindParkedProviderCustomer(ctx, cmd); err != nil {
		t.Fatalf("binding a parked row: %v", err)
	}
	customers, err := h.store.ReadProviderCustomers(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if customers[billing.ProviderAirwallex] != "cus_found" {
		t.Fatalf("bound customers = %v", customers)
	}
	var state, reason string
	var audits int
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT state, coalesce(park_reason,'') FROM %q.wallet_provider_customers
WHERE wallet_id = $1::uuid AND provider = 'airwallex'`, h.schema), w.WalletID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != "bound" || reason != "" {
		t.Fatalf("row = %s / %q, want bound with the park reason cleared", state, reason)
	}
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %q.billing_ops_audit
WHERE action = 'provider_customer_bind' AND target_id = $1 AND actor = 'oncall' AND on_behalf_of = 'ticket-1'
  AND detail->>'provider_customer_id' = 'cus_found' AND detail->>'park_reason' = 'ambiguous thrice'`, h.schema), w.WalletID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("audit rows = %d, want 1", audits)
	}
	// Bound is write-once: a second bind is refused.
	cmd.CustomerID = "cus_other"
	if err := h.store.BindParkedProviderCustomer(ctx, cmd); err == nil {
		t.Fatal("a bound row must not be re-bound")
	}
	// The Stripe mirror column is untouched by an Airwallex bind.
	if got := h.wallet(t, subject); got.StripeCustomerID != "" {
		t.Fatalf("stripe mirror = %q, want empty", got.StripeCustomerID)
	}
}
