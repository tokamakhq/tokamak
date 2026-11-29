package deposits_test

import (
	"context"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// Provenance and the duplicate-settlement branch.
//
// The settlement UPDATE writes every provider id with `coalesce(stored, new)`,
// which never overwrites — the safe half. What it did not do was NOTICE: a
// payload naming a different charge than the one already bound was silently
// discarded and the credit went through. Silence is the problem. Two charges for
// one deposit means either two payments (we would be crediting one and ignoring
// the other) or an event from somewhere else, and neither is visible if the
// disagreement is dropped.

// TestSettlementRefusesADisagreeingChargeProvenance pins the comparison.
func TestSettlementRefusesADisagreeingChargeProvenance(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB901)
	res := h.create(t, subject, "op-provenance", "25.00")
	h.stripe.pay(res.SessionID)
	// Settled through the sweep, because only the authoritative read expands the
	// charge and the balance transaction — a session webhook payload carries
	// neither, so nothing would be bound to disagree with.
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	bound := h.deposit(t, res.DepositID)
	if bound.ProviderChargeID == "" || bound.ProviderSettlementID == "" {
		t.Fatalf("the sweep must bind the charge and balance transaction, got %q / %q",
			bound.ProviderChargeID, bound.ProviderSettlementID)
	}

	sess := h.stripe.session(res.SessionID)
	h.deliver(t, paymentIntentSucceededEventWithCharge("evt_other_charge", sess, false,
		subject, res.DepositID, "ch_somebody_elses"))

	// Still credited exactly once — the disagreement refuses, it does not
	// double-credit — and the stored provenance is untouched.
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	after := h.deposit(t, res.DepositID)
	if after.ProviderChargeID != bound.ProviderChargeID {
		t.Errorf("charge id changed from %q to %q", bound.ProviderChargeID, after.ProviderChargeID)
	}
	// FAILED, not processed: a payment whose provenance disagrees is exactly what
	// the ops surface exists for, and marking it processed would hide it.
	if state := h.inboxState(t, "evt_other_charge"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: a disagreeing charge must not be swallowed", state)
	}
}

// TestANonSuccessEventNeverBindsChargeProvenance pins the other half of MED-3.
//
// The charge is the money movement and the balance transaction is its line in
// Stripe's payout ledger, so both belong to a VERIFIED settled payment. A status
// transition is by definition a path where nothing was verified, and the columns
// are write-once — so the first such write would also be the last, permanently
// binding a deposit to the provenance of a payment nobody checked.
//
// The command struct no longer has the fields, which is a compile-time
// guarantee; this is the behavioural one.
func TestANonSuccessEventNeverBindsChargeProvenance(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB902)
	res := h.create(t, subject, "op-nobind", "25.00")
	sess := h.stripe.session(res.SessionID)

	h.deliver(t, paymentIntentFailedEvent("evt_failed_nobind", sess, false, res.DepositID))
	d := h.deposit(t, res.DepositID)
	if d.PaymentStatus != billing.PaymentFailed {
		t.Fatalf("payment_status = %s, want FAILED", d.PaymentStatus)
	}
	if d.ProviderChargeID != "" || d.ProviderSettlementID != "" {
		t.Errorf("a failure event bound charge provenance: %q / %q",
			d.ProviderChargeID, d.ProviderSettlementID)
	}
}

// TestDuplicateSettlementConfirmsTheStoredSplit pins the zero-row branch.
//
// A duplicate settlement used to return success on the strength of the row
// saying "already credited", without ever looking at WHAT was credited. That is
// how a discrepancy survives every retry, every dashboard and every invariant
// check that looks at one side only. The branch now compares the stored figures
// against the quote and against the ledger's own split before reporting success.
//
// The wallet here carries DEBT, so the split is a real two-part one rather than
// the trivial all-spendable case — otherwise the debt comparison would be
// satisfied by both halves being zero.
func TestDuplicateSettlementConfirmsTheStoredSplit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB903)
	ctx := context.Background()

	// A debt of $10 against a $25 purchase: LG-11 repays the debt first and the
	// remaining $15 becomes a spendable lot.
	h.manufactureDebt(t, subject, "b903", "10.00")

	res := h.create(t, subject, "op-dup-split", "25.00")
	paid := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_dup_split_1", paid, false))

	first := h.deposit(t, res.DepositID)
	if first.DebtRepaidAmount != money.MustParse("10.00") {
		t.Fatalf("debt repaid = %s, want 10.00", first.DebtRepaidAmount)
	}

	// The same economic fact arriving again, through a different event type —
	// which is the shape the convergence on one settlement command exists for.
	out, err := h.store.SettleDeposit(ctx, billing.SettleDepositCommand{
		DepositID: res.DepositID,
		Verified: billing.ProviderPaymentFacts{
			Paid: true, DepositID: res.DepositID, SubjectID: subject,
			AmountTotalMinor: first.Quote.GrossMinor, Currency: "USD",
			Source: "test:duplicate",
		},
	})
	if err != nil {
		t.Fatalf("duplicate settlement must succeed: %v", err)
	}
	if !out.Duplicate {
		t.Fatal("the second settlement must report itself a duplicate")
	}
	// The STORED figures, and they must still add up to the quoted principal.
	if out.DebtRepaid != money.MustParse("10.00") || out.Spendable != money.MustParse("15.00") {
		t.Errorf("duplicate reported split %s + %s, want 10.00 + 15.00",
			out.DebtRepaid, out.Spendable)
	}
	sum, err := money.Add(out.DebtRepaid, out.Spendable)
	if err != nil {
		t.Fatal(err)
	}
	if sum != first.Quote.PrincipalAmount {
		t.Errorf("split sums to %s, want the quoted principal %s", sum, first.Quote.PrincipalAmount)
	}
	if out.Deposit.CreditedPrincipal != first.Quote.PrincipalAmount {
		t.Errorf("credited principal = %s, want %s",
			out.Deposit.CreditedPrincipal, first.Quote.PrincipalAmount)
	}
	h.assertInvariants(t)
}
