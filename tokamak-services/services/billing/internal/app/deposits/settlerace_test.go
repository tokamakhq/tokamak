package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The direction the monotone rank exists to PERMIT.
//
// Ranking SUCCEEDED above FAILED and CANCELLED is what lets a payment that
// failed and then settled be recorded. The ranks alone do not make it work: the
// failure columns have to be cleared in the same statement, because
// `deposits_failure_reason` only permits a failure code alongside a FAILED or
// CANCELLED status. Without the clear, the settlement transaction aborts on a
// CHECK violation — the customer's money is taken and no credit is issued, which
// is the worst outcome in the system and one no retry recovers, because the
// payload never changes.

// TestAsyncSettlementAfterAFailureStillCredits is the realistic shape: the
// customer's card is declined, they retry, the retry settles.
func TestAsyncSettlementAfterAFailureStillCredits(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB501)
	res := h.create(t, subject, "op-async", "25.00")
	sess := h.stripe.session(res.SessionID)

	h.deliver(t, paymentIntentFailedEvent("evt_declined", sess, false, res.DepositID))
	failed := h.deposit(t, res.DepositID)
	if failed.PaymentStatus != billing.PaymentFailed {
		t.Fatalf("payment_status = %s, want FAILED", failed.PaymentStatus)
	}
	if failed.FailureCode == "" {
		t.Fatal("a declined payment must record its decline code")
	}

	paid := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_retry_paid", paid, false))

	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	settled := h.deposit(t, res.DepositID)
	// The stale decline code must be GONE: a settled payment displaying
	// "card_declined" to the customer who just paid is a support ticket, and the
	// CHECK would have refused the credit outright.
	if settled.FailureCode != "" || settled.FailureMessage != "" {
		t.Errorf("a settled deposit still carries the earlier failure (%q / %q)",
			settled.FailureCode, settled.FailureMessage)
	}
}

