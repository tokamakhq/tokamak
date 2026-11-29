package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// Confirmation before settlement, and the two things a stored payload may never
// do: authorise a mutation on its own, or cause something to be CREATED.

// TestABackloggedPaidEventIsConfirmedBeforeCrediting is the general case of what
// used to be a special one.
//
// The re-read against current provider state was gated on "was this an operator
// replay", and that is far too narrow. A backlogged event, an event retried after
// a transient failure, and a plain redelivery are all exactly as stale as a
// replay — and much more common. Nothing here replays anything: the event is
// ingested, the payment is refunded at the provider, and the ORDINARY drain runs.
func TestABackloggedPaidEventIsConfirmedBeforeCrediting(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD01)
	res := h.create(t, subject, "op-backlog", "25.00")
	paid := h.stripe.pay(res.SessionID)

	// The event lands in the inbox and waits — a backlog, a lease that expired, a
	// worker that was restarted. No replay is involved.
	h.ingest(t, checkoutCompletedEvent("evt_backlog", paid, false))
	h.stripe.refund(res.SessionID)
	h.drain(t)

	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s from a stored payload for money that had been refunded",
			d.CreditedPrincipal)
	}
	if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 0 {
		t.Errorf("deposit_credit effects = %d, want 0", got)
	}
	if state := h.inboxState(t, "evt_backlog"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
	h.assertInvariants(t)
}

// TestAPaidEventNeverCreatesAPayableSession is the sharpest of the never-create
// rules.
//
// The paid-claim path used to call the SWEEP's reconcile, and that one re-drives
// a checkout for a deposit with no session. So an event asserting "this deposit
// was paid" could mint a fresh payable session for a purchase nobody had paid
// for: an assertion of payment producing a way to pay.
func TestAPaidEventNeverCreatesAPayableSession(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD02)
	depositID := crashedCreate(t, h, subject, "op-nocreate")

	_, sessionsBefore, _ := h.stripe.counts()
	dep := h.deposit(t, depositID)
	// A paid claim carrying a VALID product binding for this very deposit — the
	// strongest evidence a payload can carry — and it still must not create.
	tag := h.binder(t).Sign(billing.BindingOf(dep))
	h.deliver(t, unboundIntentSucceededEvent("evt_nocreate", "pi_nocreate_001",
		&fakeSession{AmountTotal: dep.Quote.GrossMinor, Currency: "USD"},
		false, subject, depositID, tag))

	_, sessionsAfter, _ := h.stripe.counts()
	if sessionsAfter != sessionsBefore {
		t.Fatalf("an event asserting a payment created %d checkout session(s)",
			sessionsAfter-sessionsBefore)
	}
	after := h.deposit(t, depositID)
	if after.ProviderSessionID != "" {
		t.Errorf("a session was bound from a paid claim: %q", after.ProviderSessionID)
	}
	if !after.CreditedPrincipal.IsZero() {
		t.Errorf("credited %s with no confirmable provider object", after.CreditedPrincipal)
	}
	if state := h.inboxState(t, "evt_nocreate"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}
}

// TestMetadataCannotPoisonAStatus closes the other half of the metadata rule.
//
// The binding gate only ever guarded CREDITING. A non-paying event — a failure, a
// cancellation, an expiry — attributed purely by caller-writable metadata could
// still advance a live deposit's status and bind provider ids to it write-once.
// So a foreign product on the same Stripe account could mark somebody's
// paid-and-pending purchase FAILED by naming its deposit id.
func TestMetadataCannotPoisonAStatus(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD03)
	res := h.create(t, subject, "op-poison", "25.00")
	before := h.deposit(t, res.DepositID)

	// (a) A failure event whose payment intent we have never seen, naming our
	// deposit in metadata, with no product binding.
	h.deliver(t, paymentIntentFailedEventWithIntent("evt_poison", "pi_foreign_poison",
		res.DepositID, subject, "", before.Quote.GrossMinor))

	after := h.deposit(t, res.DepositID)
	if after.PaymentStatus != before.PaymentStatus {
		t.Fatalf("a metadata-only failure event moved the status %s -> %s",
			before.PaymentStatus, after.PaymentStatus)
	}
	if after.FailureCode != "" {
		t.Errorf("a foreign event stamped the failure code %q", after.FailureCode)
	}
	if after.ProviderPaymentID == "pi_foreign_poison" {
		t.Error("a foreign event bound its own payment intent to our deposit")
	}
	if state := h.inboxState(t, "evt_poison"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}

	// (b) The same event WITH a valid product binding is still refused, and this
	// is the case that shows the tag alone is not enough: it covers the deposit,
	// the subject, the gross and the quote version, but NOT the provider object
	// id — so a same-account product can copy a valid one onto its own object.
	// The deposit's own intent is what the event has to agree with.
	tag := h.binder(t).Sign(billing.BindingOf(before))
	h.deliver(t, paymentIntentFailedEventWithIntent("evt_poison_bound", "pi_foreign_poison2",
		res.DepositID, subject, tag, before.Quote.GrossMinor))
	bound := h.deposit(t, res.DepositID)
	if bound.PaymentStatus != before.PaymentStatus {
		t.Errorf("a bound-but-foreign event moved the status: %s -> %s",
			before.PaymentStatus, bound.PaymentStatus)
	}
	if state := h.inboxState(t, "evt_poison_bound"); state != "failed" {
		t.Errorf("inbox state = %q, want failed: a valid tag on somebody else's object is "+
			"still somebody else's object", state)
	}

	// (c) The LEGITIMATE path still works: the same failure carrying the intent
	// this deposit actually owns resolves through our own unique column, so the
	// payload's status and its decline code are recorded.
	h.deliver(t, paymentIntentFailedEvent("evt_poison_real",
		h.stripe.session(res.SessionID), false, res.DepositID))
	real := h.deposit(t, res.DepositID)
	if real.PaymentStatus != billing.PaymentFailed {
		t.Errorf("payment_status = %s, want FAILED for the deposit's own intent", real.PaymentStatus)
	}
	if real.FailureCode == "" {
		t.Error("a legitimate failure must still record the provider's decline code")
	}
}

