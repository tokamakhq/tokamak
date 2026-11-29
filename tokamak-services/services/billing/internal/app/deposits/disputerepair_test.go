package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// The repair and precedence half of the B4a gate suite.
//
// Everything here answers a question of the form "what happens when the thing
// that should have told us never did, or told us twice" — a lost closure event, a
// redelivery after a human intervened, a refund notification that names no charge.
// They are separated from dispute_test.go because they share no arrangement with
// the money-movement tests: each one builds a specific FAILURE of the provider's
// notification stream and asserts the system converges anyway.

// TestAnAuditedOverrideSurvivesARedeliveredDisputeEvent is the freeze-override
// suppression.
//
// The sequence is ordinary and the first implementation lost to it. A chargeback
// freezes a wallet; an operator judges the customer good, records a reason, and
// overrides the freeze; the dispute is STILL OPEN at Stripe, so the next
// redelivery — or the next reconcile sweep — re-reads it, correctly concludes "this
// dispute is open", and re-freezes. The human decision is undone by a retry, and
// nothing in the logs looks like a decision being reversed.
//
// So the override is recorded ON THE HOLD (`force_released`) and the dispute
// acquire path consults it. What it must NOT become is a blanket exemption: a
// DIFFERENT chargeback on the same wallet takes its own key and freezes normally,
// which the second half of this test pins.
func TestAnAuditedOverrideSurvivesARedeliveredDisputeEvent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D1)
	_, sess := h.creditedDeposit(t, subject, "override", principal100)

	d := h.stripe.openDispute(sess.ID, "du_b4d1", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4d1_created", "charge.dispute.created", d))
	if !h.wallet(t, subject).Frozen() {
		t.Fatal("the dispute must freeze the wallet before the override can be tested")
	}

	// The audited override. It clears every hold and thaws the wallet.
	if _, err := h.store.SetFreeze(context.Background(), billing.FreezeCommand{
		SubjectID: subject, Freeze: false, Force: true,
		Actor: "ops:alice", Reason: "known-good customer; chargeback is being contested",
		Now: h.now,
	}); err != nil {
		t.Fatalf("audited freeze override: %v", err)
	}
	if h.wallet(t, subject).Frozen() {
		t.Fatal("an audited override must thaw the wallet")
	}

	// Stripe redelivers the SAME notification, and then the sweep re-reads the same
	// still-open dispute. Neither may re-freeze.
	h.deliver(t, disputeEvent("evt_b4d1_redelivered", "charge.dispute.updated", d))
	h.advance(2 * time.Hour)
	if _, err := h.svc.SweepDisputes(context.Background(), time.Hour, 100); err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}
	w := h.wallet(t, subject)
	if w.Frozen() {
		t.Errorf("a redelivery re-froze a wallet an operator had deliberately thawed (reason %q)",
			w.FrozenReason)
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 0 {
		t.Errorf("active freeze holds = %d, want 0: the override released them", len(holds))
	}
	// The MONEY is untouched by all of this. An override is a decision about
	// admission, not about the ledger: the reversal stands until the dispute closes.
	if got := h.countEffects(t, "reversal", "du_b4d1"); got != 1 {
		t.Errorf("reversal effects = %d, want 1: an override must not undo the debit", got)
	}

	// A SECOND chargeback still freezes. The override covered one dispute, not the
	// customer.
	_, sessB := h.creditedDeposit(t, subject, "override2", principal100)
	dB := h.stripe.openDispute(sessB.ID, "du_b4d1_b", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4d1_b", "charge.dispute.created", dB))
	if !h.wallet(t, subject).Frozen() {
		t.Error("an override on one dispute must not exempt the wallet from the next one")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 1 || holds[0].Key != "du_b4d1_b" {
		t.Errorf("active holds = %+v, want exactly the new dispute's", holds)
	}
	h.assertInvariants(t)
}

// TestAnOverriddenInquiryThatEscalatesFreezesAgain is the LIMIT of the override.
//
// Stripe announces an inquiry and a chargeback under ONE dispute id, and an
// inquiry withdraws nothing — so overriding the freeze an inquiry took is a
// reasonable thing for an operator to do. If that same inquiry then escalates and
// the money actually leaves, a suppression keyed only on the dispute id would go
// on honouring a decision made when nothing had been withdrawn: the wallet trades
// against a chargeback that has taken funds, and the override's own audit line is
// the only trace of why.
//
// So the override is bounded in time by the withdrawal it covers. Granted after
// the debit it suppresses forever; granted before, the debit supersedes it.
func TestAnOverriddenInquiryThatEscalatesFreezesAgain(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D6)
	_, sess := h.creditedDeposit(t, subject, "escalate", principal100)

	inquiry := h.stripe.openDispute(sess.ID, "du_b4d6", "warning_needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4d6_inquiry", "charge.dispute.created", inquiry))
	if got := h.countEffects(t, "reversal", "du_b4d6"); got != 0 {
		t.Fatalf("an inquiry withdrew %d reversals; it must withdraw nothing", got)
	}

	// The operator overrides the inquiry's freeze. Nothing has left the account.
	if _, err := h.store.SetFreeze(context.Background(), billing.FreezeCommand{
		SubjectID: subject, Freeze: false, Force: true,
		Actor: "ops:bob", Reason: "inquiry only; no funds withdrawn",
		Now: h.now,
	}); err != nil {
		t.Fatalf("audited freeze override: %v", err)
	}
	// A redelivery of the inquiry stays suppressed: still nothing withdrawn.
	h.deliver(t, disputeEvent("evt_b4d6_again", "charge.dispute.updated", inquiry))
	if h.wallet(t, subject).Frozen() {
		t.Error("an inquiry redelivery must not re-freeze past the override")
	}

	// It escalates. The money leaves, which is news the operator did not have.
	h.advance(time.Hour)
	escalated := h.stripe.setDisputeStatus("du_b4d6", "needs_response")
	h.deliver(t, disputeEvent("evt_b4d6_escalated", "charge.dispute.updated", escalated))

	w := h.wallet(t, subject)
	if !w.Frozen() {
		t.Error("an escalation that withdraws funds must freeze again: the override was " +
			"granted when nothing had been taken")
	}
	if w.FrozenReason != "dispute du_b4d6" {
		t.Errorf("frozen_reason = %q, want the escalated dispute", w.FrozenReason)
	}
	if got := h.countEffects(t, "reversal", "du_b4d6"); got != 1 {
		t.Errorf("reversal effects after escalation = %d, want 1", got)
	}
	// And a redelivery of the ESCALATED state does not thaw it again: the override
	// is older than the withdrawal, so it no longer covers it.
	h.deliver(t, disputeEvent("evt_b4d6_escalated_again", "charge.dispute.updated", escalated))
	if !h.wallet(t, subject).Frozen() {
		t.Error("a superseded override must stay superseded")
	}
	h.assertInvariants(t)
}

