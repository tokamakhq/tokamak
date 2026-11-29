package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// Metadata-only attribution.
//
// A settlement resolves its deposit through our own UNIQUE provider-id columns
// whenever it can, and those are unforgeable: the row holds an id we created.
// The fallback is not. A `payment_intent.succeeded` whose intent we never
// recorded can only be attributed through `tokamak_deposit_id` METADATA — and
// then every remaining check compares the payload against the row the payload
// selected, leaving amount, currency and livemode, all three of which the payer
// chooses.
//
// So another product on the same Stripe account, or a webhook secret paired with
// an API key from a DIFFERENT account (the boot band check proves a band, not an
// account identity), could have credited a deposit for money we never received.
// These tests pin both halves of the fix: the product binding, and the re-read
// through our own credential.

// mintedFor is the tag a legitimate object created by us would carry.
func mintedFor(t *testing.T, h *harness, depositID string) string {
	t.Helper()
	dep := h.deposit(t, depositID)
	return h.binder(t).Sign(billing.BindingOf(dep))
}

// TestMetadataOnlyRecoveryRefusesAnUnboundObject is the attack, verbatim.
//
// Everything the pre-fix verification checked agrees: the deposit id is ours, the
// amount is exactly what we quoted, the currency matches, the livemode matches
// the band. The ONLY thing missing is a product binding — which is the only
// thing a foreign caller cannot produce.
func TestMetadataOnlyRecoveryRefusesAnUnboundObject(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB801)
	res := h.create(t, subject, "op-unbound", "25.00")
	sess := h.stripe.session(res.SessionID)

	h.deliver(t, unboundIntentSucceededEvent("evt_unbound", "pi_foreign_001", sess, false,
		subject, res.DepositID, ""))

	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s from a provider object with no product binding", d.CreditedPrincipal)
	}
	// FAILED rather than processed: a refusal on this path is either an attack or
	// a misconfiguration, and both need to stay visible on the ops surface.
	if state := h.inboxState(t, "evt_unbound"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
	h.assertInvariants(t)
}

// TestMetadataOnlyRecoveryRefusesATagForDifferentTerms pins what the tag COVERS.
//
// A binding over the deposit id alone would authenticate any amount charged
// against that deposit. The tuple includes the gross and the quote version
// precisely so a tag minted for one purchase cannot authenticate another.
func TestMetadataOnlyRecoveryRefusesATagForDifferentTerms(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB802)
	res := h.create(t, subject, "op-wrongterms", "25.00")
	dep := h.deposit(t, res.DepositID)
	sess := h.stripe.session(res.SessionID)

	for name, tampered := range map[string]billing.DepositBinding{
		"different gross": {
			DepositID: dep.DepositID, SubjectID: dep.SubjectID,
			GrossMinor: dep.Quote.GrossMinor + 1, QuoteVersion: dep.Quote.ScheduleID,
		},
		"different subject": {
			DepositID: dep.DepositID, SubjectID: "org_0000000000000000",
			GrossMinor: dep.Quote.GrossMinor, QuoteVersion: dep.Quote.ScheduleID,
		},
		"different quote version": {
			DepositID: dep.DepositID, SubjectID: dep.SubjectID,
			GrossMinor: dep.Quote.GrossMinor, QuoteVersion: "some-other-schedule",
		},
	} {
		tag := h.binder(t).Sign(tampered)
		eventID := "evt_tampered_" + strings.ReplaceAll(name, " ", "_")
		h.deliver(t, unboundIntentSucceededEvent(eventID, "pi_foreign_"+eventID, sess, false,
			subject, res.DepositID, tag))
		if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
			t.Fatalf("%s: credited %s on a tag minted for other terms", name, d.CreditedPrincipal)
		}
		if state := h.inboxState(t, eventID); state != "failed" {
			t.Errorf("%s: inbox state = %q, want failed", name, state)
		}
	}
}

