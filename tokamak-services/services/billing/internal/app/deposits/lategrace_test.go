package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The late-settlement grace window.
//
// The monotone rank permits FAILED/CANCELLED -> SUCCEEDED on purpose, and every
// reconcile query used to exclude the negative terminals outright — so the ONLY
// thing that could act on that permission was a webhook. These tests pin the
// sequence that made a lost webhook permanent, and the bound that keeps the fix
// from becoming an unbounded queue.

// TestLostSuccessAfterAnOutOfOrderFailureIsStillCredited is the exact sequence
// the review named, step for step.
//
//  1. an out-of-order `payment_intent.payment_failed` arrives -> FAILED
//  2. the payment actually settles at Stripe
//  3. the success webhook is LOST — never delivered, never ingested
//  4. nothing else happens
//
// Before the grace window: Stripe has the money, the row says FAILED, every
// scanner query skipped it, and the redirect callback reconciled only
// nonterminal deposits. The customer paid and no process would ever ask again.
// It is the one failure mode in B3 that did not self-heal.
func TestLostSuccessAfterAnOutOfOrderFailureIsStillCredited(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB701)
	res := h.create(t, subject, "op-lost-success", "25.00")
	sess := h.stripe.session(res.SessionID)

	// (1) The out-of-order failure.
	h.deliver(t, paymentIntentFailedEvent("evt_ooo_failed", sess, false, res.DepositID))
	if d := h.deposit(t, res.DepositID); d.PaymentStatus != billing.PaymentFailed {
		t.Fatalf("payment_status = %s, want FAILED", d.PaymentStatus)
	}

	// (2) The payment settles for real. (3) No webhook is delivered — this is the
	// whole point, so there is deliberately no h.deliver call here.
	h.stripe.pay(res.SessionID)

	// (4) Only the sweep runs. The deposit is terminal, so before the grace
	// window it was invisible to every query the sweep could issue.
	h.advance(2 * time.Hour)
	out := h.sweep(t, deposits.ScanFull)
	if out.GraceRevisits != 1 {
		t.Fatalf("the full sweep made %d grace revisits, want 1: a recently-failed, "+
			"uncredited deposit must stay visitable", out.GraceRevisits)
	}
	if out.LateSettlements != 1 {
		t.Errorf("late settlements = %d, want 1", out.LateSettlements)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// The stale decline code is gone, for the same reason it is on the ordinary
	// settlement path: a settled payment displaying "card_declined" to the
	// customer who just paid is a support ticket, and the CHECK would have
	// refused the credit outright.
	d := h.deposit(t, res.DepositID)
	if d.FailureCode != "" || d.FailureMessage != "" {
		t.Errorf("the credited deposit still carries %q / %q", d.FailureCode, d.FailureMessage)
	}
	// And it leaves the grace set immediately once credited, so the revisit is
	// not a permanent cost.
	if d.InTerminalGrace(h.now, billing.DefaultTerminalGrace) {
		t.Error("a credited deposit must leave the grace set")
	}
	if again := h.sweep(t, deposits.ScanFull); again.Visited != 0 {
		t.Errorf("the sweep still visits a settled deposit (%d)", again.Visited)
	}
}

// TestTheGraceWindowIsBounded is the other half: the window has to END, or the
// sweep accumulates every declined card ever made.
//
// Past the window a refused payment is a data-retention question rather than a
// live one, and the audit trail plus the ops surface are what answer it.
func TestTheGraceWindowIsBounded(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB702)
	res := h.create(t, subject, "op-grace-bound", "25.00")
	sess := h.stripe.session(res.SessionID)
	h.deliver(t, paymentIntentFailedEvent("evt_bound_failed", sess, false, res.DepositID))

	// Inside the window: visited.
	h.advance(6 * time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.GraceRevisits != 1 {
		t.Fatalf("inside the window the sweep made %d grace revisits, want 1", out.GraceRevisits)
	}

	// Past it: gone, and gone for good.
	h.advance(billing.DefaultTerminalGrace)
	if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
		t.Errorf("past the grace window the sweep visited %d deposits, want 0", out.Visited)
	}
	// A payment that settles after the window is NOT credited by the sweep. That
	// is the documented cost of a bounded window, and it is stated as an
	// assertion rather than left implicit: the recovery path for it is an
	// operator using the ops surface, not silence.
	h.stripe.pay(res.SessionID)
	h.advance(time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
		t.Errorf("past the window a settled payment was picked up anyway (%d visited)", out.Visited)
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Errorf("credited %s past the grace window", d.CreditedPrincipal)
	}
}