// TestTheSweepClosesADisputeWhoseClosureEventWasLost is the freeze's way out when
// the provider's notification never arrives.
//
// A freeze is the harshest thing this service does to a paying customer, and the
// first version of the sweep only COUNTED frozen wallets: a lost
// `charge.dispute.closed` left one frozen indefinitely, with a human noticing a
// gauge as the only route back. Stripe retries webhooks and then gives up, so this
// is a state the system reaches on its own.
//
// The sweep therefore re-reads disputes that have been open past the alert
// threshold and runs them through the ordinary settlement. Here the provider has
// already recorded a WIN, so the repair compensates the reversal and releases the
// hold — the same outcome the missing event would have produced.
func TestTheSweepClosesADisputeWhoseClosureEventWasLost(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D2)
	depositID, sess := h.creditedDeposit(t, subject, "lostclose", principal100)
	h.spend(t, subject, "b4d2", "40")

	d := h.stripe.openDispute(sess.ID, "du_b4d2", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4d2_created", "charge.dispute.created", d))
	if !h.wallet(t, subject).Frozen() {
		t.Fatal("the dispute must freeze the wallet")
	}

	// The dispute is WON at the provider and the closure webhook is never delivered.
	h.stripe.setDisputeStatus("du_b4d2", "won")

	// A sweep run BEFORE the threshold must leave it alone: re-reading every open
	// chargeback on every pass is a provider call per dispute per sweep forever.
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 100); err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}
	if h.disputeRow(t, "du_b4d2").State != billing.DisputeNeedsResponse {
		t.Error("a young dispute must not be re-read by the sweep")
	}

	// Past the threshold, the sweep repairs it.
	h.advance(48 * time.Hour)
	open, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 100)
	if err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}
	if open != 0 {
		t.Errorf("open disputes after the repair = %d, want 0 — the gauge must describe "+
			"the world after the sweep, not before it", open)
	}
	row := h.disputeRow(t, "du_b4d2")
	if row.State != billing.DisputeWon {
		t.Errorf("dispute state = %s, want WON", row.State)
	}
	if !row.Compensated() {
		t.Error("the repair must compensate the reversal, exactly as the lost event would have")
	}
	w := h.wallet(t, subject)
	if w.Frozen() {
		t.Errorf("the wallet is still frozen (%q) after its only dispute was found closed",
			w.FrozenReason)
	}
	// The round trip left no residue: 100 credited, 40 spent, 60 held.
	assertAmount(t, "ledger balance", w.LedgerBalance, "60")
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	assertAmount(t, "restored exposure", h.deposit(t, depositID).ReversibleExposure, principal100)
	h.assertInvariants(t)
}

