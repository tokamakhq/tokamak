package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// Dashboard refunds, the exposure cap, and the B3 gate relaxation (B4a).
//
// A refund issued outside our refund flow is the other half of B4a: it takes
// money back like a chargeback and it means something completely different, so it
// shares the reversal SHAPE and almost nothing else — its own economic key, no
// freeze, and its own aggregate on the deposit.

// TestADashboardRefundReversesWithoutFreezing is the ordinary support action: an
// operator refunds a customer in the Stripe dashboard.
//
// It takes the credit back — the customer has the cash instead — and it does NOT
// freeze: there is nothing to adjudicate. Any debt it creates is still enforced
// by the debt gate, so the reversal is not consequence-free.
func TestADashboardRefundReversesWithoutFreezing(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B1)
	depositID, sess := h.creditedDeposit(t, subject, "dash", principal100)

	// A full refund of the GROSS: the customer gets back what they paid, fee
	// included. Only the principal was ever credit, so only that is reversed.
	r := h.stripe.refundCharge(sess.ID, "re_b4b1", gross100Minor, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4b1", sess, false, nil))

	w := h.wallet(t, subject)
	assertAmount(t, "ledger balance", w.LedgerBalance, "0")
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	if w.Frozen() {
		t.Error("a refund we caused is a decision, not a dispute; it must not freeze")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 0 {
		t.Errorf("active freeze holds = %d, want 0", len(holds))
	}

	dep := h.deposit(t, depositID)
	assertAmount(t, "refunded_total", dep.RefundedTotal, principal100)
	assertAmount(t, "reversible exposure", dep.ReversibleExposure, "0")
	if dep.DisplayStatus() != "refunded" {
		t.Errorf("display status = %q, want refunded", dep.DisplayStatus())
	}
	// The ledger effect is keyed on the REFUND OBJECT, not on the charge: several
	// partial refunds on one charge are several movements of money.
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(r.ID)); got != 1 {
		t.Errorf("reversal effects for %s = %d, want 1", r.ID, got)
	}
	// And the inbox recorded the command, so an incident review can see what the
	// event did rather than inferring it.
	if cmd := h.settlementCommand(t, "evt_b4b1"); cmd != billing.ExternalRefundCommand(sess.ChargeID) {
		t.Errorf("settlement command = %q, want the external-refund command", cmd)
	}

	// EXACTLY ONCE across the other notification of the same fact. Stripe sends
	// `charge.refunded` when the refund is created and `charge.refund.updated`
	// when it changes, and both mean "this charge was refunded outside our flow" —
	// so both converge on the same effect rather than reversing twice.
	//
	// The redelivery of the SAME event id is absorbed by the inbox; this is the
	// harder case, because these are two different events that both resolve to the
	// same money.
	h.deliver(t, chargeRefundUpdatedEvent("evt_b4b1_updated", r))
	h.ingest(t, chargeRefundedEvent("evt_b4b1", sess, false, nil)) // a true redelivery
	h.drain(t)
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(r.ID)); got != 1 {
		t.Errorf("reversal effects after both notifications = %d, want exactly 1", got)
	}
	assertAmount(t, "refunded_total after both notifications",
		h.deposit(t, depositID).RefundedTotal, principal100)
	assertAmount(t, "ledger balance after both notifications",
		h.wallet(t, subject).LedgerBalance, "0")
	h.assertInvariants(t)
}

// TestARefundOnSpentCreditCreatesDebt is the same path against a wallet that has
// already used the money.
//
// The revocation has nothing left to take from the deposit's own lot, so the
// residue becomes explicit per-source debt — the same arithmetic a chargeback
// uses, because the same thing is happening.
func TestARefundOnSpentCreditCreatesDebt(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B2)
	_, sess := h.creditedDeposit(t, subject, "spentref", principal100)
	h.spend(t, subject, "b4b2", "80")

	h.stripe.refundCharge(sess.ID, "re_b4b2", gross100Minor, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4b2", sess, false, nil))

	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "80")
	assertAmount(t, "ledger balance", w.LedgerBalance, "-80")
	if w.Frozen() {
		t.Error("a refund must not freeze even when it creates debt")
	}
	// The debt gate is what refuses admission now, and it says 402 rather than the
	// freeze's 403: funding fixes this one.
	_, err := h.store.Authorize(context.Background(), billing.AuthorizeCommand{
		ChargeEventID: "b4b2-blocked", SubjectID: subject, MaxAmount: money.MustParse("1"),
		Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
	})
	if pe := billing.AsProtocolError(err); pe == nil || pe.Status != 402 {
		t.Errorf("admission with refund-created debt = %v, want 402", pe)
	}
	h.assertInvariants(t)
}

