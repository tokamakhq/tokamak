package deposits_test

import (
	"context"
	"testing"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The human an operator acts FOR.
//
// C3 made the audited actor the verified principal, and the body's
// `on_behalf_of` was then logged, echoed and stored nowhere — so an
// investigation that starts from the audit row found who pressed the button and
// had to grep logs for who asked. These tests read the COLUMN back after each
// verb: the name is on the row beside the actor, and it is never the actor.

func (h *harness) onBehalfOfOfAudit(t *testing.T, action, targetID string) (actor, onBehalfOf string) {
	t.Helper()
	if err := h.pool(t).QueryRow(context.Background(), `
SELECT actor, coalesce(on_behalf_of, '') FROM billing_ops_audit
 WHERE action = $1 AND target_id = $2 ORDER BY created_at DESC, id DESC LIMIT 1`,
		action, targetID).Scan(&actor, &onBehalfOf); err != nil {
		t.Fatal(err)
	}
	return actor, onBehalfOf
}

func TestAManualCloseRecordsWhoAsked(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x0B14)
	res := h.create(t, subject, "close-obo", "25.00")

	if _, err := h.store.CloseDepositManually(ctx, billing.CloseDepositCommand{
		DepositID: res.DepositID, Actor: "tokamak-billing-ops:0a1b2c3d",
		OnBehalfOf: "ticket-4471", Reason: "customer abandoned checkout", Now: h.now,
	}); err != nil {
		t.Fatalf("close: %v", err)
	}
	actor, obo := h.onBehalfOfOfAudit(t, "deposit_manual_close", res.DepositID)
	if actor != "tokamak-billing-ops:0a1b2c3d" {
		t.Errorf("actor = %q; the audited actor must stay the verified principal", actor)
	}
	if obo != "ticket-4471" {
		t.Errorf("on_behalf_of = %q, want %q recorded beside the actor", obo, "ticket-4471")
	}
}

func TestAnUnnamedOperatorLeavesOnBehalfOfNull(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x0B15)
	res := h.create(t, subject, "close-anon", "25.00")

	if _, err := h.store.CloseDepositManually(ctx, billing.CloseDepositCommand{
		DepositID: res.DepositID, Actor: "ops", OnBehalfOf: "   ", Reason: "abandoned", Now: h.now,
	}); err != nil {
		t.Fatalf("close: %v", err)
	}
	var isNull bool
	if err := h.pool(t).QueryRow(ctx, `
SELECT on_behalf_of IS NULL FROM billing_ops_audit
 WHERE action = 'deposit_manual_close' AND target_id = $1 ORDER BY id DESC LIMIT 1`,
		res.DepositID).Scan(&isNull); err != nil {
		t.Fatal(err)
	}
	if !isNull {
		t.Error("a blank on_behalf_of must be stored as NULL (not recorded), not as whitespace")
	}
}

func TestARefundRecordsWhoAskedOnTheOrderAndTheAudit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0x0B16)
	dep, _ := creditedDeposit(t, h, subject, "refund-obo", "25.00")

	out, err := h.svc.RefundDeposit(ctx, deposits.RefundDepositRequest{
		DepositID: dep.DepositID, Actor: "tokamak-billing-ops:0a1b2c3d",
		OnBehalfOf: "ticket-9", Reason: "customer asked for their money back",
	})
	if err != nil {
		t.Fatalf("refund: %v", err)
	}
	if out.Order.OnBehalfOf != "ticket-9" {
		t.Errorf("order.OnBehalfOf = %q, want %q read back from the row", out.Order.OnBehalfOf, "ticket-9")
	}
	var stored string
	if err := h.pool(t).QueryRow(ctx,
		`SELECT coalesce(on_behalf_of,'') FROM refund_orders WHERE refund_order_id = $1::uuid`,
		out.Order.RefundOrderID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != "ticket-9" {
		t.Errorf("refund_orders.on_behalf_of = %q, want %q", stored, "ticket-9")
	}
	actor, obo := h.onBehalfOfOfAudit(t, "deposit_refund", dep.DepositID)
	if actor != "tokamak-billing-ops:0a1b2c3d" || obo != "ticket-9" {
		t.Errorf("audit row actor/on_behalf_of = %q/%q, want the principal and %q", actor, obo, "ticket-9")
	}
}