// TestTheSweepFindsAnEscalationNobodyToldUsAbout is the candidate set, and it is
// the expensive direction of a lost webhook.
//
// Stripe carries an inquiry and a chargeback under ONE dispute id, and an inquiry
// that closes is closed LOCALLY while remaining reopenable at the provider. A sweep
// that re-read only locally-open disputes could never see the escalation: the money
// leaves, the wallet is not frozen, no reversal is applied, and nothing in the
// system is looking at that row again.
func TestTheSweepFindsAnEscalationNobodyToldUsAbout(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D9)
	depositID, sess := h.creditedDeposit(t, subject, "escalated", principal100)

	inquiry := h.stripe.openDispute(sess.ID, "du_b4d9", "warning_needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4d9_inquiry", "charge.dispute.created", inquiry))
	closed := h.stripe.setDisputeStatus("du_b4d9", "warning_closed")
	h.deliver(t, disputeEvent("evt_b4d9_closed", "charge.dispute.closed", closed))
	if h.wallet(t, subject).Frozen() {
		t.Fatal("a closed inquiry must release its freeze")
	}
	if h.disputeRow(t, "du_b4d9").State != billing.DisputeWarningClosed {
		t.Fatalf("state = %s, want WARNING_CLOSED", h.disputeRow(t, "du_b4d9").State)
	}

	// It escalates at the provider and THAT webhook is the one that never arrives.
	h.stripe.setDisputeStatus("du_b4d9", "needs_response")
	h.advance(48 * time.Hour)
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 100); err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}

	row := h.disputeRow(t, "du_b4d9")
	if row.State != billing.DisputeNeedsResponse {
		t.Errorf("state after the sweep = %s, want NEEDS_RESPONSE: the escalation was missed", row.State)
	}
	if !row.DebitApplied() {
		t.Error("the escalation withdrew funds, so the sweep owed a debit")
	}
	if got := h.countEffects(t, "reversal", "du_b4d9"); got != 1 {
		t.Errorf("reversal effects = %d, want 1", got)
	}
	if !h.wallet(t, subject).Frozen() {
		t.Error("a live chargeback must freeze the wallet, whichever path discovered it")
	}
	assertAmount(t, "exposure", h.deposit(t, depositID).ReversibleExposure, "0")
	// The repair is DURABLY recorded, not just logged: a machine moved money on its
	// own initiative and that has to be answerable months later.
	if got := h.countAudit(t, "dispute_sweep_settled", "du_b4d9"); got != 1 {
		t.Errorf("sweep audit rows = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestTheSweepRotatesThroughMoreDisputesThanItsCapAllows pins the ordering.
//
// The batch is bounded, so ordering decides who is ever looked at. Oldest-first
// re-reads the same first page on every pass and never reaches the page after it —
// which starves exactly the disputes an operator is waiting on, and does so
// silently, because every sweep reports a healthy run. Ordering by LAST ATTEMPT
// turns the same bounded batch into a queue.
func TestTheSweepRotatesThroughMoreDisputesThanItsCapAllows(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4DA)
	// Two disputes that are genuinely still open — so they stay in the candidate set
	// pass after pass — and one behind them whose WON verdict never arrived.
	ids := []string{"du_b4da_a", "du_b4da_b", "du_b4da_c"}
	for _, id := range ids {
		_, sess := h.creditedDeposit(t, subject, "rot"+id[len(id)-1:], principal100)
		d := h.stripe.openDispute(sess.ID, id, "needs_response", gross100Minor)
		h.deliver(t, disputeEvent("evt_b4da_"+id, "charge.dispute.created", d))
	}
	h.stripe.setDisputeStatus("du_b4da_c", "won")
	h.advance(48 * time.Hour)

	// A batch of two. It spends itself on the two disputes that are not going to
	// change, which is precisely the situation age-ordering never recovers from.
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 2); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	if got := h.disputeRow(t, "du_b4da_c").State; got != billing.DisputeNeedsResponse {
		t.Fatalf("dispute c = %s after one batch of two, want it still unvisited", got)
	}

	// The second pass must reach it rather than re-reading the same two. No clock
	// advance: the rotation is driven by the attempt stamp, not by time.
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 2); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := h.disputeRow(t, "du_b4da_c").State; got != billing.DisputeWon {
		t.Errorf("dispute c = %s after two batches, want WON: the batch did not rotate past "+
			"the two disputes that never change", got)
	}
	// The two that are still open kept their freeze; the one that was won released
	// its own, and the wallet stays frozen because the others hold it.
	if !h.wallet(t, subject).Frozen() {
		t.Error("two disputes are still open, so the wallet must still be held")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 2 {
		t.Errorf("active freeze holds = %d, want 2", len(holds))
	}
	h.assertInvariants(t)
}

