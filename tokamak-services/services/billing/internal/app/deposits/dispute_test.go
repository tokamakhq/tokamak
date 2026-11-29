package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	"tokamak/contract/billingcontract"
)

// The B4a gate suite: disputes, dashboard refunds, freeze holds and debt.
//
// DB-backed for the reason the B3 suite is: the properties under test are
// exactly-once effects and an arithmetic that has to balance against real rows,
// and a fake store would have to reimplement the constraints that provide both.
// The provider is faked, because what these tests control is WHEN a dispute
// changes status and WHAT the payload said at the time — which is the whole
// staleness question.
//
// Every amount below is derived from the launch fee schedule, and that is
// load-bearing rather than incidental: a $100 purchase is charged $105.50 (5.5%
// fee, plan D4) and a full chargeback withdraws the GROSS. The ledger only ever
// credited the principal, so every chargeback in this suite has a $5.50 platform
// loss in it, and a test that used the principal as the dispute amount would
// never exercise the split that keeps that loss off the customer's account.

const (
	// principal100 is what a `$100` purchase credits.
	principal100 = "100"
	// gross100Minor is what the provider charges for it: $100 + $5.50 fee.
	gross100Minor = int64(10550)
)

// TestADisputeOnAPartiallySpentGrantRevokesThenCreatesDebt is ADR-0003's worked
// example 1, driven through the whole webhook path.
//
// It is the shape everything else in B4a is built on: the chargeback revokes the
// deposit's OWN remaining value first (LG-12) and only the already-spent
// difference becomes debt (LG-5), the wallet freezes, and the fee the provider
// also took back is platform loss rather than customer debt.
func TestADisputeOnAPartiallySpentGrantRevokesThenCreatesDebt(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A1)
	depositID, sess := h.creditedDeposit(t, subject, "spent", principal100)

	// $30 of the $100 is spent, which is what makes the revocation partial.
	h.spend(t, subject, "b4a1", "30")
	if w := h.wallet(t, subject); w.LedgerBalance != money.MustParse("70") {
		t.Fatalf("after spending 30 the ledger balance = %s, want 70", w.LedgerBalance)
	}

	d := h.stripe.openDispute(sess.ID, "du_b4a1", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a1_created", "charge.dispute.created", d))

	// ── The ledger ────────────────────────────────────────────────────────────
	lot := h.lotFor(t, subject, depositID)
	assertAmount(t, "lot spend_allocations", lot.SpendAllocations, "30")
	assertAmount(t, "lot revocation_allocations", lot.RevocationAllocations, "70")
	assertAmount(t, "lot remaining", lot.Remaining, "0")

	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "30")
	assertAmount(t, "ledger balance", w.LedgerBalance, "-30")
	if !w.Frozen() {
		t.Error("a dispute must freeze the wallet (plan §4.7)")
	}
	if got := h.countEffects(t, "reversal", "du_b4a1"); got != 1 {
		t.Errorf("reversal effects = %d, want exactly 1", got)
	}

	// ── The dispute row ───────────────────────────────────────────────────────
	dis := h.disputeRow(t, "du_b4a1")
	if dis.State != billing.DisputeNeedsResponse {
		t.Errorf("dispute state = %s, want NEEDS_RESPONSE", dis.State)
	}
	assertAmount(t, "dispute amount (the gross the provider took)", dis.Amount, "105.50")
	assertAmount(t, "debited amount (the credit the wallet held)", dis.DebitedAmount, "100")
	// The fee. It is REALIZED platform loss and it must never be customer debt:
	// the customer paid us that $5.50 and the provider has now returned it to
	// them, so billing them for it would charge them for money they never held.
	assertAmount(t, "realized platform loss", dis.PlatformLossAmount, "5.50")
	if !dis.DebitApplied() {
		t.Error("the debit decision must be stamped on the dispute row")
	}

	// ── The deposit's exposure ────────────────────────────────────────────────
	dep := h.deposit(t, depositID)
	assertAmount(t, "deposit reversed_total", dep.ReversedTotal, "100")
	assertAmount(t, "deposit reversible_exposure", dep.ReversibleExposure, "0")

	// ── Admission: paid AND free are refused, and the reason is the FREEZE ────
	//
	// The truth table (§4.7) puts a frozen wallet's refusal above its debt
	// refusal, and the two are different answers: "your wallet is frozen" is not
	// fixable by funding and "you owe us money" is.
	_, err := h.store.Authorize(context.Background(), billing.AuthorizeCommand{
		ChargeEventID: "b4a1-blocked", SubjectID: subject, MaxAmount: money.MustParse("1"),
		Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
	})
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Status != 403 || pe.Code != billing.CodeBillingFrozen {
		t.Errorf("paid admission on a disputed wallet = %v, want a 403 billing_frozen", pe)
	}
	// The FREE-model answer is the same fact read from the status projection,
	// which is what a status lease carries to core (AZ-32).
	if got := h.wallet(t, subject).AdmissionStatus(); got != billingcontract.SubjectStatusFrozen {
		t.Errorf("admission status = %s, want FROZEN so free traffic is refused too", got)
	}

	// ── Refunds are blocked, on two independent conditions ───────────────────
	failed := h.refundEligibility(t, subject, depositID)
	for _, want := range []string{billingcontract.RefundR6NotFrozen, billingcontract.RefundR7NoDebt} {
		if !hasCode(failed, want) {
			t.Errorf("refund eligibility = %v, want it to include %s", failed, want)
		}
	}

	// ── Deposits are still allowed, and they repay the debt FIRST ────────────
	//
	// This is the truth table's one exception for a frozen wallet, and the reason
	// it exists: a deposit is how the customer gets OUT of debt, so refusing it
	// would make the debt unpayable.
	topUp, topUpSess := h.creditedDeposit(t, subject, "topup", "50")
	repaid := h.deposit(t, topUp)
	assertAmount(t, "the top-up's debt repayment", repaid.DebtRepaidAmount, "30")
	w = h.wallet(t, subject)
	assertAmount(t, "outstanding debt after the top-up", w.OutstandingDebt, "0")
	assertAmount(t, "ledger balance after the top-up", w.LedgerBalance, "20")
	if !w.Frozen() {
		t.Error("repaying the debt must NOT thaw a wallet the dispute still holds")
	}
	// LG-23: the deposit that repaid debt is permanently refund-ineligible.
	if got := h.refundEligibility(t, subject, topUp); !hasCode(got, billingcontract.RefundR8NoDebtRepayment) {
		t.Errorf("the debt-repaying deposit's refund eligibility = %v, want R8 to fail", got)
	}
	_ = topUpSess

	h.assertInvariants(t)
}