// TestMetadataOnlyRecoveryNeedsTheAccountToConfirm pins the SECOND half.
//
// A valid tag says "we created this object for this deposit". It does not say
// "the money is in our account" — and it cannot, because a tag is a value that
// travels with a payload. The re-read through the configured Stripe credential
// is what answers that, and it is the check that catches the accident the band
// check cannot: a webhook secret paired with an API key from another account.
func TestMetadataOnlyRecoveryNeedsTheAccountToConfirm(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB803)
	res := h.create(t, subject, "op-noconfirm", "25.00")
	sess := h.stripe.session(res.SessionID)

	// A perfectly valid binding, and the session is NOT paid in our account.
	h.deliver(t, unboundIntentSucceededEvent("evt_noconfirm", "pi_foreign_002", sess, false,
		subject, res.DepositID, mintedFor(t, h, res.DepositID)))

	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s for a payment the configured account does not report as settled",
			d.CreditedPrincipal)
	}
	if state := h.inboxState(t, "evt_noconfirm"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
}

// TestMetadataOnlyRecoveryCreditsALegitimateUnboundIntent is the other
// direction, and it matters as much: the fix must not break the case the
// fallback exists for.
//
// The faithful shape of that case is narrow. The deposit HAS a session — that is
// required, because the claim has to converge on a provider object we recorded —
// but it never recorded the payment INTENT, so a `payment_intent.succeeded` for
// it carries no id we know and only its metadata can attribute it. (A create
// response that omits `payment_intent` is a real Stripe shape: what it includes
// depends on expansion.)
//
// With a valid binding, a stored session to converge on, and the money visible
// in our own account, it credits — once.
func TestMetadataOnlyRecoveryCreditsALegitimateUnboundIntent(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB804)
	h.stripe.setOmitNextSessionPaymentIntent()
	res := h.create(t, subject, "op-legit-unbound", "25.00")

	dep := h.deposit(t, res.DepositID)
	if dep.ProviderSessionID == "" {
		t.Fatal("precondition: the deposit must own a session to converge on")
	}
	if dep.ProviderPaymentID != "" {
		t.Fatalf("precondition: the intent must be unrecorded, got %q", dep.ProviderPaymentID)
	}

	h.stripe.pay(res.SessionID)
	sess := h.stripe.session(res.SessionID)
	tag := h.binder(t).Sign(billing.BindingOf(dep))

	h.deliver(t, unboundIntentSucceededEvent("evt_legit", sess.PaymentIntentID, sess, false,
		subject, res.DepositID, tag))

	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if state := h.inboxState(t, "evt_legit"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
	// A redelivery of the same fact is still a no-op, because exactly-once comes
	// from the ledger and not from any of this.
	h.deliver(t, unboundIntentSucceededEvent("evt_legit_again", sess.PaymentIntentID, sess, false,
		subject, res.DepositID, tag))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestMetadataOnlyRecoveryIsRefusedWithoutASecret pins the presence rule.
//
// No binding secret means metadata-only recovery cannot be proved, so it is
// REFUSED rather than performed unverified. The rest of the deposit surface is
// untouched — every other attribution goes through our own unique columns — and
// the assertion below is what makes "the surface still works" a fact rather than
// a claim.
func TestMetadataOnlyRecoveryIsRefusedWithoutASecret(t *testing.T) {
	h := newHarness(t)
	svc := h.serviceWith(t, func(c *deposits.Config) { c.BindingSecrets = nil })
	subject := h.subject(t, 0xB805)
	res := h.create(t, subject, "op-nosecret", "25.00")
	h.stripe.pay(res.SessionID)
	sess := h.stripe.session(res.SessionID)

	// Metadata-only: refused, even though the payment is real and the tag would
	// have verified under a configured secret.
	facts := billing.ProviderPaymentFacts{
		Provider:         billing.ProviderStripe,
		Paid:             true,
		DepositID:        res.DepositID,
		SubjectID:        subject,
		Binding:          mintedFor(t, h, res.DepositID),
		AmountTotalMinor: sess.AmountTotal,
		Currency:         "USD",
		Source:           "test:no-secret",
	}
	if _, err := svc.Credit(context.Background(), facts); err == nil {
		t.Fatal("metadata-only recovery must be refused when no binding secret is configured")
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s with no binding secret configured", d.CreditedPrincipal)
	}

	// And the ordinary path — resolution through our own unique session id — is
	// completely unaffected.
	facts.CheckoutSessionID = sess.ID
	facts.PaymentIntentID = sess.PaymentIntentID
	if _, err := svc.Credit(context.Background(), facts); err != nil {
		t.Fatalf("session-resolved settlement must still work without a binding secret: %v", err)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestOperatorReplayChecksCurrentProviderState is the third leg of the review's
// finding: "operator replay must check CURRENT provider state, not historical
// Paid facts".
//
// The stored payload is what the provider said once. A Checkout session's
// `payment_status` stays `paid` after a refund and after a dispute, so replaying
// a stored "paid" payload would credit money Stripe has already taken back — and
// the credit is write-once, so nothing downstream could undo it.
func TestOperatorReplayChecksCurrentProviderState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(h *harness, sessionID string)
	}{
		{"refunded", func(h *harness, id string) { h.stripe.refund(id) }},
		{"disputed", func(h *harness, id string) { h.stripe.dispute(id) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			subject := h.subject(t, 0xB806)
			res := h.create(t, subject, "op-replay-"+tc.name, "25.00")
			paid := h.stripe.pay(res.SessionID)

			// The event arrives and is stored but not yet drained — the ordinary
			// shape of a backlog, and the state an operator replays from.
			h.ingest(t, checkoutCompletedEvent("evt_replay_"+tc.name, paid, false))

			// Then the money goes away, and the operator presses replay.
			tc.spoil(h, res.SessionID)
			if _, err := h.store.ReplayInboxEvent(context.Background(),
				"evt_replay_"+tc.name, "oncall@tokamak.test", "", "customer says the credit is missing",
				h.now); err != nil {
				t.Fatalf("replay: %v", err)
			}

			h.drain(t)

			if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
				t.Fatalf("a replay credited %s for a %s payment", d.CreditedPrincipal, tc.name)
			}
			if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 0 {
				t.Errorf("deposit_credit effects = %d, want 0", got)
			}
			h.assertInvariants(t)
		})
	}
}

