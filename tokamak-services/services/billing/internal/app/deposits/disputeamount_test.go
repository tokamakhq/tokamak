package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// TestARevisedDisputeAmountAfterADebitIsRefused pins the one shape B4a
// deliberately will not absorb.
//
// The provider withdrew an amount, we debited the customer against it, and the
// provider now reports a different amount. What Stripe took and what the wallet
// was charged are supposed to be reconcilable, so a divergence is a human's
// problem — not something to keep quiet by preferring our own stored figure.
//
// (The earlier implementation wrote `amount = CASE WHEN debit_settled_at IS NULL
// THEN $new ELSE amount END`, which is defensive in the wrong direction: the
// state the schema trigger exists to page about could never reach the trigger.)
func TestARevisedDisputeAmountAfterADebitIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4C1)
	_, sess := h.creditedDeposit(t, subject, "revised", principal100)

	d := h.stripe.openDispute(sess.ID, "du_b4c1", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4c1", "charge.dispute.created", d))
	before := h.disputeRow(t, "du_b4c1")
	assertAmount(t, "the debited amount", before.DebitedAmount, principal100)

	// The provider revises the withdrawal downwards and sends an update.
	d.AmountMinor = gross100Minor / 2
	h.deliver(t, disputeEvent("evt_b4c1_revised", "charge.dispute.updated", d))

	if state := h.inboxState(t, "evt_b4c1_revised"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: a revised withdrawal must page", state)
	}
	after := h.disputeRow(t, "du_b4c1")
	assertAmount(t, "the recorded amount", after.Amount, before.Amount.String())
	assertAmount(t, "the debited amount", after.DebitedAmount, principal100)
	if got := h.countEffects(t, "reversal", "du_b4c1"); got != 1 {
		t.Errorf("reversal effects = %d, want exactly 1: the refusal must move no money", got)
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "0")

	// A refreshed amount BEFORE any debit is fine, though: Stripe can revise an
	// inquiry it has not withdrawn against.
	inq := h.stripe.openDispute(sess.ID, "du_b4c1_inq", "warning_needs_response", 1000)
	h.deliver(t, disputeEvent("evt_b4c1_inq", "charge.dispute.created", inq))
	inq.AmountMinor = 2000
	h.deliver(t, disputeEvent("evt_b4c1_inq2", "charge.dispute.updated", inq))
	revised := h.disputeRow(t, "du_b4c1_inq")
	assertAmount(t, "the inquiry's refreshed amount", revised.Amount, "20")
	if revised.DebitApplied() {
		t.Error("an inquiry must still not be debited")
	}
	h.assertInvariants(t)
}