// TestMetadataOnlyClaimNeedsAStoredProviderObject is the convergence rule, and it
// is not redundant with the binding.
//
// The HMAC tag lives in the provider's METADATA and covers (deposit, subject,
// gross, quote version). It does NOT cover the provider object id — so a product
// on the same Stripe account can copy a valid tag onto its own session. With a
// fallback to the payload's session id, the re-read would then confirm THAT
// object, in our own account, and every check would pass: the tag verifies, the
// money is real, the amount matches. Requiring the object to be one WE recorded
// is what makes the re-read mean anything.
func TestMetadataOnlyClaimNeedsAStoredProviderObject(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD04)
	depositID := crashedCreate(t, h, subject, "op-noconverge")
	dep := h.deposit(t, depositID)
	tag := h.binder(t).Sign(billing.BindingOf(dep))

	// The claim names a session that is NOT one of ours — another product's object
	// on the same Stripe account, carrying a copied but perfectly valid tag.
	_, _, readsBefore := h.stripe.counts()
	facts := billing.ProviderPaymentFacts{
		Provider:          billing.ProviderStripe,
		Paid:              true,
		DepositID:         depositID,
		SubjectID:         subject,
		Binding:           tag,
		AmountTotalMinor:  dep.Quote.GrossMinor,
		Currency:          "USD",
		CheckoutSessionID: "cs_someone_elses_product", // the object the payload names
		Source:            "test:copied-tag",
	}
	if _, err := h.svc.Credit(context.Background(), facts); err == nil {
		t.Fatal("a metadata-only claim naming somebody else's session must be refused")
	}
	// And it is refused BEFORE any provider read: the convergence rule is what
	// makes the re-read meaningful, so it cannot be the re-read that discovers
	// the problem. With the old fallback, this is the call that would have
	// confirmed a foreign object in our own account.
	if _, _, readsAfter := h.stripe.counts(); readsAfter != readsBefore {
		t.Errorf("the provider was read %d time(s) for an object this deposit does not own",
			readsAfter-readsBefore)
	}
	if d := h.deposit(t, depositID); !d.CreditedPrincipal.IsZero() {
		t.Fatalf("credited %s from a session this deposit does not own", d.CreditedPrincipal)
	}
	if d := h.deposit(t, depositID); d.ProviderSessionID != "" {
		t.Errorf("bound a foreign session: %q", d.ProviderSessionID)
	}
}

// TestTheSettlementCommandIsRecordedOnlyWhenCredited pins the audit half.
//
// `deposit:<id>:credit` names an ECONOMIC EFFECT. Stamping it on an event that
// credited nothing claims an effect that did not happen — and the inbox's
// settlement column is exactly what someone reads during an incident to ask
// "which events moved money".
func TestTheSettlementCommandIsRecordedOnlyWhenCredited(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD05)
	res := h.create(t, subject, "op-command", "25.00")

	// A paid claim the provider does not confirm: the session is still unpaid.
	// No command is recorded, and the event stays VISIBLE rather than being filed
	// away as handled — "the payload says paid and the account does not" is either
	// a foreign claim or a provider lag, and the two have to be told apart by a
	// human.
	h.deliver(t, paymentIntentSucceededEvent("evt_unconfirmed",
		h.stripe.session(res.SessionID), false, subject, res.DepositID))
	if cmd := h.settlementCommand(t, "evt_unconfirmed"); cmd != "" {
		t.Errorf("settlement command = %q for an event that credited nothing", cmd)
	}
	if state := h.inboxState(t, "evt_unconfirmed"); state != "failed" {
		t.Errorf("inbox state = %q, want failed", state)
	}

	// Now the payment is real, and the same shape of event records the command.
	paid := h.stripe.pay(res.SessionID)
	h.deliver(t, paymentIntentSucceededEvent("evt_confirmed", paid, false, subject, res.DepositID))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if cmd := h.settlementCommand(t, "evt_confirmed"); cmd != "deposit:"+res.DepositID+":credit" {
		t.Errorf("settlement command = %q, want the deposit credit command", cmd)
	}
}