// TestARefundEventWithNoChargeResolvesThroughItsPaymentIntent covers the refund
// object whose `charge` is absent.
//
// It is nullable in Stripe's schema, and `charge.refund.updated` is the ONLY event
// that announces an asynchronous refund settling. The first version classified such
// an event as "nothing to do", which is the wrong disposition for a withdrawal
// notification in the most expensive way available: the credit stays spendable for
// money that has gone back to the customer, and no retry ever revisits it because
// the event was answered 200.
//
// The refund's payment intent is our own unique column, so the deposit it belongs
// to names the charge to re-read.
func TestARefundEventWithNoChargeResolvesThroughItsPaymentIntent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D3)
	_, sess := h.creditedDeposit(t, subject, "nocharge", principal100)

	r := h.stripe.refundCharge(sess.ID, "re_b4d3", gross100Minor, "succeeded")
	h.deliver(t, refundUpdatedEventWithoutCharge("evt_b4d3", r, sess.PaymentIntentID))

	if state := h.inboxState(t, "evt_b4d3"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
	assertAmount(t, "ledger balance after the refund", h.wallet(t, subject).LedgerBalance, "0")
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4d3")); got != 1 {
		t.Errorf("reversal effects = %d, want exactly 1", got)
	}
	h.assertInvariants(t)
}

// TestAThinRefundPayloadIsPlacedByAskingTheProvider is the authority rule applied
// to attribution rather than to amounts.
//
// A refund notification whose payload carries no charge — and, in the second case,
// no payment intent either — is not a fact about the money; it is a serialization
// choice. The provider will answer the question directly, and refusing a WITHDRAWAL
// because the bytes were thin means credit stays spendable for money that has left.
// So the refund object is re-read, exactly as a dispute is.
func TestAThinRefundPayloadIsPlacedByAskingTheProvider(t *testing.T) {
	for _, tc := range []struct {
		name string
		// hideCharge makes the PROVIDER's refund object omit its charge too, so the
		// only route left is the payment intent — one of our own unique columns.
		hideCharge bool
	}{
		{"the provider knows the charge", false},
		{"only the payment intent survives", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			subject := h.subject(t, 0xB4D4)
			_, sess := h.creditedDeposit(t, subject, "thin", principal100)

			r := h.stripe.refundCharge(sess.ID, "re_b4d4", gross100Minor, "succeeded")
			h.stripe.hideRefundCharge(tc.hideCharge)
			// The event names NEITHER id. Everything comes from the re-read.
			h.deliver(t, refundUpdatedEventWithoutCharge("evt_b4d4", r, ""))

			if state := h.inboxState(t, "evt_b4d4"); state != "processed" {
				t.Errorf("inbox state = %q, want processed", state)
			}
			assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "0")
			if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4d4")); got != 1 {
				t.Errorf("reversal effects = %d, want exactly 1", got)
			}
			h.assertInvariants(t)
		})
	}
}

// TestARefundTheProviderCannotPlaceEitherIsRefused is what keeps the re-read from
// becoming a guess.
//
// When the provider itself reports a refund with no charge and no payment intent,
// there is nothing left to resolve through. There is no safe default: applying it
// to any deposit would take credit from a customer chosen arbitrarily, and filing
// it as handled would lose the withdrawal. So it is refused, recorded, and left
// visible.
func TestARefundTheProviderCannotPlaceEitherIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4DB)
	h.creditedDeposit(t, subject, "unplaceable", principal100)
	before := h.wallet(t, subject)

	// A refund against a charge no session of ours owns: another product on the same
	// Stripe account, or a hole in our own provenance.
	orphan := h.stripe.plantOrphanRefund("re_b4db", "ch_nobody_owns", gross100Minor)
	h.deliver(t, refundUpdatedEventWithoutCharge("evt_b4db", orphan, ""))

	if state := h.inboxState(t, "evt_b4db"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: an unresolvable withdrawal is not 'handled'", state)
	}
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4db")); got != 0 {
		t.Errorf("reversal effects = %d, want 0", got)
	}
	if after := h.wallet(t, subject); after.LedgerBalance != before.LedgerBalance {
		t.Errorf("ledger balance moved from %s to %s on an unresolvable refund",
			before.LedgerBalance, after.LedgerBalance)
	}
	h.assertInvariants(t)
}

