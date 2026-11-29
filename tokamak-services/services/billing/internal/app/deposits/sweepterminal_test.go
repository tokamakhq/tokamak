package deposits_test

import (
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// TestSweepTerminatesAnExpiredSessionWithoutAWebhook is the other half of
// "reconcile-until-terminal", and the half that is easy to leave out.
//
// The sweep reaching every nonterminal deposit is worth nothing if it cannot
// CONCLUDE anything. An abandoned checkout — the single most common non-success
// outcome — expires at Stripe, and if the only thing that can record that is the
// `checkout.session.expired` webhook then a missed or unconfigured event type
// leaves the deposit nonterminal forever: swept every fifteen minutes, listed as
// stuck, alerting on age, and never resolvable except by an operator closing it
// by hand.
//
// So the provider read has to carry enough of the provider's own vocabulary for
// the sweep to reach a terminal verdict on its own.
func TestSweepTerminatesAnExpiredSessionWithoutAWebhook(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB601)
	res := h.create(t, subject, "op-expired", "25.00")

	// The customer walks away and Stripe expires the session. No webhook is
	// delivered at all — that is the scenario.
	h.stripe.expire(res.SessionID)

	h.advance(time.Hour)
	out := h.sweep(t, deposits.ScanFull)
	if out.Visited != 1 {
		t.Fatalf("the sweep visited %d deposits, want 1", out.Visited)
	}
	if out.Resolved != 1 {
		t.Errorf("the sweep resolved %d deposits, want 1: an expired session is a terminal verdict "+
			"the sweep must be able to reach on its own", out.Resolved)
	}

	d := h.deposit(t, res.DepositID)
	if d.PaymentStatus != billing.PaymentCancelled {
		t.Errorf("payment_status = %s, want CANCELLED", d.PaymentStatus)
	}
	if d.Nonterminal() {
		t.Error("an expired, unpaid deposit must leave the sweep")
	}
	if !d.CreditedPrincipal.IsZero() {
		t.Errorf("an expired session credited %s", d.CreditedPrincipal)
	}
	h.assertInvariants(t)

	// And a second sweep no longer sees it, so the queue actually drains.
	if again := h.sweep(t, deposits.ScanFull); again.Visited != 0 {
		t.Errorf("the sweep still visits a terminal deposit (%d)", again.Visited)
	}
}

// TestSweepDoesNotTerminateAStillOpenSession is the guard on the fix above.
//
// The conservative direction matters more than the terminating one: guessing a
// terminal state for a session that is merely still open would abandon a payment
// the customer is about to complete, and nothing downstream can repair that.
func TestSweepDoesNotTerminateAStillOpenSession(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB602)
	res := h.create(t, subject, "op-open", "25.00")

	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)

	d := h.deposit(t, res.DepositID)
	if d.PaymentStatus.IsTerminal() {
		t.Fatalf("an open session was driven to %s; the sweep must stay conservative", d.PaymentStatus)
	}
	if !d.Nonterminal() {
		t.Error("an open checkout must remain in the sweep")
	}

	// And it still settles normally afterwards, so staying nonterminal was not a
	// dead end.
	sess := h.stripe.pay(res.SessionID)
	_ = sess
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestSweepCreditsAnExpiredButPaidSession pins the ordering inside the mapping.
//
// A session can be `expired` with `payment_status = paid`: an asynchronous
// method settles after the window closes. `payment_status` must be consulted
// FIRST, or the sweep would mark a paid deposit CANCELLED and never credit it.
func TestSweepCreditsAnExpiredButPaidSession(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB603)
	res := h.create(t, subject, "op-expired-paid", "25.00")

	h.stripe.pay(res.SessionID)                  // settles
	h.stripe.expireKeepingPayment(res.SessionID) // and the window closes

	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}