// TestGraceExpiredPaymentIsRecoverableByAnOperator is HIGH-1's survivor.
//
// The grace window is bounded on purpose, and past it the sweep stops looking.
// That leaves a real hole if the only operator verb is a manual close: closing
// records that a human stopped asking and credits nothing, so a payment that
// settled on day four would be abandoned with an audit trail saying it was
// handled. The re-read verb is the recovery path.
func TestGraceExpiredPaymentIsRecoverableByAnOperator(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD06)
	res := h.create(t, subject, "op-grace-recover", "25.00")
	h.deliver(t, paymentIntentFailedEvent("evt_grace_recover_failed",
		h.stripe.session(res.SessionID), false, res.DepositID))

	// The payment settles, no webhook arrives, and the window closes.
	h.stripe.pay(res.SessionID)
	h.advance(billing.DefaultTerminalGrace + time.Hour)
	if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
		t.Fatalf("the sweep visited %d deposits past the grace window", out.Visited)
	}
	if d := h.deposit(t, res.DepositID); !d.CreditedPrincipal.IsZero() {
		t.Fatal("precondition: the deposit must still be uncredited here")
	}

	// The operator asks. This is the whole point: the money is recoverable.
	if _, err := h.store.RecordOperatorReconcile(context.Background(),
		billing.OperatorReconcileCommand{
			DepositID: res.DepositID, Actor: "oncall@tokamak.test",
			Reason: "customer says they paid on Friday", Now: h.now,
		}); err != nil {
		t.Fatalf("record operator reconcile: %v", err)
	}
	if _, err := h.svc.ReconcileNow(context.Background(), res.DepositID, billing.ReconcileCandidate{}); err != nil {
		t.Fatalf("operator reconcile: %v", err)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// And it is audited, because it moved money.
	if n := h.countAudit(t, "deposit_reconcile", res.DepositID); n != 1 {
		t.Errorf("deposit_reconcile audit rows = %d, want 1", n)
	}
}

// TestAnOperatorReconcileCannotCreate pins the one thing the verb must not do.
//
// An operator asking about a payment is not authorising a new way to pay — with
// or without a candidate session. A deposit whose session was never recorded has
// nothing to re-read, and the honest answer is to say so and ask for the id,
// not to mint a fresh checkout for a purchase the customer may have abandoned
// days ago.
func TestAnOperatorReconcileCannotCreate(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xBD07)
	depositID := crashedCreate(t, h, subject, "op-opnocreate")
	_, sessionsBefore, _ := h.stripe.counts()

	_, err := h.svc.ReconcileNow(context.Background(), depositID, billing.ReconcileCandidate{})
	if err == nil {
		t.Fatal("an operator re-read of a session-less deposit must refuse rather than create")
	}
	// The refusal has to be actionable: it names the missing input rather than
	// just failing, because the operator is the only party who can supply it.
	if pe := billing.AsProtocolError(err); pe == nil || pe.Code != billing.CodeOperatorReview {
		t.Errorf("code = %v, want %s", err, billing.CodeOperatorReview)
	}
	if !strings.Contains(err.Error(), "checkout_session_id") {
		t.Errorf("the refusal must tell the operator what to supply, got: %v", err)
	}
	_, sessionsAfter, _ := h.stripe.counts()
	if sessionsAfter != sessionsBefore {
		t.Errorf("the operator re-read created %d session(s)", sessionsAfter-sessionsBefore)
	}
}