// TestAPreventedDisputeTakesNothingAndHoldsNothing pins the status Stripe uses
// when a chargeback was stopped before it happened — typically because the charge
// was refunded first (Visa's rapid dispute resolution and friends).
//
// Nothing was withdrawn, so nothing is debited and no freeze is held: it is
// terminal on arrival. The money movement, if there was one, arrives on the REFUND
// path with its own key, and the two compose without either double-counting —
// which is the whole reason the exposure cap exists.
func TestAPreventedDisputeTakesNothingAndHoldsNothing(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4C4)
	depositID, sess := h.creditedDeposit(t, subject, "prevented", principal100)

	d := h.stripe.openDispute(sess.ID, "du_b4c4", "prevented", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4c4", "charge.dispute.created", d))

	row := h.disputeRow(t, "du_b4c4")
	if row.State != billing.DisputePrevented {
		t.Errorf("dispute state = %s, want PREVENTED", row.State)
	}
	if row.ClosedAt == nil {
		t.Error("PREVENTED is terminal, so the dispute must be closed")
	}
	if row.DebitApplied() {
		t.Error("a prevented dispute withdrew nothing; it must not be debited")
	}
	if got := h.countEffects(t, "reversal", "du_b4c4"); got != 0 {
		t.Errorf("reversal effects = %d, want 0", got)
	}
	w := h.wallet(t, subject)
	if w.Frozen() {
		t.Error("a prevented dispute holds no freeze: there is nothing to adjudicate")
	}
	assertAmount(t, "ledger balance", w.LedgerBalance, principal100)

	// And the refund that prevented it reverses on its own key, once.
	h.stripe.refundCharge(sess.ID, "re_b4c4", gross100Minor, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4c4_refund", sess, false, nil))
	assertAmount(t, "ledger balance after the refund", h.wallet(t, subject).LedgerBalance, "0")
	assertAmount(t, "refunded_total", h.deposit(t, depositID).RefundedTotal, principal100)
	assertAmount(t, "reversed_total", h.deposit(t, depositID).ReversedTotal, "0")
	h.assertInvariants(t)
}

// TestAFreezeOverrideIsTheOnlyWayPastSomebodyElsesHold pins the operator escape
// hatch and the thing it deliberately does not do.
//
// A manual unfreeze releases the OPERATOR's hold and leaves a dispute's in place
// — that separation is the whole point of the hold model. The override clears
// everything, names what it cleared, and does NOT touch the dispute rows: the
// dispute is still open at the provider.
func TestAFreezeOverrideIsTheOnlyWayPastSomebodyElsesHold(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4C2)
	_, sess := h.creditedDeposit(t, subject, "override", principal100)
	d := h.stripe.openDispute(sess.ID, "du_b4c2", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4c2", "charge.dispute.created", d))

	// A plain manual unfreeze releases a hold this operator never placed —
	// i.e. nothing — and leaves the wallet frozen.
	if _, err := h.store.SetFreeze(ctx, billing.FreezeCommand{
		SubjectID: subject, Freeze: false,
		Reason: "customer complained", Actor: "support@tokamak.test", Now: h.now,
	}); err != nil {
		t.Fatalf("a manual unfreeze must not error: %v", err)
	}
	if !h.wallet(t, subject).Frozen() {
		t.Fatal("a manual unfreeze must not clear a dispute's hold")
	}

	// The override clears it, and says what it cleared.
	res, err := h.store.ReleaseFreezeHold(ctx, billing.ReleaseFreezeHoldCommand{
		SubjectID: subject, Force: true,
		Reason: "provider confirmed the dispute is abandoned; unblocking the customer",
		Actor:  "oncall@tokamak.test", Now: h.now,
	})
	if err != nil {
		t.Fatalf("override: %v", err)
	}
	if !res.ThawedWallet || len(res.ReleasedHolds) != 1 {
		t.Errorf("override released %v (thawed=%v), want exactly the dispute hold",
			res.ReleasedHolds, res.ThawedWallet)
	}
	if h.wallet(t, subject).Frozen() {
		t.Error("the wallet must be thawed after an override")
	}
	// The dispute is untouched: it is still open at the provider, and the override
	// made a smaller claim than "this dispute is over".
	if got := h.disputeRow(t, "du_b4c2").State; got != billing.DisputeNeedsResponse {
		t.Errorf("dispute state = %s, want NEEDS_RESPONSE: an override is not a verdict", got)
	}
	// An override with no actor is refused: it clears holds this process did not
	// place.
	if _, err := h.store.ReleaseFreezeHold(ctx, billing.ReleaseFreezeHoldCommand{
		SubjectID: subject, Force: true, Reason: "no actor", Now: h.now,
	}); err == nil {
		t.Error("an unattributed override must be refused")
	}
	h.assertInvariants(t)
}

// TestTheFreezeInvariantCatchesADivergentColumn pins the reconciliation check.
//
// The dangerous half is FROZEN WITH NO HOLDS: the next release on that wallet
// would find an empty set, and the release path refuses to derive a thaw from a
// release that released nothing — so without this check the state would be
// survivable and invisible. The test writes the divergence the way a repair
// script would, which is the only way to reach it.
func TestTheFreezeInvariantCatchesADivergentColumn(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	subject := h.subject(t, 0xB4C3)
	h.creditedDeposit(t, subject, "diverge", principal100)

	if failures, err := h.store.CheckWalletInvariants(ctx, subject); err != nil || len(failures) > 0 {
		t.Fatalf("a healthy wallet must be clean: %v %v", failures, err)
	}
	// Frozen by hand, with no hold to account for it.
	if _, err := h.pool(t).Exec(ctx,
		`UPDATE wallets SET frozen_at = now(), frozen_reason = 'typed at 3am' WHERE org_public_id = $1`,
		subject); err != nil {
		t.Fatal(err)
	}
	failures, err := h.store.CheckWalletInvariants(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].Rule != "B4a-freeze-holds" {
		t.Fatalf("invariant failures = %v, want one B4a-freeze-holds violation", failures)
	}
	// And an unreleased hold on a thawed wallet is the other direction: something
	// is holding it and admission is letting traffic through.
	if _, err := h.pool(t).Exec(ctx,
		`UPDATE wallets SET frozen_at = NULL, frozen_reason = NULL WHERE org_public_id = $1`,
		subject); err != nil {
		t.Fatal(err)
	}
	w := h.wallet(t, subject)
	if _, err := h.pool(t).Exec(ctx, `
INSERT INTO wallet_freeze_holds (wallet_id, org_public_id, hold_kind, hold_key, reason, placed_at)
VALUES ($1, $2, 'manual', 'operator', 'orphaned', $3)`,
		w.WalletID, subject, h.now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	failures, err = h.store.CheckWalletInvariants(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].Rule != "B4a-freeze-holds" {
		t.Fatalf("invariant failures = %v, want one B4a-freeze-holds violation", failures)
	}
}