// TestAWonDisputeRestoresTheExactLots is ADR-0003 worked example 3a: the dispute
// is won before any deposit repaid the debt, so the compensation restores the
// revocation in place and takes the debt back to zero.
//
// The independent check at the end is the one that matters: the customer paid
// 100, spent 30, and must hold exactly 70 — which is where example 1's T2 left
// them. A reversal round trip leaves no residue.
func TestAWonDisputeRestoresTheExactLots(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A2)
	depositID, sess := h.creditedDeposit(t, subject, "won", principal100)
	h.spend(t, subject, "b4a2", "30")

	d := h.stripe.openDispute(sess.ID, "du_b4a2", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a2_created", "charge.dispute.created", d))
	assertAmount(t, "debt after the chargeback", h.wallet(t, subject).OutstandingDebt, "30")

	// The provider decides in our favour.
	won := h.stripe.setDisputeStatus("du_b4a2", "won")
	h.deliver(t, disputeEvent("evt_b4a2_closed", "charge.dispute.closed", won))

	lot := h.lotFor(t, subject, depositID)
	assertAmount(t, "restorations", lot.Restorations, "70")
	assertAmount(t, "lot remaining", lot.Remaining, "70")
	// `spend_allocations` is untouched: the correction is additive (LG-2), so the
	// record of what was actually charged survives the round trip.
	assertAmount(t, "lot spend_allocations", lot.SpendAllocations, "30")

	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	assertAmount(t, "ledger balance", w.LedgerBalance, "70")
	if w.Frozen() {
		t.Error("a won dispute with no other hold must thaw the wallet")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 0 {
		t.Errorf("active freeze holds = %d, want 0", len(holds))
	}
	if got := h.countEffects(t, "reversal_compensation", "du_b4a2"); got != 1 {
		t.Errorf("reversal_compensation effects = %d, want exactly 1", got)
	}

	dis := h.disputeRow(t, "du_b4a2")
	if dis.State != billing.DisputeWon {
		t.Errorf("dispute state = %s, want WON", dis.State)
	}
	assertAmount(t, "compensated amount", dis.CompensatedAmount, "100")

	// The deposit's exposure comes BACK: the money is ours again, so a later
	// refund or a second dispute can take it.
	dep := h.deposit(t, depositID)
	assertAmount(t, "reversal_compensated_total", dep.ReversalCompensatedTotal, "100")
	assertAmount(t, "reversible exposure", dep.ReversibleExposure, "100")

	h.assertInvariants(t)
}

// TestAWonDisputeAfterTheDebtWasRepaidHandsTheMoneyBack is worked example 3b, the
// case LG-13 exists for.
//
// The debt was repaid by a LATER deposit, so "reverse the debt increase" would
// drive the debt account negative and quietly keep money the customer paid.
// Instead the outstanding portion (zero here) is reversed and every repayment
// record becomes its own restitution grant.
func TestAWonDisputeAfterTheDebtWasRepaidHandsTheMoneyBack(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A3)
	firstDeposit, sess := h.creditedDeposit(t, subject, "first", principal100)
	h.spend(t, subject, "b4a3", "30")

	d := h.stripe.openDispute(sess.ID, "du_b4a3", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a3_created", "charge.dispute.created", d))

	// $50 arrives and repays the $30 obligation first (LG-11).
	secondDeposit, _ := h.creditedDeposit(t, subject, "second", "50")
	assertAmount(t, "debt", h.wallet(t, subject).OutstandingDebt, "0")
	assertAmount(t, "ledger balance", h.wallet(t, subject).LedgerBalance, "20")

	won := h.stripe.setDisputeStatus("du_b4a3", "won")
	h.deliver(t, disputeEvent("evt_b4a3_won", "charge.dispute.closed", won))

	// Example 3b's table, line by line.
	first := h.lotFor(t, subject, firstDeposit)
	assertAmount(t, "the disputed lot's restorations", first.Restorations, "70")
	assertAmount(t, "the disputed lot's remaining", first.Remaining, "70")
	second := h.lotFor(t, subject, secondDeposit)
	assertAmount(t, "the repaying deposit's lot", second.Remaining, "20")

	// The restitution grant: one per repayment record (LG-13 step 4), carrying the
	// provenance triple and non-refundable by construction (LG-13c).
	var restitution *billing.Grant
	for i, g := range h.grants(t, subject) {
		if g.Kind == billing.GrantDebtRepaymentRestoration {
			restitution = &h.grants(t, subject)[i]
		}
	}
	if restitution == nil {
		t.Fatal("a won dispute whose debt was repaid must create a restitution grant (LG-13)")
	}
	assertAmount(t, "restitution amount", restitution.Remaining, "30")
	if restitution.RefundableUntil != nil {
		t.Error("a restitution is not an unused purchase; it must not be refundable (LG-13)")
	}
	for _, key := range []string{"dispute_id", "obligation_id", "deposit_id"} {
		if restitution.Provenance[key] == nil || restitution.Provenance[key] == "" {
			t.Errorf("the restitution grant is missing its %s provenance (LG-13c)", key)
		}
	}

	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	// The independent check: 100 + 50 paid in, 30 spent, so 120 is held.
	assertAmount(t, "ledger balance", w.LedgerBalance, "120")
	if w.Frozen() {
		t.Error("the wallet must be thawed once its only dispute is won")
	}
	h.assertInvariants(t)
}

// TestTwoConcurrentDisputesHoldOneFreezeUntilTheLastOneCloses is the case B2's
// reason-string freeze could not express, and the reason the hold table exists.
//
// With two chargebacks open, winning one must NOT release the wallet: the other
// is still live at the provider. B2's version compared `frozen_reason` against
// its own dispute id, so whichever dispute wrote the reason cleared the freeze
// for both.
func TestTwoConcurrentDisputesHoldOneFreezeUntilTheLastOneCloses(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A4)
	_, sessA := h.creditedDeposit(t, subject, "a", principal100)
	_, sessB := h.creditedDeposit(t, subject, "b", principal100)

	dA := h.stripe.openDispute(sessA.ID, "du_b4a4_a", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a4_a", "charge.dispute.created", dA))
	dB := h.stripe.openDispute(sessB.ID, "du_b4a4_b", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a4_b", "charge.dispute.created", dB))

	if holds := h.freezeHolds(t, subject); len(holds) != 2 {
		t.Fatalf("active freeze holds = %d, want 2 (one per open dispute)", len(holds))
	}

	// Dispute A is won. The wallet stays frozen, because B still holds it.
	wonA := h.stripe.setDisputeStatus("du_b4a4_a", "won")
	h.deliver(t, disputeEvent("evt_b4a4_a_won", "charge.dispute.closed", wonA))
	w := h.wallet(t, subject)
	if !w.Frozen() {
		t.Fatal("winning ONE of two open disputes must not thaw the wallet")
	}
	holds := h.freezeHolds(t, subject)
	if len(holds) != 1 {
		t.Fatalf("active freeze holds after one win = %d, want 1", len(holds))
	}
	if holds[0].Key != "du_b4a4_b" {
		t.Errorf("the surviving hold is %q, want the still-open dispute du_b4a4_b", holds[0].Key)
	}
	// The reason is re-pointed at whoever holds it now: a frozen wallet whose
	// reason names a closed dispute sends an operator to the wrong place.
	if w.FrozenReason != "dispute du_b4a4_b" {
		t.Errorf("frozen_reason = %q, want it to name the dispute still holding the wallet", w.FrozenReason)
	}

	// Dispute B is LOST. The freeze goes, and B's debit STANDS: a lost dispute is
	// money we do not get back.
	//
	// Thawing on a loss is deliberate. B2's unfreeze additionally required
	// `outstanding_debt = 0`, which made every lost dispute a PERMANENT freeze —
	// deposits are allowed while frozen precisely so they can repay the debt, but
	// nothing in the unfreeze path would ever run again for a dispute that is
	// already closed. Debt has its own gate (402 for paid AND free) and its own
	// remedy; a freeze answers a different question, and that question is now
	// settled.
	lostB := h.stripe.setDisputeStatus("du_b4a4_b", "lost")
	h.deliver(t, disputeEvent("evt_b4a4_b_lost", "charge.dispute.closed", lostB))
	w = h.wallet(t, subject)
	if w.Frozen() {
		t.Error("the last dispute closing must thaw the wallet")
	}
	if holds := h.freezeHolds(t, subject); len(holds) != 0 {
		t.Errorf("active freeze holds = %d, want 0", len(holds))
	}
	lostRow := h.disputeRow(t, "du_b4a4_b")
	if lostRow.State != billing.DisputeLost {
		t.Errorf("dispute state = %s, want LOST", lostRow.State)
	}
	if lostRow.Compensated() {
		t.Error("a LOST dispute must not be compensated: the money is gone")
	}
	// A's compensation restored its lot; B's reversal stands. So the wallet holds
	// exactly one deposit's worth.
	assertAmount(t, "ledger balance", w.LedgerBalance, principal100)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "0")
	h.assertInvariants(t)
}

// TestAnInquiryFreezesWithoutDebiting pins the distinction between an inquiry and
// a chargeback.
//
// Stripe sends `charge.dispute.created` for both. An inquiry (`warning_*`)
// withdraws no money, so debiting one would take credit from a customer whose
// payment is still ours — and an inquiry that closes must release the freeze,
// because the questions were answered.
func TestAnInquiryFreezesWithoutDebiting(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A5)
	depositID, sess := h.creditedDeposit(t, subject, "inq", principal100)

	d := h.stripe.openDispute(sess.ID, "du_b4a5", "warning_needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_b4a5_created", "charge.dispute.created", d))

	dis := h.disputeRow(t, "du_b4a5")
	if dis.State != billing.DisputeWarning {
		t.Errorf("dispute state = %s, want WARNING", dis.State)
	}
	if dis.DebitApplied() {
		t.Error("an inquiry withdraws nothing, so it must not apply a debit")
	}
	if got := h.countEffects(t, "reversal", "du_b4a5"); got != 0 {
		t.Errorf("reversal effects = %d, want 0 for an inquiry", got)
	}
	w := h.wallet(t, subject)
	if !w.Frozen() {
		t.Error("an open inquiry still freezes: money is in question")
	}
	assertAmount(t, "ledger balance", w.LedgerBalance, principal100)
	assertAmount(t, "exposure", h.deposit(t, depositID).ReversibleExposure, principal100)

	// The inquiry closes without escalating.
	closed := h.stripe.setDisputeStatus("du_b4a5", "warning_closed")
	h.deliver(t, disputeEvent("evt_b4a5_closed", "charge.dispute.closed", closed))
	if h.wallet(t, subject).Frozen() {
		t.Error("a closed inquiry must release its freeze")
	}
	if h.disputeRow(t, "du_b4a5").State != billing.DisputeWarningClosed {
		t.Error("the dispute must record WARNING_CLOSED")
	}

	// And it can still ESCALATE afterwards, which is why WARNING_CLOSED is not a
	// terminal state. The escalation takes a FRESH hold.
	escalated := h.stripe.setDisputeStatus("du_b4a5", "needs_response")
	h.deliver(t, disputeEvent("evt_b4a5_escalated", "charge.dispute.updated", escalated))
	if !h.wallet(t, subject).Frozen() {
		t.Error("an inquiry that escalates into a chargeback must freeze again")
	}
	if got := h.countEffects(t, "reversal", "du_b4a5"); got != 1 {
		t.Errorf("reversal effects after escalation = %d, want 1", got)
	}
	h.assertInvariants(t)
}