// TestVerificationRefusesAMismatchedPayment pins the exact-match verification.
//
// Every one of these is a payment that is NOT for this deposit, and each is
// refused with a named field. There is no tolerance anywhere, including on the
// amount: a payment for a different amount than we quoted is not a payment for
// this deposit, whatever the difference.
//
// The mutations are applied to the PROVIDER's own view of the session, not to
// the caller's facts, and that is the whole shape of the fix this test was
// rewritten for. The settlement no longer rests on what a caller (or a stored
// webhook payload) asserts — it re-reads the provider and verifies THAT — so
// tampering with the caller's numbers would prove nothing about the gate. Making
// the provider wrong is now the only way to exercise it, which also makes this a
// stronger test than the version that fed structs to a function.
func TestVerificationRefusesAMismatchedPayment(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB309)
	res := h.create(t, subject, "op-verify", "25.00")
	sess := h.stripe.pay(res.SessionID)
	d := h.deposit(t, res.DepositID)

	facts := func() billing.ProviderPaymentFacts {
		return billing.ProviderPaymentFacts{
			Provider:          billing.ProviderStripe,
			Paid:              true,
			DepositID:         res.DepositID,
			SubjectID:         subject,
			AmountTotalMinor:  d.Quote.GrossMinor,
			Currency:          "USD",
			Livemode:          false,
			CheckoutSessionID: sess.ID,
			Source:            "test",
		}
	}
	// The control: an honest provider credits.
	if _, err := h.svc.Credit(context.Background(), facts()); err != nil {
		t.Fatalf("the matching facts must credit: %v", err)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// Each mutation must be refused. They run against an ALREADY-credited
	// deposit, so a bug that let one through would be visible as a second effect
	// — a stronger assertion than merely getting an error.
	mutations := map[string]func(*fakeSession){
		"one cent short": func(s *fakeSession) { s.AmountTotal-- },
		"one cent over":  func(s *fakeSession) { s.AmountTotal++ },
		"wrong currency": func(s *fakeSession) { s.Currency = "EUR" },
		"wrong livemode": func(s *fakeSession) { s.Livemode = true },
		"another org": func(s *fakeSession) {
			// A REPLACED map, not a mutated one, so the snapshot can restore it.
			next := map[string]string{}
			for k, v := range s.Metadata {
				next[k] = v
			}
			next["tokamak_billing_subject_id"] = "org_00000000deadbeef"
			s.Metadata = next
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			snapshot := h.stripe.tamper(sess.ID, mutate)
			defer h.stripe.restoreSession(sess.ID, snapshot)

			_, err := h.svc.Credit(context.Background(), facts())
			if err == nil {
				t.Fatal("expected the verification to refuse")
			}
			pe := billing.AsProtocolError(err)
			if pe.Code != billing.CodeVerificationFailed {
				t.Errorf("code = %q, want a verification refusal", pe.Code)
			}
			if !pe.Terminal {
				t.Error("a mismatched payment will say the same thing on every read; it must be terminal")
			}
		})
	}

	// The two REVERSAL flags used to belong to the map above, as terminal
	// paging refusals. B4a relaxes that gate (plan §5 B4a deliverable 4) and this
	// is where the change is recorded:
	//
	//   - for a CREDITED deposit, "the money came back" is no longer an
	//     unmodelable disagreement. It is a reversal, and B4a's settlement either
	//     finds one already applied (quiet success) or applies it. See
	//     TestTheB3ReversalGateIsNowIdempotent for that path with real refund and
	//     dispute objects behind the flags.
	//   - what is refused HERE is a provider view that CONTRADICTS ITSELF: a charge
	//     claiming refunded money with no refund object, or claiming to be disputed
	//     with no dispute. Neither has a modelled resolution, so both still refuse
	//     — but RETRYABLE rather than terminal, because a just-created refund or
	//     dispute can lag its charge by a moment and a terminal verdict would
	//     abandon a real reversal.
	contradictions := map[string]func(*fakeSession){
		"refunded with no refund object": func(s *fakeSession) { s.AmountRefunded = s.AmountTotal },
		"disputed with no dispute":       func(s *fakeSession) { s.Disputed = true },
	}
	for name, mutate := range contradictions {
		t.Run(name, func(t *testing.T) {
			snapshot := h.stripe.tamper(sess.ID, mutate)
			defer h.stripe.restoreSession(sess.ID, snapshot)

			_, err := h.svc.Credit(context.Background(), facts())
			if err == nil {
				t.Fatal("a self-contradictory provider view must be refused")
			}
			pe := billing.AsProtocolError(err)
			if pe.Code != billing.CodeVerificationFailed {
				t.Errorf("code = %q, want a verification refusal", pe.Code)
			}
			if !pe.Retryable {
				t.Error("a reversal object can lag its charge; the refusal must be retryable")
			}
		})
	}

	// And a claim naming a session that is not this deposit's is refused too —
	// that one is an ATTRIBUTION failure rather than a verification one, so it
	// resolves nowhere and never reaches the money checks.
	t.Run("another session", func(t *testing.T) {
		f := facts()
		f.CheckoutSessionID = "cs_someone_else"
		if _, err := h.svc.Credit(context.Background(), f); err == nil {
			t.Fatal("a claim naming an unknown session must be refused")
		}
	})

	// Still exactly once, after every refusal.
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}