// TestARefundTheResolvedChargeDoesNotOwnIsRefused closes the loop the indirect
// resolution opens.
//
// `refundChargeID` answers "which charge does this deposit own" through the
// refund's payment intent, and an intent can in principle carry more than one
// charge. A refund against a sibling charge would then be answered by enumerating
// the WRONG charge's refunds, finding nothing settled, and filing the event as
// handled — a withdrawal lost silently, which is the exact failure this flow
// exists to prevent. So the refund the event named must appear among the refunds
// of the charge we resolved.
func TestARefundTheResolvedChargeDoesNotOwnIsRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D7)
	_, sess := h.creditedDeposit(t, subject, "sibling", principal100)
	before := h.wallet(t, subject)

	// A refund object naming this deposit's payment intent, which the deposit's
	// charge knows nothing about. The event carries the intent, so the charge
	// resolves; the refund is not on it.
	orphan := &fakeRefund{
		ID: "re_b4d7_sibling", ChargeID: "ch_sibling_not_ours",
		AmountMinor: gross100Minor, Currency: "USD", Status: "succeeded",
	}
	h.deliver(t, refundUpdatedEventWithoutCharge("evt_b4d7", orphan, sess.PaymentIntentID))

	if state := h.inboxState(t, "evt_b4d7"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(orphan.ID)); got != 0 {
		t.Errorf("reversal effects = %d, want 0", got)
	}
	if after := h.wallet(t, subject); after.LedgerBalance != before.LedgerBalance {
		t.Errorf("ledger balance moved from %s to %s on a refund the charge does not own",
			before.LedgerBalance, after.LedgerBalance)
	}
	h.assertInvariants(t)
}

// TestTheRecordedRefundOutcomeCoversEveryRefundOnTheCharge is the aggregation.
//
// One charge can carry several settled refunds with different dispositions, and the
// inbox row is the only durable account of what the event did. The first version
// assigned the outcome and the detail on every iteration, so it recorded whichever
// refund the provider happened to list last: a charge whose second refund found no
// exposure reported "no exposure" and the reversal of the first became invisible.
//
// The second half pins the command key on the one refund that legitimately writes
// NO effect: the step that covers our FEE. A customer refunded the gross in two
// steps has the second step land against exposure that was never credit, and the
// row must not claim a ledger effect an auditor would then go looking for.
func TestTheRecordedRefundOutcomeCoversEveryRefundOnTheCharge(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4D5)
	_, sess := h.creditedDeposit(t, subject, "several", principal100)

	// The customer is refunded the GROSS in two steps: 90.00, then 15.50. The first
	// is reversed in full; the second finds only 10.00 of exposure left, takes it,
	// and books the remaining 5.50 — our fee, which was never credit — as platform
	// loss. Two settled refunds, two different shapes, and both must be reported.
	h.stripe.refundCharge(sess.ID, "re_b4d5a", 9000, "succeeded")
	h.stripe.refundCharge(sess.ID, "re_b4d5b", 1550, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4d5", sess, false, nil))

	detail := h.eventOutcome(t, "evt_b4d5")
	for _, id := range []string{"re_b4d5a", "re_b4d5b"} {
		if !strings.Contains(detail.detail, id) {
			t.Errorf("the recorded detail %q does not mention refund %s", detail.detail, id)
		}
	}
	if detail.outcome != string(billing.OutcomeExternalRefundReversed) {
		t.Errorf("recorded outcome = %q, want %q: a reversal happened and outranks every "+
			"other disposition on the charge",
			detail.outcome, billing.OutcomeExternalRefundReversed)
	}
	if got := h.settlementCommand(t, "evt_b4d5"); got == "" {
		t.Error("an event that reversed money must name its economic effect")
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "0")

	// ── The no-effect case ───────────────────────────────────────────────────
	//
	// A SECOND deposit whose only refund is still `pending`: an ACH refund that can
	// yet fail. Nothing may be taken back for money the customer has not received, so
	// no effect is written — and the row must not name one, because the command key is
	// the pointer an auditor follows to the ledger.
	_, sessB := h.creditedDeposit(t, subject, "pendingonly", principal100)
	h.stripe.refundCharge(sessB.ID, "re_b4d5c", gross100Minor, "pending")
	h.deliver(t, chargeRefundedEvent("evt_b4d5_pending", sessB, false, nil))

	after := h.eventOutcome(t, "evt_b4d5_pending")
	if after.outcome != string(billing.OutcomeRefundNotSettled) {
		t.Errorf("recorded outcome = %q, want %q", after.outcome, billing.OutcomeRefundNotSettled)
	}
	if cmd := h.settlementCommand(t, "evt_b4d5_pending"); cmd != "" {
		t.Errorf("settlement command = %q, want empty: no reversal effect exists for an "+
			"auditor to find", cmd)
	}
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4d5c")); got != 0 {
		t.Errorf("reversal effects for a pending refund = %d, want 0", got)
	}
	assertAmount(t, "the second deposit's credit is untouched",
		h.wallet(t, subject).LedgerBalance, principal100)
	h.assertInvariants(t)
}