// TestARefundThenADisputeOnOneChargeIsNotDoubleCounted is the property the
// exposure cap exists for.
//
// The customer is refunded and then charges back anyway — a real and not rare
// sequence, since a refund can arrive after the cardholder has already called
// their bank. The withdrawal is real both times at the provider, but only ONE of
// them can be taken from the customer's credit: the second has nothing left to
// take, and debiting it anyway would bill the customer twice for one payment.
func TestARefundThenADisputeOnOneChargeIsNotDoubleCounted(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B3)
	depositID, sess := h.creditedDeposit(t, subject, "both", principal100)

	h.stripe.refundCharge(sess.ID, "re_b4b3", gross100Minor, "succeeded")
	h.deliver(t, chargeRefundedEvent("evt_b4b3_refund", sess, false, nil))
	assertAmount(t, "ledger balance after the refund", h.wallet(t, subject).LedgerBalance, "0")

	// Now the chargeback, for the same money.
	d := h.stripe.openDispute(sess.ID, "du_b4b3", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4b3_dispute", "charge.dispute.created", d))

	w := h.wallet(t, subject)
	assertAmount(t, "ledger balance", w.LedgerBalance, "0")
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	if !w.Frozen() {
		t.Error("the dispute still freezes: money is in dispute even if we have none left to take")
	}

	dis := h.disputeRow(t, "du_b4b3")
	if !dis.DebitApplied() {
		t.Error("the debit DECISION must be recorded even when it takes nothing")
	}
	assertAmount(t, "debited amount", dis.DebitedAmount, "0")
	// The entire withdrawal is platform loss: we had already given the money back.
	assertAmount(t, "realized platform loss", dis.PlatformLossAmount, "105.50")
	if got := h.countEffects(t, "reversal", "du_b4b3"); got != 0 {
		t.Errorf("reversal effects for the second withdrawal = %d, want 0", got)
	}

	dep := h.deposit(t, depositID)
	assertAmount(t, "refunded_total", dep.RefundedTotal, principal100)
	assertAmount(t, "reversed_total", dep.ReversedTotal, "0")
	assertAmount(t, "exposure", dep.ReversibleExposure, "0")
	h.assertInvariants(t)
}

// TestAPendingRefundIsNotReversedUntilItSettles pins the status gate.
//
// An ACH refund is created `pending` and can still fail. Taking the credit back
// at creation would take it back for money the customer has not received, and
// `charge.refund.updated` is the event that says it landed.
func TestAPendingRefundIsNotReversedUntilItSettles(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B4)
	_, sess := h.creditedDeposit(t, subject, "pending", principal100)

	r := h.stripe.refundCharge(sess.ID, "re_b4b4", gross100Minor, "pending")
	h.deliver(t, chargeRefundedEvent("evt_b4b4_created", sess, false, nil))
	assertAmount(t, "ledger balance while the refund is pending",
		h.wallet(t, subject).LedgerBalance, principal100)
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(r.ID)); got != 0 {
		t.Fatalf("reversal effects for a pending refund = %d, want 0", got)
	}

	// It settles. The refund object's own event brings us back.
	settled := h.stripe.refundCharge(sess.ID, "re_b4b4_settled", gross100Minor, "succeeded")
	h.deliver(t, chargeRefundUpdatedEvent("evt_b4b4_settled", settled))
	assertAmount(t, "ledger balance after it settles", h.wallet(t, subject).LedgerBalance, "0")
	h.assertInvariants(t)
}

