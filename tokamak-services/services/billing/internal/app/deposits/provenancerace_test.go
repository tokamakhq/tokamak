package deposits_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The last place a provenance comparison can be made, and therefore the only
// place it counts.
//
// Every caller compares the payload's provider ids against the deposit before
// settling, and every one of those comparisons reads the deposit BEFORE taking
// the wallet lock. That is exactly one race wide, and two operators recovering
// the same parked deposit reach it: both read it unbound, both verify their own
// paid session's product binding, the first settles and binds, and the second
// arrives at the settlement holding a view in which nothing was bound.
//
// Its credit is then a duplicate — and the duplicate branch validated the quote
// and the LG-11 split, neither of which mentions provider objects. So the second
// operator was told "recovered" about a session that was never bound and whose
// money was never accounted for. Two real payments existed and the system claimed
// one of them twice: the exact class of defect this work exists to close, arrived
// at through the mechanism built to close it.

// TestSettleDepositRefusesAStaleUnboundView is the defect, deterministically.
//
// It calls the settlement directly with facts naming a different session, which
// is precisely the state the losing operator is in: a pre-bind view of a deposit
// that has since been bound. Nothing above the store can catch it, because
// everything above the store already looked.
func TestSettleDepositRefusesAStaleUnboundView(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xC001)
	ctx := context.Background()

	// The winner settles normally. Its session is bound; its CHARGE is not,
	// because the provider reports the payment without a `latest_charge` — a real
	// shape (what a payload carries depends on expansion) and the one that leaves
	// a provenance GAP for the loser's fill to land in. That gap is what makes the
	// second half of this test possible at all.
	res := h.create(t, subject, "op-stale-view", "25.00")
	h.stripe.pay(res.SessionID)
	h.stripe.tamper(res.SessionID, func(s *fakeSession) {
		s.ChargeID, s.BalanceTxnID = "", ""
	})
	paid := h.stripe.session(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_stale_winner", paid, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	winner := h.deposit(t, res.DepositID)
	if winner.ProviderSessionID == "" {
		t.Fatal("precondition: the winner must have bound its session")
	}
	if winner.ProviderChargeID != "" {
		t.Fatalf("precondition: the charge must be unbound, got %q", winner.ProviderChargeID)
	}

	// The loser arrives with a DIFFERENT session, and with a charge and balance
	// transaction of its own. Before this fix the duplicate branch reported
	// success — and the late-id fill would have written the loser's charge and
	// balance transaction onto the winner's deposit, because those columns were
	// still empty and the fill only coalesces.
	_, err := h.store.SettleDeposit(ctx, billing.SettleDepositCommand{
		DepositID: res.DepositID,
		Verified: billing.ProviderPaymentFacts{
			Paid:                 true,
			DepositID:            res.DepositID,
			SubjectID:            subject,
			AmountTotalMinor:     winner.Quote.GrossMinor,
			Currency:             "USD",
			CheckoutSessionID:    "cs_the_other_operators_session",
			ChargeID:             "ch_the_other_payment",
			BalanceTransactionID: "txn_the_other_payment",
			Source:               "test:stale-unbound-view",
		},
	})
	if err == nil {
		t.Fatal("a settlement whose facts name a different session must not report success")
	}
	pe := billing.AsProtocolError(err)
	if pe == nil || pe.Code != billing.CodeVerificationFailed {
		t.Errorf("code = %v, want a verification refusal", err)
	}
	if pe != nil && pe.Rule != "B3-provenance" {
		t.Errorf("rule = %q, want B3-provenance", pe.Rule)
	}
	if pe != nil && !pe.Terminal {
		t.Error("two provider objects for one deposit says the same thing every time; it must be terminal")
	}

	// Nothing was written: not the session, and — the part the old code got wrong
	// — not the loser's charge or balance transaction into the winner's gaps.
	after := h.deposit(t, res.DepositID)
	if after.ProviderSessionID != winner.ProviderSessionID {
		t.Errorf("the bound session changed to %q", after.ProviderSessionID)
	}
	if after.ProviderChargeID != "" || after.ProviderSettlementID != "" {
		t.Errorf("the refused settlement filled provenance gaps: charge %q, balance txn %q",
			after.ProviderChargeID, after.ProviderSettlementID)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestConcurrentCandidateRecoveriesAcceptExactlyOne is the race itself, against a
// real database.
//
// Two operators, two different PAID sessions, both carrying this deposit's
// product binding — which is what makes them both pass every check above the
// store. Exactly one may win, the other must get the provenance refusal, and the
// wallet must end up with one credit.
//
// It cannot be written single-threaded: the losing view has to be taken before
// the winning write commits, and that is a property of the interleaving rather
// than of any argument a test can pass in.
// TestConcurrentCandidateIntentsBindExactlyOne is the intent path's twin of the
// session race below: two VERIFIED, unpaid candidate intents for one parked
// Elements deposit — a retried reconcile, two operators — and exactly one binds.
// The loser must be REFUSED and told it may be looking at a second payment;
// AdvanceDeposit keeps whichever intent bound first, so a silent "bound" for the
// loser would leave a real payment on the discarded intent credited to no one.
func TestConcurrentCandidateIntentsBindExactlyOne(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xC003)
	dep, lost := parkedIntentlessDeposit(t, h, subject, "op-race-intent")

	tag := h.binder(t).Sign(billing.BindingOf(dep))
	second := h.stripe.plantUnpaidIntent(map[string]string{
		"tokamak_deposit_id":         dep.DepositID,
		"tokamak_billing_subject_id": subject,
		billing.BindingMetadataKey:   tag,
	}, dep.Quote.GrossMinor, "USD")

	type outcome struct {
		intent string
		err    error
	}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, intent := range []string{lost, second} {
		wg.Add(1)
		go func(i int, intent string) {
			defer wg.Done()
			<-start
			_, err := h.svc.ReconcileNow(context.Background(), dep.DepositID, billing.ReconcileCandidate{PaymentIntentID: intent})
			results[i] = outcome{intent: intent, err: err}
		}(i, intent)
	}
	close(start)
	wg.Wait()

	var won, lostRace []outcome
	for _, r := range results {
		if r.err == nil {
			won = append(won, r)
		} else {
			lostRace = append(lostRace, r)
		}
	}
	if len(won) != 1 {
		t.Fatalf("%d of 2 concurrent candidate intents bound, want exactly 1 (errors: %v)", len(won), lostRace)
	}
	loser := lostRace[0]
	pe := billing.AsProtocolError(loser.err)
	if pe == nil || pe.Code != billing.CodeVerificationFailed || pe.Rule != "B3-provenance" {
		t.Errorf("the losing bind got %v, want a B3-provenance verification refusal", loser.err)
	}
	if pe != nil && (!strings.Contains(pe.Message, "two payments") || !strings.Contains(pe.Message, loser.intent)) {
		t.Errorf("the refusal should name the loser's intent and what it might mean, got: %q", pe.Message)
	}
	after := h.deposit(t, dep.DepositID)
	if after.ProviderPaymentID != won[0].intent {
		t.Fatalf("the deposit is bound to %q, want the winner %q", after.ProviderPaymentID, won[0].intent)
	}
	if after.Parked() {
		t.Fatal("the winner's bind clears the park")
	}
	// A retry of the LOSER keeps refusing — the row still names the winner.
	if _, err := h.svc.ReconcileNow(context.Background(), dep.DepositID, billing.ReconcileCandidate{PaymentIntentID: loser.intent}); err == nil {
		t.Fatal("re-offering the losing intent must still be refused")
	}
	h.assertInvariants(t)
}

// parkedIntentlessDeposit is an Elements deposit whose intent create lost its
// response: the intent exists at the provider under the persisted key, the row
// records none, and the sweep parks it (the provider fake documents a window, so
// this stands in for the provider whose window does not; the operator path is
// the same).
func parkedIntentlessDeposit(t *testing.T, h *harness, subject, key string) (billing.Deposit, string) {
	t.Helper()
	h.stripe.setDropNextIntentResponse()
	if _, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: key, Amount: "25.00", Currency: "USD", Mode: "elements",
		PrincipalEmail: "dev@example.test",
	}); err == nil {
		t.Fatal("the create was supposed to lose its response")
	}
	deps, err := h.store.ListNonterminalDeposits(context.Background(),
		billing.DepositSweepQuery{Limit: 50, Now: h.now, IncludeParked: true})
	if err != nil {
		t.Fatal(err)
	}
	var dep billing.Deposit
	for _, d := range deps {
		if d.SubjectID == subject && d.Kind == billing.DepositKindElements && d.ProviderPaymentID == "" {
			dep = d
		}
	}
	if dep.DepositID == "" {
		t.Fatal("no intent-less Elements deposit exists for the subject")
	}
	lost := h.stripe.intentForIdempotencyKey(t, billing.PaymentIntentIdempotencyKey(dep.DepositID))
	return dep, lost
}