// TestCancelledThenSettledStillCredits is the same hazard on the other negative
// terminal — `payment_intent.canceled` stamps a cancellation reason.
func TestCancelledThenSettledStillCredits(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB502)
	res := h.create(t, subject, "op-cancel-settle", "25.00")
	sess := h.stripe.session(res.SessionID)

	if _, err := h.store.AdvanceDeposit(context.Background(), billing.AdvanceDepositCommand{
		DepositID:      res.DepositID,
		To:             billing.PaymentCancelled,
		FailureCode:    "abandoned",
		FailureMessage: "the customer walked away",
		Now:            h.now,
	}); err != nil {
		t.Fatal(err)
	}

	paid := h.stripe.pay(sess.ID)
	h.deliver(t, checkoutCompletedEvent("evt_late_settle", paid, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if d := h.deposit(t, res.DepositID); d.FailureCode != "" {
		t.Errorf("a settled deposit still carries %q", d.FailureCode)
	}
}

// TestSucceededIsReachableOnlyThroughTheSettlementCommand pins the ONE place
// where the four orthogonal aggregates are deliberately coupled.
//
// The monotone rank permits FAILED -> SUCCEEDED, and it must. What it must not
// permit is reaching SUCCEEDED as a bare STATUS write, because "the provider
// paid and no wallet was credited" is not a disagreement between two truths —
// it is money Stripe holds that nobody has. The schema makes the pair
// unrepresentable, and the store refuses the target at the boundary so the
// caller gets the rule rather than a CHECK violation from three frames deeper.
func TestSucceededIsReachableOnlyThroughTheSettlementCommand(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB503)
	res := h.create(t, subject, "op-refail", "25.00")

	if _, err := h.store.AdvanceDeposit(context.Background(), billing.AdvanceDepositCommand{
		DepositID: res.DepositID, To: billing.PaymentFailed,
		FailureCode: "card_declined", FailureMessage: "Your card was declined.",
		Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := h.store.AdvanceDeposit(context.Background(), billing.AdvanceDepositCommand{
		DepositID: res.DepositID, To: billing.PaymentSucceeded, Now: h.now,
	})
	if err == nil {
		t.Fatal("a bare status write to SUCCEEDED must be refused: it would strand a payment")
	}
	if !strings.Contains(err.Error(), "settlement command") {
		t.Errorf("the refusal should name the alternative, got: %v", err)
	}
	// The DATABASE refuses it too, independently of the Go guard — otherwise the
	// boundary check is the only thing standing between a repair script and a
	// stranded payment.
	//
	// The failure columns are cleared in the same statement on purpose: leaving
	// them would trip `deposits_failure_reason` first, and this assertion is
	// about the NEW constraint rather than about which of two guards happens to
	// fire earlier.
	_, derr := h.pool(t).Exec(context.Background(), `
UPDATE deposits SET
  payment_status = 'SUCCEEDED', payment_failure_code = NULL, payment_failure_message = NULL
WHERE deposit_id = $1::uuid`, res.DepositID)
	if derr == nil {
		t.Fatal("the deposits CHECK must refuse SUCCEEDED with a zero credited principal")
	}
	if !strings.Contains(derr.Error(), "deposits_succeeded_iff_credited") {
		t.Errorf("the refusal should name the constraint, got: %v", derr)
	}

	// And the legitimate route still works, still clears the stale decline code,
	// and still refuses a regression afterwards.
	paid := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_refail_paid", paid, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if d := h.deposit(t, res.DepositID); d.FailureCode != "" || d.FailureMessage != "" {
		t.Errorf("the failure reason survived the settlement: %q / %q", d.FailureCode, d.FailureMessage)
	}
	if _, err := h.store.AdvanceDeposit(context.Background(), billing.AdvanceDepositCommand{
		DepositID: res.DepositID, To: billing.PaymentFailed, Now: h.now,
	}); err == nil {
		t.Error("SUCCEEDED -> FAILED must still be refused")
	}
}

// TestCreditedPrincipalIsTheQuoteOrNothing pins the all-or-nothing credit.
//
// A deposit is one indivisible purchase, so a partial credit is not a smaller
// version of a real state — it is a wallet that disagrees with what the customer
// bought, and every LG invariant would still report it balanced. The settlement
// command cannot produce one (it reads the principal from the deposit's own
// quote), which is exactly why the guard belongs in the database: the paths that
// could produce one are the ones no Go test will ever cover.
func TestCreditedPrincipalIsTheQuoteOrNothing(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB504)
	res := h.create(t, subject, "op-partial", "25.00")
	paid := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_partial", paid, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// A "correction" to a smaller credit. Refused by the write-once rule first,
	// which is the stronger of the two guards.
	_, err := h.pool(t).Exec(context.Background(),
		`UPDATE deposits SET credited_principal = 5 WHERE deposit_id = $1::uuid`, res.DepositID)
	if err == nil {
		t.Fatal("a credited principal must never be revised (LG-9)")
	}

	// And on a FRESH deposit — where the write-once rule does not apply, because
	// nothing was credited yet — the all-or-nothing CHECK is what refuses.
	other := h.create(t, subject, "op-partial-2", "25.00")
	_, err = h.pool(t).Exec(context.Background(), `
UPDATE deposits SET
  payment_status = 'SUCCEEDED', credited_principal = 5, debt_repaid_amount = 5,
  credited_at = now()
WHERE deposit_id = $1::uuid`, other.DepositID)
	if err == nil {
		t.Fatal("crediting less than the quoted principal must be refused")
	}
	if !strings.Contains(err.Error(), "deposits_credited_all_or_nothing") {
		t.Errorf("the refusal should name the constraint, got: %v", err)
	}
}