// TestRefundsThatCannotBeEnumeratedAreRefused covers the page boundary.
//
// A charge object carries ONE page of refunds, so the bridge pages through the
// refund endpoint instead — which means "I could not see all of them" is an ERROR
// rather than a short list. Reversing what we did see would leave the rest
// unaccounted for with nothing recording that anything was missing, and refusing
// is retryable because the next enumeration can succeed.
//
// This is also the regression guard for reading the charge's embedded list: the
// fake renders that list truncated whenever more than one refund exists, so a
// path that went back to it would under-count here.
func TestRefundsThatCannotBeEnumeratedAreRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B5)
	_, sess := h.creditedDeposit(t, subject, "trunc", principal100)
	// Two partial refunds, so the charge's embedded list is truncated and only the
	// enumeration can see both.
	h.stripe.refundCharge(sess.ID, "re_b4b5a", 1000, "succeeded")
	h.stripe.refundCharge(sess.ID, "re_b4b5b", 500, "succeeded")
	h.stripe.failRefundEnumeration(true)

	h.deliver(t, chargeRefundedEvent("evt_b4b5", sess, false, nil))
	if state := h.inboxState(t, "evt_b4b5"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, principal100)

	// With the enumeration working, the same event settles on its own retry — and
	// reverses BOTH refunds, one effect each. The clock is advanced past the inbox
	// backoff, because a failed event is not due again immediately.
	h.stripe.failRefundEnumeration(false)
	h.advance(20 * time.Minute)
	h.drain(t)
	assertAmount(t, "ledger balance after both refunds",
		h.wallet(t, subject).LedgerBalance, "85")
	for _, id := range []string{"re_b4b5a", "re_b4b5b"} {
		if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(id)); got != 1 {
			t.Errorf("reversal effects for %s = %d, want 1", id, got)
		}
	}
	h.assertInvariants(t)
}

// TestTheB3ReversalGateIsNowIdempotent is plan §5 B4a deliverable 4.
//
// B3's settlement refused an authoritative read reporting a refund or a dispute,
// terminally and with a page, and that was the honest answer while no reversal
// operation existed. Now one does, so re-settling a credited-then-reversed payment
// is a DECISION rather than an incident:
//
//   - the reversal already exists ⇒ quiet success, nothing written;
//   - it does not ⇒ create it through the same settlement command a webhook
//     would have used.
//
// The vehicle is a SECOND payment notification for the same deposit — a
// `payment_intent.succeeded` arriving after the `checkout.session.completed` that
// credited it — which is the ordinary way the gate is reached: three Stripe event
// types mean "this deposit was paid", they arrive minutes apart, and by the time
// the second one is drained the money may have gone back.
//
// Both directions are asserted, and so is the thing that must NOT change: an
// amount that disagrees with the quote still pages.
func TestTheB3ReversalGateIsNowIdempotent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B6)
	depositID, sess := h.creditedDeposit(t, subject, "gate", principal100)

	// The refund happens at the provider and ITS webhook is lost, so the ledger
	// knows nothing about it. The payment's second notification then arrives.
	h.stripe.refundCharge(sess.ID, "re_b4b6", gross100Minor, "succeeded")
	h.deliver(t, paymentIntentSucceededEvent("evt_gate_pi", sess, false, subject, depositID))

	// It SUCCEEDED — no page — and the reversal it discovered is applied.
	if state := h.inboxState(t, "evt_gate_pi"); state != "processed" {
		t.Errorf("inbox state = %q, want processed: the modelled case must not page", state)
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "0")
	assertAmount(t, "refunded_total", h.deposit(t, depositID).RefundedTotal, principal100)
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4b6")); got != 1 {
		t.Fatalf("reversal effects = %d, want 1", got)
	}
	// The credit itself is untouched: exactly one deposit_credit, from the original
	// settlement.
	if got := h.countEffects(t, "deposit_credit", depositID); got != 1 {
		t.Errorf("deposit_credit effects = %d, want exactly 1", got)
	}

	// The exported settlement command answers the same way, and its answer NAMES
	// the reversal — which is what makes the quiet success readable rather than
	// merely silent. An operator who re-runs a settlement wants to know why it
	// credited nothing.
	res, err := h.svc.Credit(context.Background(), billing.ProviderPaymentFacts{
		Provider: billing.ProviderStripe,
		Paid:     true, DepositID: depositID, SubjectID: subject,
		AmountTotalMinor: gross100Minor, Currency: "USD", CheckoutSessionID: sess.ID,
		Source: "test:replay",
	})
	if err != nil {
		t.Fatalf("re-running the settlement command on a reversed deposit must not fail: %v", err)
	}
	if !res.Skipped {
		t.Error("a reversed deposit must not be re-credited")
	}
	if !strings.Contains(res.Reason, "re_b4b6") {
		t.Errorf("reason = %q, want it to name the reversal it found", res.Reason)
	}

	// A SECOND pass finds the reversal already there and writes nothing. This one
	// goes through the OPERATOR verb, which is the other caller of the same path.
	before := h.wallet(t, subject)
	if _, err := h.svc.ReconcileNow(context.Background(), depositID, billing.ReconcileCandidate{}); err != nil {
		t.Fatalf("an operator re-read of a reversed deposit must not fail: %v", err)
	}
	after := h.wallet(t, subject)
	if after.LedgerBalance != before.LedgerBalance {
		t.Errorf("a second replay moved the balance from %s to %s",
			before.LedgerBalance, after.LedgerBalance)
	}
	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4b6")); got != 1 {
		t.Errorf("reversal effects after the second pass = %d, want 1", got)
	}

	// The relaxation is NARROW. A quote disagreement is still a terminal page,
	// because nothing models "the provider charged a different amount than we
	// quoted".
	snapshot := h.stripe.tamper(sess.ID, func(s *fakeSession) { s.AmountTotal += 100 })
	defer h.stripe.restoreSession(sess.ID, snapshot)
	_, tamperErr := h.svc.Credit(context.Background(), billing.ProviderPaymentFacts{
		Provider: billing.ProviderStripe,
		Paid:     true, DepositID: depositID, SubjectID: subject,
		AmountTotalMinor: gross100Minor, Currency: "USD", CheckoutSessionID: sess.ID,
		Source: "test",
	})
	pe := billing.AsProtocolError(tamperErr)
	if pe == nil || !pe.Terminal {
		t.Errorf("a quote disagreement = %v, want a terminal refusal", pe)
	}
	h.assertInvariants(t)
}