// TestASecondDisputeWaitsForTheFirstVerdict is the symmetric half of the deferral,
// and it exists because the assumption that justified leaving it out was wrong.
//
// The first version deferred only REFUNDS, reasoning that Stripe opens a second
// dispute on a charge only after the first resolves. It does not: several disputes
// can be open against one payment. Which reopens the same hole from the other side —
//
//	a refund of 40 settles                      → exposure 60
//	dispute A (60) debits                       → exposure 0
//	dispute B (45) truncates to 0, all "loss"    → nothing left to claim
//	A is WON and restores 60                     → the customer keeps 60 of credit
//	                                              for money B also took
//
// — so B's debit WAITS. The wallet is frozen either way, which is what makes waiting
// safe: the credit B has not yet revoked cannot be spent.
func TestASecondDisputeWaitsForTheFirstVerdict(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4DD)
	depositID, sess := h.creditedDeposit(t, subject, "twodisputes", principal100)

	// A partial refund first, so the exposure left is smaller than the disputes.
	h.stripe.refundCharge(sess.ID, "re_b4dd", 4000, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4dd_refund", sess, false, nil))
	assertAmount(t, "exposure after the partial refund",
		h.deposit(t, depositID).ReversibleExposure, "60")

	// Dispute A takes what is left.
	dA := h.stripe.openDispute(sess.ID, "du_b4dd_a", "needs_response", 6000)
	h.deliver(t, disputeEvent("evt_b4dd_a", "charge.dispute.created", dA))
	assertAmount(t, "exposure after dispute A", h.deposit(t, depositID).ReversibleExposure, "0")

	// Dispute B arrives while A is open. Its debit cannot be classified yet.
	dB := h.stripe.openDispute(sess.ID, "du_b4dd_b", "needs_response", 4500)
	h.deliver(t, disputeEvent("evt_b4dd_b", "charge.dispute.created", dB))

	rowB := h.disputeRow(t, "du_b4dd_b")
	if rowB.DebitApplied() {
		t.Fatal("dispute B's debit must wait: dispute A might give the exposure back")
	}
	assertAmount(t, "B's platform loss must not be booked yet", rowB.PlatformLossAmount, "0")
	if got := h.countEffects(t, "reversal", "du_b4dd_b"); got != 0 {
		t.Errorf("reversal effects for B = %d, want 0 while it waits", got)
	}
	// The FREEZE is what makes waiting safe, and both disputes hold it.
	if !h.wallet(t, subject).Frozen() {
		t.Fatal("a dispute whose debit is deferred must still freeze the wallet")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 2 {
		t.Errorf("active freeze holds = %d, want 2", len(holds))
	}

	// A is WON. Its compensation restores 60, and the sweep then applies B's debit
	// against exposure that genuinely exists.
	wonA := h.stripe.setDisputeStatus("du_b4dd_a", "won")
	h.deliver(t, disputeEvent("evt_b4dd_a_won", "charge.dispute.closed", wonA))
	h.advance(48 * time.Hour)
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 25); err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}

	rowB = h.disputeRow(t, "du_b4dd_b")
	if !rowB.DebitApplied() {
		t.Fatal("B's debit must land once A's verdict exists")
	}
	// B withdrew 45 against 60 of restored exposure, so it is all customer credit
	// and none of it is platform loss.
	assertAmount(t, "B's debited amount", rowB.DebitedAmount, "45")
	assertAmount(t, "B's platform loss", rowB.PlatformLossAmount, "0")
	// The arithmetic that matters: 100 credited, 40 refunded, 45 charged back, so the
	// customer's NET position is 15 — which is what the balance says.
	w := h.wallet(t, subject)
	assertAmount(t, "ledger balance", w.LedgerBalance, "15")
	// It arrives as 60 of spendable credit and 45 of debt rather than as 15 of
	// credit, and that is ADR-0003 working as designed rather than a rounding of
	// convenience. Dispute A had revoked the deposit's original lot down to zero, so
	// its compensation could not restore in place and issued a REPLACEMENT lot — and
	// a later reversal may not revoke a restitution (LG-13/LG-14a: that credit is
	// money we promised back, and clawing it into a second chargeback would take the
	// same value twice). B's withdrawal therefore lands in the explicit debt account,
	// where it gates admission until a deposit repays it.
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "45")
	restitution := money.Amount(0)
	for _, g := range h.grants(t, subject) {
		if strings.HasPrefix(g.SourceKey, "compensation:du_b4dd_a:") {
			restitution = g.Remaining
		}
	}
	assertAmount(t, "the restitution lot is untouched", restitution, "60")
	h.assertInvariants(t)
}