// TestEveryDisputeEventIsExactlyOnce redelivers all five dispute notifications,
// twice each, in an order that includes the one Stripe does not promise.
//
// The claim being tested is that exactly-once comes from the LEDGER (LG-7's
// `(effect_type, source_id)` uniqueness on the dispute id) and not from the inbox:
// five event types, ten deliveries, one reversal.
func TestEveryDisputeEventIsExactlyOnce(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A6)
	depositID, sess := h.creditedDeposit(t, subject, "once", principal100)
	h.spend(t, subject, "b4a6", "40")

	d := h.stripe.openDispute(sess.ID, "du_b4a6", "needs_response", gross100Minor)
	for i, spec := range []struct{ id, kind string }{
		{"evt_b4a6_1", "charge.dispute.created"},
		{"evt_b4a6_2", "charge.dispute.funds_withdrawn"},
		{"evt_b4a6_3", "charge.dispute.updated"},
		{"evt_b4a6_4", "charge.dispute.created"}, // a redelivery of the first
		{"evt_b4a6_5", "charge.dispute.funds_withdrawn"},
	} {
		h.deliver(t, disputeEvent(spec.id, spec.kind, d))
		// Every delivery is also REDELIVERED, because Stripe redelivers on any
		// non-2xx and on its own schedule.
		h.ingest(t, disputeEvent(spec.id, spec.kind, d))
		h.drain(t)
		if got := h.countEffects(t, "reversal", "du_b4a6"); got != 1 {
			t.Fatalf("after delivery %d (%s): reversal effects = %d, want exactly 1",
				i+1, spec.kind, got)
		}
	}

	w := h.wallet(t, subject)
	assertAmount(t, "outstanding debt", w.OutstandingDebt, "40")
	assertAmount(t, "ledger balance", w.LedgerBalance, "-40")
	dis := h.disputeRow(t, "du_b4a6")
	assertAmount(t, "debited amount", dis.DebitedAmount, "100")
	dep := h.deposit(t, depositID)
	assertAmount(t, "reversed_total", dep.ReversedTotal, "100")

	// Now the compensation half, redelivered the same way.
	won := h.stripe.setDisputeStatus("du_b4a6", "won")
	for _, spec := range []struct{ id, kind string }{
		{"evt_b4a6_6", "charge.dispute.closed"},
		{"evt_b4a6_7", "charge.dispute.funds_reinstated"},
		{"evt_b4a6_8", "charge.dispute.closed"},
	} {
		h.deliver(t, disputeEvent(spec.id, spec.kind, won))
		h.ingest(t, disputeEvent(spec.id, spec.kind, won))
		h.drain(t)
		if got := h.countEffects(t, "reversal_compensation", "du_b4a6"); got != 1 {
			t.Fatalf("after %s: compensation effects = %d, want exactly 1", spec.kind, got)
		}
	}
	assertAmount(t, "ledger balance after the win", h.wallet(t, subject).LedgerBalance, "60")
	assertAmount(t, "compensated total", h.deposit(t, depositID).ReversalCompensatedTotal, "100")
	h.assertInvariants(t)
}