// TestTheGateRelaxationSettlesADisputeItDiscovers is the dispute half of the same
// relaxation.
//
// The charge reports itself disputed and carries no dispute id — Stripe puts no
// dispute list on a charge — so the settlement queries the disputes and settles
// each one through the ordinary path. The point is that the wallet ends up in
// exactly the state the webhook would have produced.
func TestTheGateRelaxationSettlesADisputeItDiscovers(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B7)
	depositID, sess := h.creditedDeposit(t, subject, "gatedis", principal100)
	h.spend(t, subject, "b4b7", "25")

	// The chargeback happens and its webhook never arrives. The payment's second
	// notification is what brings us back to the charge.
	h.stripe.openDispute(sess.ID, "du_b4b7", "needs_response", gross100Minor)
	h.deliver(t, paymentIntentSucceededEvent("evt_gatedis_pi", sess, false, subject, depositID))

	if state := h.inboxState(t, "evt_gatedis_pi"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
	dis := h.disputeRow(t, "du_b4b7")
	if dis.State != billing.DisputeNeedsResponse {
		t.Errorf("dispute state = %s, want NEEDS_RESPONSE", dis.State)
	}
	assertAmount(t, "debited", dis.DebitedAmount, principal100)
	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "25")
	if !w.Frozen() {
		t.Error("a dispute discovered by the replay must still freeze the wallet")
	}
	assertAmount(t, "reversed_total", h.deposit(t, depositID).ReversedTotal, principal100)
	h.assertInvariants(t)
}