// TestGraceRevisitsDoNotMoveTheAgeAlert pins the accounting split.
//
// The age alert means "unresolved provider state", and a declined card inside
// its grace window is resolved state being double-checked. Folding the two
// together would page an operator for every abandoned checkout, and an alert
// that fires on the normal case is an alert that gets muted.
func TestGraceRevisitsDoNotMoveTheAgeAlert(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB703)

	// One old FAILED deposit (in grace) and one young open one.
	failed := h.create(t, subject, "op-alert-failed", "25.00")
	h.deliver(t, paymentIntentFailedEvent("evt_alert_failed", h.stripe.session(failed.SessionID),
		false, failed.DepositID))
	h.advance(12 * time.Hour)
	open := h.create(t, subject, "op-alert-open", "25.00")

	out := h.sweep(t, deposits.ScanFull)
	if out.GraceRevisits != 1 {
		t.Fatalf("grace revisits = %d, want 1", out.GraceRevisits)
	}
	if out.Visited != 2 {
		t.Fatalf("visited = %d, want 2 (one nonterminal, one grace)", out.Visited)
	}
	// The oldest AGE reported is the young open deposit's, not the twelve-hour-old
	// failed one's.
	if out.Oldest > time.Minute {
		t.Errorf("oldest nonterminal age = %s; a grace revisit must not move it", out.Oldest)
	}
	_ = open
}

// TestTheRedirectCallbackReconcilesAFailedDeposit closes the second half of the
// same hole.
//
// The success callback is reached by the browser Stripe redirects AFTER a
// successful payment, so it is the one code path that holds the deposit and a
// live provider connection at exactly the moment the customer is looking at the
// screen. It used to reconcile only nonterminal deposits, so a customer whose
// deposit an out-of-order failure had already marked FAILED was shown a failed
// purchase they had just paid for.
func TestTheRedirectCallbackReconcilesAFailedDeposit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB704)
	res := h.create(t, subject, "op-callback-failed", "25.00")
	sess := h.stripe.session(res.SessionID)
	h.deliver(t, paymentIntentFailedEvent("evt_cb_failed", sess, false, res.DepositID))
	h.stripe.pay(res.SessionID)

	dep := h.deposit(t, res.DepositID)
	if !h.svc.NeedsReconcile(dep) {
		t.Fatal("a recently-failed uncredited deposit must still be reconcilable")
	}
	updated, err := h.svc.Reconcile(context.Background(), dep)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if updated.PaymentStatus != billing.PaymentSucceeded {
		t.Errorf("payment_status = %s, want SUCCEEDED", updated.PaymentStatus)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestGraceRevisitsRespectTheirOwnBackoff pins the cost control.
//
// Nonterminal rows ignore the backoff in a full sweep, deliberately — that is
// what makes the sweep a correctness guarantee. Grace rows must NOT, because
// their number is bounded by the count of declined cards rather than by the
// count of live payments: at the 30-minute backoff cap a 72-hour window would be
// 144 provider reads per refused payment.
func TestGraceRevisitsRespectTheirOwnBackoff(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB705)
	res := h.create(t, subject, "op-grace-backoff", "25.00")
	h.deliver(t, paymentIntentFailedEvent("evt_backoff_failed",
		h.stripe.session(res.SessionID), false, res.DepositID))

	h.advance(time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.GraceRevisits != 1 {
		t.Fatalf("first grace revisit did not happen (%d)", out.GraceRevisits)
	}
	// Immediately again: not due.
	if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
		t.Errorf("a grace row was re-read on the very next sweep (%d visited)", out.Visited)
	}
	// After the derived recheck interval: due again.
	h.advance(7 * time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.GraceRevisits != 1 {
		t.Errorf("a grace row was not revisited after its recheck interval (%d)", out.GraceRevisits)
	}
}

// TestTheGraceWindowIsDisableable pins that the window is configuration and
// that turning it off actually turns it off.
//
// A deployment that would rather resolve late payments by hand — or one whose
// provider genuinely cannot settle a refused payment — must be able to say so,
// and a negative value is how it says so. Zero cannot mean "off", because zero
// is what an unset variable produces.
func TestTheGraceWindowIsDisableable(t *testing.T) {
	h := newHarness(t)
	svc := h.serviceWithGrace(t, -1)
	subject := h.subject(t, 0xB706)
	res := h.create(t, subject, "op-grace-off", "25.00")
	h.deliver(t, paymentIntentFailedEvent("evt_off_failed",
		h.stripe.session(res.SessionID), false, res.DepositID))
	h.stripe.pay(res.SessionID)

	h.advance(time.Hour)
	out, err := svc.Scan(context.Background(), deposits.ScanOptions{
		Kind: deposits.ScanFull, Limit: 100, AlertAfter: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Visited != 0 {
		t.Errorf("with the window disabled the sweep visited %d deposits, want 0", out.Visited)
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Errorf("credited %s with the grace window disabled", d.CreditedPrincipal)
	}
	dep := h.deposit(t, res.DepositID)
	if svc.NeedsReconcile(dep) {
		t.Error("with the window disabled a failed deposit must not be reconcilable")
	}
}