// TestAStalePayloadDoesNotDecide is the authority discipline, applied to the field
// most likely to move.
//
// The event says `needs_response`; by the time it is drained the provider has
// already decided in our favour. If the payload decided, the wallet would be
// debited and frozen for a dispute that no longer exists. The re-read means one
// pass applies the debit AND its compensation, and the wallet ends where it
// started.
func TestAStalePayloadDoesNotDecide(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A7)
	depositID, sess := h.creditedDeposit(t, subject, "stale", principal100)

	d := h.stripe.openDispute(sess.ID, "du_b4a7", "needs_response", gross100Minor)
	payload := disputeEvent("evt_b4a7", "charge.dispute.created", d)
	// The provider moves on BEFORE the event is drained.
	h.stripe.setDisputeStatus("du_b4a7", "won")

	h.deliver(t, payload)

	dis := h.disputeRow(t, "du_b4a7")
	if dis.State != billing.DisputeWon {
		t.Errorf("dispute state = %s, want WON — the re-read decides, not the payload", dis.State)
	}
	w := h.wallet(t, subject)
	if w.Frozen() {
		t.Error("a dispute that is already won must not leave the wallet frozen")
	}
	assertAmount(t, "ledger balance", w.LedgerBalance, principal100)
	// Both effects exist: the withdrawal HAPPENED and was reinstated, and the
	// ledger records both rather than netting them into silence.
	if got := h.countEffects(t, "reversal", "du_b4a7"); got != 1 {
		t.Errorf("reversal effects = %d, want 1", got)
	}
	if got := h.countEffects(t, "reversal_compensation", "du_b4a7"); got != 1 {
		t.Errorf("compensation effects = %d, want 1", got)
	}
	assertAmount(t, "exposure is restored", h.deposit(t, depositID).ReversibleExposure, principal100)
	h.assertInvariants(t)
}