// TestAnOperatorCanCloseADisputeTheWebhookMissed covers the ops verb.
//
// The provider's verdict is the only thing that can close a dispute, so the verb
// re-reads first: an operator closing an OPEN dispute would release the wallet's
// freeze and, on a "won" verdict, compensate a reversal whose money is still with
// the cardholder's bank.
func TestAnOperatorCanCloseADisputeTheWebhookMissed(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B8)
	_, sess := h.creditedDeposit(t, subject, "manual", principal100)
	d := h.stripe.openDispute(sess.ID, "du_b4b8", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4b8", "charge.dispute.created", d))

	// While the dispute is still open, the verb refuses.
	if _, err := h.svc.CloseDisputeManually(context.Background(), "du_b4b8",
		"operator@tokamak.test", "customer emailed us"); err == nil {
		t.Fatal("closing an open dispute must be refused")
	} else if pe := billing.AsProtocolError(err); pe == nil || pe.Code != billing.CodeDisputeNotTerminal {
		t.Errorf("error = %v, want dispute_not_terminal", err)
	}
	if !h.wallet(t, subject).Frozen() {
		t.Error("the refused close must leave the freeze in place")
	}

	// The provider decides and the webhook is lost. Now the verb applies it.
	h.stripe.setDisputeStatus("du_b4b8", "won")
	res, err := h.svc.CloseDisputeManually(context.Background(), "du_b4b8",
		"operator@tokamak.test", "provider shows it won; the webhook never arrived")
	if err != nil {
		t.Fatalf("manual close: %v", err)
	}
	if !res.Compensated {
		t.Error("a won dispute's manual close must compensate the reversal")
	}
	if h.wallet(t, subject).Frozen() {
		t.Error("the wallet must be thawed")
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, principal100)
	h.assertInvariants(t)
}

// TestAProviderFailureOnTheDisputeReadIsRetryable pins the one refusal that must
// never be a verdict.
//
// The donor's scanner marked any error — including a network timeout —
// permanently FAILED. A dispute whose read failed is a dispute we know nothing
// about, and abandoning it means a chargeback nobody accounts for.
func TestAProviderFailureOnTheDisputeReadIsRetryable(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B9)
	_, sess := h.creditedDeposit(t, subject, "provfail", principal100)
	d := h.stripe.openDispute(sess.ID, "du_b4b9", "needs_response", gross100Minor)

	h.stripe.failDisputeReads(true)
	h.deliver(t, disputeEvent("evt_b4b9", "charge.dispute.created", d))
	if state := h.inboxState(t, "evt_b4b9"); state != "failed" {
		t.Fatalf("inbox state = %q, want failed", state)
	}
	if _, err := h.store.ReadDispute(context.Background(), "du_b4b9"); err == nil {
		t.Error("a dispute we could not read must not be recorded")
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, principal100)

	// The provider comes back and the retry settles it.
	h.stripe.failDisputeReads(false)
	h.advance(20 * time.Minute)
	h.drain(t)
	assertAmount(t, "ledger balance after the retry", h.wallet(t, subject).LedgerBalance, "0")
	if !h.wallet(t, subject).Frozen() {
		t.Error("the retry must apply the freeze the first attempt could not")
	}
	h.assertInvariants(t)
}