// TestOperatorReplayStillCreditsAGoodPayment is the control for the test above.
//
// A recheck that refused everything would look identical to a recheck that
// works, and the whole reason the replay button exists is to recover a payment
// whose first delivery failed.
func TestOperatorReplayStillCreditsAGoodPayment(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB807)
	res := h.create(t, subject, "op-replay-good", "25.00")
	paid := h.stripe.pay(res.SessionID)
	h.ingest(t, checkoutCompletedEvent("evt_replay_good", paid, false))

	if _, err := h.store.ReplayInboxEvent(context.Background(), "evt_replay_good",
		"oncall@tokamak.test", "", "re-running a stuck event", h.now); err != nil {
		t.Fatalf("replay: %v", err)
	}
	h.drain(t)

	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if state := h.inboxState(t, "evt_replay_good"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
}

// TestAReadThatSeesARefundRefusesTheCredit pins the gate one level down, on the
// sweep rather than on a replay.
//
// The reconcile read is the other path that sees current state, and it must
// refuse for the same reason. Without this, a deposit whose payment was refunded
// before it was ever credited would be credited by the next sweep.
func TestAReadThatSeesARefundRefusesTheCredit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB808)
	res := h.create(t, subject, "op-sweep-refunded", "25.00")
	h.stripe.pay(res.SessionID)
	h.stripe.refund(res.SessionID)

	h.advance(time.Hour)
	out := h.sweep(t, deposits.ScanFull)
	if out.Failed != 1 {
		t.Errorf("sweep failures = %d, want 1: a refunded payment must refuse rather than credit",
			out.Failed)
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s for a refunded payment", d.CreditedPrincipal)
	}
	h.assertInvariants(t)
}