// TestAForeignDisputeIsRecordedAndRefused covers the event whose charge is not
// ours.
//
// It must not be applied to a guess and it must not be dropped: an unattributable
// WITHDRAWAL is either another product on the same Stripe account or a hole in our
// own provenance, and the second one needs a human. So the event is recorded as
// failed with its reason, stays visible to the ops listing, and moves no money.
func TestAForeignDisputeIsRecordedAndRefused(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A8)
	depositID, _ := h.creditedDeposit(t, subject, "victim", principal100)
	before := h.wallet(t, subject)

	// A dispute on a charge we have never seen, whose metadata names OUR deposit —
	// the attack shape, because amount, currency and metadata are all payer-chosen.
	foreign := h.stripe.plantForeignDispute("du_foreign", "ch_not_ours", gross100Minor,
		map[string]string{
			"tokamak_deposit_id":         depositID,
			"tokamak_billing_subject_id": subject,
		})
	h.deliver(t, disputeEvent("evt_foreign", "charge.dispute.created", foreign))

	// Recorded, durably, with its reason.
	if state := h.inboxState(t, "evt_foreign"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: an unattributable withdrawal is not 'handled'", state)
	}
	// No effect, no dispute row, no freeze.
	if got := h.countEffects(t, "reversal", "du_foreign"); got != 0 {
		t.Errorf("reversal effects = %d, want 0", got)
	}
	if _, err := h.store.ReadDispute(context.Background(), "du_foreign"); err == nil {
		t.Error("a refused dispute must not be recorded as one of ours")
	}
	after := h.wallet(t, subject)
	if after.Frozen() {
		t.Error("a foreign dispute must not freeze one of our wallets")
	}
	if after.LedgerBalance != before.LedgerBalance {
		t.Errorf("ledger balance moved from %s to %s on a foreign dispute",
			before.LedgerBalance, after.LedgerBalance)
	}
	h.assertInvariants(t)
}