// TestOneBlockedRefundDoesNotStarveTheRestOfTheCharge is the batch-completeness
// property, and it is a review finding.
//
// A charge can carry several refunds and only some of them can be decided today.
// The deferral rule is per REFUND — "this refund's split between revoked credit
// and platform loss cannot be decided while a dispute holds the exposure it needs"
// — so a refund small enough to fit inside the UNDISPUTED exposure is decidable
// whatever is happening to a larger sibling. The first version returned on the
// first deferral, so whether the small refund was applied or starved for the
// months a chargeback can last depended on nothing but the order Stripe happened
// to page the two objects in.
//
// The batch therefore runs to completion, and the event still FAILS afterwards:
// one refund is unfinished, so the inbox keeps the row and the verdict wakes it.
// Applying what can be applied and reporting the wait are not alternatives.
func TestOneBlockedRefundDoesNotStarveTheRestOfTheCharge(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B7)
	depositID, sess := h.creditedDeposit(t, subject, "batch", principal100)

	// A PARTIAL chargeback of 60 against the 100 credited. It leaves 40 of
	// exposure and holds the other 60 — held, not gone, because winning it puts
	// the credit back.
	d := h.stripe.openDispute(sess.ID, "du_b4b7", "needs_response", 6000)
	h.deliver(t, disputeEvent("evt_b4b7_dispute", "charge.dispute.created", d))
	assertAmount(t, "exposure after the partial chargeback",
		h.deposit(t, depositID).ReversibleExposure, "40")

	// Two dashboard refunds on that same charge. The suffixes fix the order the
	// service processes them in — `SucceededRefunds` sorts by (created, id) and the
	// two are created in the same second — so the BLOCKED one is deliberately first.
	// That is the arrangement the old code starved.
	h.stripe.refundCharge(sess.ID, "re_b4b7_a_blocked", 5000, "succeeded") // 50, needs 50 of 40
	h.stripe.refundCharge(sess.ID, "re_b4b7_b_small", 1000, "succeeded")   // 10, fits in 40
	h.deliver(t, chargeRefundedEvent("evt_b4b7_refund", sess, false, nil))

	// The event is unfinished, because one refund is.
	if state := h.inboxState(t, "evt_b4b7_refund"); state != "failed" {
		t.Fatalf("inbox state = %q, want failed: one refund is still undecidable", state)
	}
	// THE FINDING. The small refund is inside the undisputed exposure, so it is
	// decidable now and is decided now.
	if got := h.countEffects(t, "reversal",
		billing.ExternalRefundSource("re_b4b7_b_small")); got != 1 {
		t.Errorf("reversal effects for the small refund = %d, want 1: a refund the "+
			"undisputed exposure covers must not wait behind a blocked sibling", got)
	}
	// And the blocked one is still blocked: nothing was truncated to make progress.
	if got := h.countEffects(t, "reversal",
		billing.ExternalRefundSource("re_b4b7_a_blocked")); got != 0 {
		t.Errorf("reversal effects for the blocked refund = %d, want 0", got)
	}
	assertAmount(t, "exposure after the decidable refund",
		h.deposit(t, depositID).ReversibleExposure, "30")
	assertAmount(t, "refunded_total after the decidable refund",
		h.deposit(t, depositID).RefundedTotal, "10")
	h.assertInvariants(t)

	// The verdict is the only thing that can decide the rest, and it does. The
	// advance is shorter than the deferral's six-hour retry floor, so what brings
	// the event back is the wakeup the verdict's own transaction performed.
	h.advance(2 * time.Hour)
	closed := h.stripe.setDisputeStatus("du_b4b7", "won")
	h.deliver(t, disputeEvent("evt_b4b7_closed", "charge.dispute.closed", closed))
	h.advance(2 * time.Hour)
	h.drain(t)

	if state := h.inboxState(t, "evt_b4b7_refund"); state != "processed" {
		t.Errorf("inbox state after the verdict = %q, want processed", state)
	}
	// Exactly one effect each, AND for the right figure. The count alone would
	// pass on a blocked refund that woke up and reversed for whatever exposure
	// happened to be left rather than for the 50 it is actually worth — which is
	// the failure this test exists to exclude, so the amount is the assertion.
	for _, want := range []struct{ id, amount string }{
		{"re_b4b7_a_blocked", "-50"},
		{"re_b4b7_b_small", "-10"},
	} {
		source := billing.ExternalRefundSource(want.id)
		if got := h.countEffects(t, "reversal", source); got != 1 {
			t.Errorf("reversal effects for %s = %d, want exactly 1", want.id, got)
			continue
		}
		got, ok := h.effectAmount(t, "reversal", source)
		if !ok {
			t.Errorf("no reversal effect for %s", want.id)
			continue
		}
		assertAmount(t, "the reversal effect for "+want.id, got, want.amount)
	}
	// 100 credited, 60 charged back and won back, 60 refunded in two objects.
	w := h.wallet(t, subject)
	assertAmount(t, "ledger balance", w.LedgerBalance, "40")
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	dep := h.deposit(t, depositID)
	assertAmount(t, "refunded_total", dep.RefundedTotal, "60")
	assertAmount(t, "reversible exposure", dep.ReversibleExposure, "40")
	h.assertInvariants(t)
}