func TestConcurrentCandidateRecoveriesAcceptExactlyOne(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xC002)
	dep, lost := parkedSessionlessDeposit(t, h, subject, "op-race-candidate")

	// Both sessions are real, paid, for the right amount, and carry the deposit's
	// binding — the first because we created it, the second because an operator can
	// find any object in the account and a copied tag verifies.
	h.stripe.pay(lost)
	tag := h.binder(t).Sign(billing.BindingOf(dep))
	second := h.stripe.plantPaidSession(map[string]string{
		"tokamak_deposit_id":         dep.DepositID,
		"tokamak_billing_subject_id": subject,
		billing.BindingMetadataKey:   tag,
	}, dep.Quote.GrossMinor, "USD")

	type outcome struct {
		session string
		err     error
	}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, session := range []string{lost, second} {
		wg.Add(1)
		go func(i int, session string) {
			defer wg.Done()
			<-start // release both at once, so the pre-bind views overlap
			_, err := h.svc.ReconcileNow(context.Background(), dep.DepositID, billing.ReconcileCandidate{SessionID: session})
			results[i] = outcome{session: session, err: err}
		}(i, session)
	}
	close(start)
	wg.Wait()

	var won, lostRace []outcome
	for _, r := range results {
		if r.err == nil {
			won = append(won, r)
			continue
		}
		lostRace = append(lostRace, r)
	}
	if len(won) != 1 {
		t.Fatalf("%d of 2 concurrent recoveries succeeded, want exactly 1 (errors: %v)",
			len(won), lostRace)
	}

	// The loser is REFUSED, and refused for the right reason. A silent success is
	// the defect; so is any refusal that does not name the conflict, because an
	// operator who is told "already credited" will close the second payment.
	loser := lostRace[0]
	pe := billing.AsProtocolError(loser.err)
	if pe == nil || pe.Code != billing.CodeVerificationFailed || pe.Rule != "B3-provenance" {
		t.Errorf("the losing recovery got %v, want a B3-provenance verification refusal", loser.err)
	}
	if pe != nil && !strings.Contains(pe.Message, "two payments") {
		t.Errorf("the refusal should tell the operator what it might mean, got: %q", pe.Message)
	}

	// One credit, one lot, one balance — and the deposit is bound to the WINNER's
	// session, never the loser's.
	h.assertCreditedOnce(t, subject, dep.DepositID, "25.00")
	final := h.deposit(t, dep.DepositID)
	if final.ProviderSessionID != won[0].session {
		t.Errorf("bound session = %q, want the winner's %q",
			final.ProviderSessionID, won[0].session)
	}
	if final.ProviderSessionID == loser.session {
		t.Error("the losing session was bound")
	}
	if final.Parked() {
		t.Error("the winning recovery must clear the park")
	}
	h.assertInvariants(t)
}

// TestConcurrentDuplicateSettlementsOfOneSessionStillConverge is the control.
//
// The fix must refuse two DIFFERENT objects without breaking the ordinary case it
// resembles: the same payment arriving twice at once, which is what redelivery
// plus a sweep does constantly. Both callers here name the same session, so both
// must succeed and exactly one effect must exist.
func TestConcurrentDuplicateSettlementsOfOneSessionStillConverge(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xC003)
	res := h.create(t, subject, "op-race-same", "25.00")
	sess := h.stripe.pay(res.SessionID)
	dep := h.deposit(t, res.DepositID)

	facts := billing.ProviderPaymentFacts{
		Paid:              true,
		DepositID:         res.DepositID,
		SubjectID:         subject,
		AmountTotalMinor:  dep.Quote.GrossMinor,
		Currency:          "USD",
		CheckoutSessionID: sess.ID,
		Source:            "test:concurrent-same-session",
	}
	errs := make([]error, 4)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := h.store.SettleDeposit(context.Background(), billing.SettleDepositCommand{
				DepositID: res.DepositID, Verified: facts,
			})
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("settlement %d of the SAME session failed: %v", i, err)
		}
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}