// TestADeferredDebitSurvivesItsOwnDisputeClosingFirst is the convergence hole in
// the deferral, found by walking the interleavings rather than by a failure.
//
// A deferred dispute is TERMINAL AND UNFINISHED at the same time when it closes
// before the dispute it is waiting on. Two things follow, and the first version got
// both wrong:
//
//   - its state says "not open", so a freeze derived from state alone releases its
//     hold. When the holder closes too, the wallet thaws — with a withdrawal still
//     unrevoked, so the customer can spend credit a chargeback already took.
//   - a candidate set defined by state alone stops selecting it, so the sweep never
//     revisits it and the debit is never applied at all. For a LOST dispute that is
//     a withdrawal the ledger has no record of.
//
// So a dispute holds the wallet while its withdrawal is UNACCOUNTED FOR, whatever
// its state, and the sweep selects on the same condition.
func TestADeferredDebitSurvivesItsOwnDisputeClosingFirst(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4DE)
	depositID, sess := h.creditedDeposit(t, subject, "deferclose", principal100)

	// A takes the whole exposure; B is deferred behind it.
	dA := h.stripe.openDispute(sess.ID, "du_b4de_a", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4de_a", "charge.dispute.created", dA))
	dB := h.stripe.openDispute(sess.ID, "du_b4de_b", "needs_response", 3000)
	h.deliver(t, disputeEvent("evt_b4de_b", "charge.dispute.created", dB))
	if h.disputeRow(t, "du_b4de_b").DebitApplied() {
		t.Fatal("B's debit must be deferred behind A")
	}

	// B LOSES first. Its withdrawal is permanent and still unaccounted for, so it
	// must keep holding the wallet even though the provider is done with it.
	lostB := h.stripe.setDisputeStatus("du_b4de_b", "lost")
	h.deliver(t, disputeEvent("evt_b4de_b_lost", "charge.dispute.closed", lostB))
	rowB := h.disputeRow(t, "du_b4de_b")
	if rowB.State != billing.DisputeLost {
		t.Fatalf("B state = %s, want LOST", rowB.State)
	}
	if rowB.DebitApplied() {
		t.Fatal("B's debit is still waiting on A: it must not be decided yet")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 2 {
		t.Errorf("active freeze holds = %d, want 2: a closed dispute with an unaccounted "+
			"withdrawal still holds the wallet", len(holds))
	}

	// A is WON, restoring the exposure. The wallet must NOT thaw: B's withdrawal is
	// still unrevoked.
	wonA := h.stripe.setDisputeStatus("du_b4de_a", "won")
	h.deliver(t, disputeEvent("evt_b4de_a_won", "charge.dispute.closed", wonA))
	if !h.wallet(t, subject).Frozen() {
		t.Error("the wallet thawed while a chargeback's withdrawal was still unaccounted for")
	}

	// The sweep still selects B — terminal, but with an undecided debit — and applies
	// it against the exposure A gave back.
	h.advance(48 * time.Hour)
	if _, err := h.svc.SweepDisputes(context.Background(), 24*time.Hour, 25); err != nil {
		t.Fatalf("dispute sweep: %v", err)
	}
	rowB = h.disputeRow(t, "du_b4de_b")
	if !rowB.DebitApplied() {
		t.Fatal("B's debit must land once A's verdict exists; otherwise its withdrawal " +
			"is money that left with no ledger record")
	}
	assertAmount(t, "B's debited amount", rowB.DebitedAmount, "30")
	if got := h.countEffects(t, "reversal", "du_b4de_b"); got != 1 {
		t.Errorf("reversal effects for B = %d, want 1", got)
	}
	// Nothing is outstanding now, so the wallet trades again.
	if h.wallet(t, subject).Frozen() {
		t.Error("every withdrawal is accounted for and every dispute is closed; the wallet " +
			"must thaw")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 0 {
		t.Errorf("active freeze holds = %d, want 0", len(holds))
	}
	// 100 credited, 30 charged back and lost.
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "70")
	assertAmount(t, "exposure", h.deposit(t, depositID).ReversibleExposure, "70")
	h.assertInvariants(t)
}

// TestAPartialRefundEnumerationIsNotActedOn is the regression guard for the reason
// refunds are listed through their own endpoint at all.
//
// A charge object carries ONE page of refunds. If the enumeration that replaced it
// can fail halfway and the caller acts on what it has, the outcome is worse than
// reading the embedded page: some refunds are reversed, the rest are not, and the
// event is filed as done with nothing recording that anything was missing.
//
// It also proves the enumeration PAGES. The fake serves one refund per page on
// purpose — a fake that answered with the whole list would let a regression back to
// the charge's embedded page pass every test in this file.
func TestAPartialRefundEnumerationIsNotActedOn(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4DC)
	_, sess := h.creditedDeposit(t, subject, "pages", principal100)
	// Three refunds summing to the gross, so the enumeration needs four requests:
	// three pages of one plus the page that reports the end.
	for _, r := range []struct {
		id     string
		amount int64
	}{{"re_b4dc_a", 4000}, {"re_b4dc_b", 4000}, {"re_b4dc_c", 2550}} {
		h.stripe.refundCharge(sess.ID, r.id, r.amount, "succeeded")
	}

	// The enumeration dies after the second page.
	h.stripe.failRefundEnumerationAfter(2)
	h.deliver(t, chargeRefundedEvent("evt_b4dc", sess, false, nil))

	if state := h.inboxState(t, "evt_b4dc"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: a partial refund list is not a refund list", state)
	}
	for _, id := range []string{"re_b4dc_a", "re_b4dc_b", "re_b4dc_c"} {
		if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(id)); got != 0 {
			t.Errorf("reversal effects for %s = %d, want 0: nothing may be reversed from a "+
				"partial snapshot", id, got)
		}
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, principal100)

	// With the enumeration whole, the retry reverses all three — and it took more
	// than one page to see them.
	h.stripe.failRefundEnumerationAfter(0)
	h.advance(20 * time.Minute)
	h.drain(t)
	for _, id := range []string{"re_b4dc_a", "re_b4dc_b", "re_b4dc_c"} {
		if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(id)); got != 1 {
			t.Errorf("reversal effects for %s = %d, want 1", id, got)
		}
	}
	if pages := h.stripe.refundPagesServed(); pages < 2 {
		t.Errorf("refund list pages served = %d, want more than one: the enumeration did not page",
			pages)
	}
	assertAmount(t, "ledger balance after all three refunds",
		h.wallet(t, subject).LedgerBalance, "0")
	h.assertInvariants(t)
}