// TestABlockedRefundStillAbortsOnAnUntrustworthySnapshot is the other half of the
// batch rule, and the one that keeps "continue past an error" from becoming
// "ignore errors".
//
// Running the batch to completion is allowed for exactly one refusal —
// `refund_awaits_dispute`, a WAIT whose answer is a verdict away and which says
// nothing about the other refunds. Every other refusal is about the SNAPSHOT the
// whole batch is planned from, so continuing would apply money effects on facts
// we have just declined to trust. Here the provider's refund list disagrees with
// the charge's own `amount_refunded`, and the correct answer is that NOTHING is
// reversed — not "the two we could account for".
func TestABlockedRefundStillAbortsOnAnUntrustworthySnapshot(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4B8)
	depositID, sess := h.creditedDeposit(t, subject, "abort", principal100)

	h.stripe.refundCharge(sess.ID, "re_b4b8_a", 1000, "succeeded")
	h.stripe.refundCharge(sess.ID, "re_b4b8_b", 1000, "succeeded")
	// The charge now claims more went back than its refund objects account for,
	// which is a snapshot mid-flight or a bridge bug and is not decidable either way.
	consistent := h.stripe.tamper(sess.ID, func(s *fakeSession) { s.AmountRefunded += 500 })

	h.deliver(t, chargeRefundedEvent("evt_b4b8", sess, false, nil))
	if state := h.inboxState(t, "evt_b4b8"); state != "failed" {
		t.Fatalf("inbox state = %q, want failed", state)
	}
	for _, id := range []string{"re_b4b8_a", "re_b4b8_b"} {
		if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(id)); got != 0 {
			t.Errorf("reversal effects for %s = %d, want 0: an inconsistent snapshot "+
				"reverses nothing at all", id, got)
		}
	}
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, principal100)
	assertAmount(t, "refunded_total", h.deposit(t, depositID).RefundedTotal, "0")

	// With the snapshot consistent again the same event settles both refunds on
	// its own retry, which is what proves the refusal was about the snapshot and
	// not about the refunds.
	h.stripe.restoreSession(sess.ID, consistent)
	h.advance(20 * time.Minute)
	h.drain(t)
	for _, id := range []string{"re_b4b8_a", "re_b4b8_b"} {
		if got := h.countEffects(t, "reversal", billing.ExternalRefundSource(id)); got != 1 {
			t.Errorf("reversal effects for %s = %d, want 1", id, got)
		}
	}
	assertAmount(t, "ledger balance after the retry", h.wallet(t, subject).LedgerBalance, "80")
	h.assertInvariants(t)
}

// TestARetryAfterCompensationStillRepairsRestoredExposure pins the durable gate
// on reconsiderRestoredExposure.
//
// The repair runs OUTSIDE the settlement transaction, because it reads the
// provider and a provider read cannot happen inside one. So a transient failure
// there leaves the compensation durably committed and the repair undone — and
// the old gate (`res.Compensated`, true only on the transaction that first
// stamps `compensated_at`) meant the retry saw `Compensated: false` and no-opped
// permanently.
//
// Nothing else picked it up either: by then the dispute is WON with
// `debit_settled_at` set, so it has dropped out of `ListDisputesForReread`'s
// candidate set and the sweep never revisits it. The customer would keep BOTH
// the restored wallet credit and the refunded card money, with no automatic path
// back.
func TestARetryAfterCompensationStillRepairsRestoredExposure(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4E1)
	_, sess := h.creditedDeposit(t, subject, "repair", principal100)

	// A chargeback takes the exposure, then a dashboard refund of the whole
	// charge lands while the dispute is open — so the refund finds nothing to
	// reverse and waits on the verdict.
	d := h.stripe.openDispute(sess.ID, "du_b4e1", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4e1_open", "charge.dispute.created", d))
	h.stripe.refundCharge(sess.ID, "re_b4e1", gross100Minor, "succeeded")

	// The dispute is WON. The compensation restores the exposure — and the charge
	// read that would notice the refund fails once, exactly where a Stripe hiccup
	// would put it.
	h.stripe.failNextChargeRead = true
	closed := h.stripe.setDisputeStatus("du_b4e1", "won")
	h.deliver(t, disputeEvent("evt_b4e1_won", "charge.dispute.closed", closed))

	// The compensation itself is durable regardless of the failed read.
	if got := h.disputeRow(t, "du_b4e1"); !got.Compensated() {
		t.Fatalf("dispute compensated_at is unset; the test's premise needs the "+
			"compensation to have committed (state=%s)", got.State)
	}

	// THE REPAIR. A redelivery of the same verdict must still reverse the refund,
	// even though this call is not the one that compensated.
	h.advance(2 * time.Hour)
	h.deliver(t, disputeEvent("evt_b4e1_won_again", "charge.dispute.closed", closed))
	h.drain(t)

	if got := h.countEffects(t, "reversal", billing.ExternalRefundSource("re_b4e1")); got != 1 {
		t.Errorf("reversal effects for the dashboard refund = %d, want 1: a retry after "+
			"the compensation must still repair the restored exposure, or the customer "+
			"keeps both the credit and the refunded money", got)
	}
	h.assertInvariants(t)
}