// TestProviderIdsAreWriteOnce pins all FIVE of them.
//
// the schema protected the session, the intent and the charge and left the balance
// transaction and the customer rebindable. Those two are what a finance
// reconciliation joins on — the balance transaction ties our figure to Stripe's
// payout ledger, the customer is who Stripe thinks paid — so a rebind re-points
// a settled deposit at another payment's money trail and breaks the join used to
// prove the books.
func TestProviderIdsAreWriteOnce(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB505)
	res := h.create(t, subject, "op-writeonce", "25.00")
	h.stripe.pay(res.SessionID)
	// Settled through the SWEEP rather than the webhook, because only the
	// authoritative read expands `payment_intent.latest_charge.balance_transaction`
	// — a `checkout.session.completed` payload carries neither. That asymmetry is
	// the reason the duplicate-settlement branch stamps late-arriving ids at all.
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	d := h.deposit(t, res.DepositID)
	for _, tc := range []struct {
		col, want string
	}{
		{"stripe_checkout_session_id = 'cs_other'", "checkout session"},
		{"stripe_payment_intent_id = 'pi_other'", "payment intent"},
		{"stripe_charge_id = 'ch_other'", "charge"},
		{"stripe_balance_transaction_id = 'txn_other'", "balance transaction"},
		{"stripe_customer_id = 'cus_other'", "Stripe customer"},
	} {
		_, err := h.pool(t).Exec(context.Background(),
			`UPDATE deposits SET `+tc.col+` WHERE deposit_id = $1::uuid`, res.DepositID)
		if err == nil {
			t.Errorf("UPDATE deposits SET %s must be refused: provider ids are write-once", tc.col)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("the refusal for %q should name the object (%q), got: %v", tc.col, tc.want, err)
		}
	}
	// The ids the settlement bound are all present, so the test above is not
	// passing merely because the columns were NULL.
	if d.ProviderChargeID == "" || d.ProviderSettlementID == "" || d.ProviderCustomerID == "" {
		t.Errorf("the settlement must bind charge / balance transaction / customer, got %q / %q / %q",
			d.ProviderChargeID, d.ProviderSettlementID, d.ProviderCustomerID)
	}
}

// TestFeeScheduleRetirementIsFinalAndWindowsDoNotOverlap pins LG-27's two
// remaining holes.
//
// the schema said "only effective_to may be stamped" and then permitted every
// rewrite of it, and it enforced only "at most one OPEN-ENDED schedule per
// currency" — so two finite windows could cover the same instant and the
// applicable fee would be decided by a query's ORDER BY. A fee nobody ratified
// is the same defect whether it comes from a bad rate or from a tie-break.
func TestFeeScheduleRetirementIsFinalAndWindowsDoNotOverlap(t *testing.T) {
	h := newHarness(t)
	pool := h.pool(t)
	ctx := context.Background()

	// An overlapping successor for the seeded USD schedule (epoch → NULL) is
	// refused. Note this is refused by the OVERLAP trigger, not by the
	// one-open-schedule index: the successor has a finite window.
	_, err := pool.Exec(ctx, `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, effective_to, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('overlap-usd-v2', 2, 'USD', '2026-01-01', '2027-01-01', 0.06,
        80, 500, 2500000, 2, 'half_up')`)
	if err == nil {
		t.Fatal("two USD schedules covering one instant must be refused")
	}
	if !strings.Contains(err.Error(), "overlap") {
		t.Errorf("the refusal should name the rule, got: %v", err)
	}

	// Retiring the seeded schedule and inserting an abutting successor is the
	// SUPPORTED shape: [epoch, T) then [T, ∞).
	if _, err := pool.Exec(ctx,
		`UPDATE fee_schedules SET effective_to = '2027-01-01' WHERE fee_schedule_id = 'launch-usd-v1'`); err != nil {
		t.Fatalf("retiring a schedule must be permitted: %v", err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('successor-usd-v2', 2, 'USD', '2027-01-01', 0.06, 80, 500, 2500000, 2, 'half_up')`); err != nil {
		t.Fatalf("an abutting successor must be permitted: %v", err)
	}

	// A retirement is FINAL. Un-retiring would re-open a window the successor
	// already covers, and moving it would re-rate the boundary retroactively.
	for _, stmt := range []string{
		`UPDATE fee_schedules SET effective_to = NULL WHERE fee_schedule_id = 'launch-usd-v1'`,
		`UPDATE fee_schedules SET effective_to = '2028-01-01' WHERE fee_schedule_id = 'launch-usd-v1'`,
	} {
		if _, err := pool.Exec(ctx, stmt); err == nil {
			t.Errorf("%q must be refused: a retirement is final", stmt)
		} else if !strings.Contains(err.Error(), "retirement is final") {
			t.Errorf("the refusal for %q should name the rule, got: %v", stmt, err)
		}
	}
}