// TestARefundIsHeldUntilTheDisputeHoldingItsExposureCloses is the money blocker a
// review found in the first version of the ordering fix.
//
// A refund's reversal is capped by the deposit's remaining exposure, and whatever
// it cannot take is booked as platform loss. That classification is only true when
// the missing exposure is permanently gone. Exposure an OPEN dispute is holding is
// not gone — winning it puts the credit back — and because a refund gets ONE ledger
// effect keyed on its provider refund id, applying a truncated reversal fixes the
// amount forever and leaves the remainder unclaimable:
//
//	a dispute takes the exposure    → nothing left for the refund
//	the refund records "no effect"  → and nothing brings it back
//	the dispute is WON              → the credit returns to a customer who also
//	                                  has the refund on their card
//
// So a truncated refund is REFUSED, retryably, and the inbox is the queue: a
// failed event retries on a capped backoff indefinitely, so the refund settles for
// its full amount as soon as the verdict exists. Both verdicts are exercised here.
func TestARefundIsHeldUntilTheDisputeHoldingItsExposureCloses(t *testing.T) {
	for _, tc := range []struct {
		name, verdict, wantBalance string
		wantEffects                int
	}{
		// WON: the compensation puts the exposure back, so the held refund can take
		// the credit it was always entitled to. The customer ends with nothing: they
		// paid once and got the money back once.
		{"won", "won", "0", 1},
		// LOST: the withdrawal is permanent, so the exposure really is gone and the
		// refund's whole amount is platform loss with no effect to write. The wallet
		// keeps the debt the chargeback created; the refund adds none.
		{"lost", "lost", "0", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			subject := h.subject(t, 0xB4D8)
			depositID, sess := h.creditedDeposit(t, subject, "held", principal100)

			d := h.stripe.openDispute(sess.ID, "du_b4d8", "needs_response", gross100Minor)
			h.deliver(t, disputeEvent("evt_b4d8_created", "charge.dispute.created", d))
			assertAmount(t, "exposure after the chargeback",
				h.deposit(t, depositID).ReversibleExposure, "0")

			// The refund arrives while the dispute is open. It must NOT be recorded as
			// handled: the split between credit and loss is not decidable yet.
			h.stripe.refundCharge(sess.ID, "re_b4d8", gross100Minor, "succeeded")
			h.deliver(t, chargeRefundedEvent("evt_b4d8_refund", sess, false, nil))
			if state := h.inboxState(t, "evt_b4d8_refund"); state != "failed" {
				t.Fatalf("inbox state = %q, want failed: an undecidable refund is not handled", state)
			}
			if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4d8")); got != 0 {
				t.Fatalf("reversal effects while the dispute is open = %d, want 0", got)
			}

			// The verdict arrives and settles the refund — and the clock advance below is
			// SHORTER than the deferral's own retry floor (six hours), which is what pins
			// the wakeup: the transaction that produced the verdict marked this event due,
			// rather than a timer eventually getting round to it.
			h.advance(2 * time.Hour)
			closed := h.stripe.setDisputeStatus("du_b4d8", tc.verdict)
			h.deliver(t, disputeEvent("evt_b4d8_closed", "charge.dispute.closed", closed))
			h.advance(2 * time.Hour)
			h.drain(t)

			if state := h.inboxState(t, "evt_b4d8_refund"); state != "processed" {
				t.Errorf("inbox state after the verdict = %q, want processed", state)
			}
			if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4d8")); got != tc.wantEffects {
				t.Errorf("reversal effects for the refund = %d, want %d", got, tc.wantEffects)
			}
			assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, tc.wantBalance)
			h.assertInvariants(t)
		})
	}
}