// TestTheOpsListingAnswersWhatAnOperatorAsks exercises the two ops queries
// against real rows.
//
// It exists because a listing is the one kind of SQL that fails ONLY in
// production: a mis-ordered scan or an ambiguous column reference compiles, and
// nothing else in the suite reads these projections. (The first version of
// `ListDisputes` joined `wallets` — which shares `wallet_id`, `org_public_id`,
// `created_at` and `updated_at` with `deposit_disputes` — and would have failed
// on every call.)
func TestTheOpsListingAnswersWhatAnOperatorAsks(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB4A9)
	_, sessA := h.creditedDeposit(t, subject, "opsa", principal100)
	_, sessB := h.creditedDeposit(t, subject, "opsb", principal100)

	dA := h.stripe.openDispute(sessA.ID, "du_ops_a", "needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_ops_a", "charge.dispute.created", dA))
	dB := h.stripe.openDispute(sessB.ID, "du_ops_b", "warning_needs_response", gross100Minor)
	h.deliver(t, disputeEvent("evt_ops_b", "charge.dispute.created", dB))

	ctx := context.Background()
	open, err := h.store.ListDisputes(ctx, billing.DisputeQuery{
		OpenOnly: true, Now: h.now, Limit: 50,
	})
	if err != nil {
		t.Fatalf("list open disputes: %v", err)
	}
	if len(open) != 2 {
		t.Fatalf("open disputes = %d, want 2", len(open))
	}
	// Oldest first — the operator's ordering, because age is the symptom.
	if open[0].Dispute.DisputeID != "du_ops_a" {
		t.Errorf("first row = %s, want the oldest dispute", open[0].Dispute.DisputeID)
	}
	for _, row := range open {
		if !row.WalletFrozen {
			t.Errorf("%s: wallet_frozen = false, want true", row.Dispute.DisputeID)
		}
		// The number that answers "will closing this one thaw the wallet?".
		if row.ActiveFreezeHolds != 2 {
			t.Errorf("%s: active freeze holds = %d, want 2", row.Dispute.DisputeID, row.ActiveFreezeHolds)
		}
	}
	// The debited chargeback and the inquiry are distinguishable in the listing,
	// which is the point of keeping the three money columns apart.
	byID := map[string]billing.DisputeListing{}
	for _, row := range open {
		byID[row.Dispute.DisputeID] = row
	}
	assertAmount(t, "the chargeback's debit", byID["du_ops_a"].Dispute.DebitedAmount, principal100)
	assertAmount(t, "the chargeback's platform loss", byID["du_ops_a"].Dispute.PlatformLossAmount, "5.50")
	assertAmount(t, "the inquiry's debit", byID["du_ops_b"].Dispute.DebitedAmount, "0")

	// The age filter runs in SQL, so a cutoff in the future returns everything and
	// one in the past returns nothing — rather than filtering rows the LIMIT had
	// already discarded.
	aged, err := h.store.ListDisputes(ctx, billing.DisputeQuery{
		OpenOnly: true, MinAge: 48 * time.Hour, Now: h.now, Limit: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(aged) != 0 {
		t.Errorf("disputes older than 48h = %d, want 0", len(aged))
	}

	// A closed dispute leaves the open set and stays findable.
	won := h.stripe.setDisputeStatus("du_ops_a", "won")
	h.deliver(t, disputeEvent("evt_ops_a_won", "charge.dispute.closed", won))
	open, err = h.store.ListDisputes(ctx, billing.DisputeQuery{OpenOnly: true, Now: h.now, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Dispute.DisputeID != "du_ops_b" {
		t.Errorf("open disputes after one win = %v, want only du_ops_b", open)
	}
	if open[0].ActiveFreezeHolds != 1 {
		t.Errorf("active holds after one win = %d, want 1", open[0].ActiveFreezeHolds)
	}
	all, err := h.store.ListDisputes(ctx, billing.DisputeQuery{Now: h.now, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Errorf("all disputes = %d, want 2: a closed dispute stays findable", len(all))
	}

	// And the freeze-hold listing answers "why is this wallet frozen", with the
	// released hold visible in history.
	active := h.freezeHolds(t, subject)
	if len(active) != 1 || active[0].Key != "du_ops_b" {
		t.Errorf("active holds = %v, want only du_ops_b", active)
	}
	history, err := h.store.ListFreezeHolds(ctx, subject, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 {
		t.Fatalf("hold history = %d rows, want 2", len(history))
	}
	var released *billing.FreezeHold
	for i := range history {
		if !history[i].Active() {
			released = &history[i]
		}
	}
	if released == nil {
		t.Fatal("the released hold must survive in the history")
	}
	if released.Key != "du_ops_a" || released.ReleaseReason == "" {
		t.Errorf("released hold = %+v, want du_ops_a with a reason", released)
	}
	h.assertInvariants(t)
}

// TestTheDisputeStateRankAgreesWithSQL is the two-implementations conformance
// test the deposit status rank has, applied to B4a's state machine.
//
// The Go copy names the rule when it refuses; the SQL copy is the one no code path
// can bypass. A divergence between them is caught here rather than by a customer
// whose dispute went backwards.
func TestTheDisputeStateRankAgreesWithSQL(t *testing.T) {
	h := newHarness(t)
	pool := h.pool(t)
	for _, state := range billing.AllDisputeStates() {
		var sqlRank int16
		if err := pool.QueryRow(context.Background(),
			`SELECT billing_dispute_state_rank($1)`, string(state)).Scan(&sqlRank); err != nil {
			t.Fatalf("SQL rank for %s: %v", state, err)
		}
		goRank, ok := billing.DisputeStateRank(state)
		if !ok {
			t.Fatalf("Go rank for %s is unknown", state)
		}
		if int(sqlRank) != goRank {
			t.Errorf("rank(%s): SQL says %d, Go says %d", state, sqlRank, goRank)
		}
	}
	// An unknown state has no rank in either implementation. In SQL that is NULL,
	// which makes the trigger's comparison refuse rather than admit.
	var nullRank *int16
	if err := pool.QueryRow(context.Background(),
		`SELECT billing_dispute_state_rank('NOT_A_STATE')`).Scan(&nullRank); err != nil {
		t.Fatal(err)
	}
	if nullRank != nil {
		t.Errorf("SQL rank for an unknown state = %d, want NULL", *nullRank)
	}
	if _, ok := billing.DisputeStateRank("NOT_A_STATE"); ok {
		t.Error("Go must not rank an unknown dispute state")
	}
}
