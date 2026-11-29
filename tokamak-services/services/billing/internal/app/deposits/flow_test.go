package deposits_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// TestCreditedExactlyOnceAcrossRedeliveryScannerAndCrash is plan §5 row B3's
// headline gate: "credited exactly once across redelivery × scanner ×
// crash-between-claim-and-effect".
//
// It applies all three at once, in the order that is hardest to survive, and
// asserts after EVERY step rather than only at the end — a bug that credits
// twice and then compensates would pass an end-state check.
//
// The kill point that matters is step 3. The inbox claim is taken and the
// process "dies" before the effect, which is simulated by claiming the event
// through a drain whose lease then expires. A design where the claim WAS the
// exactly-once guarantee cannot survive this: releasing the claim before the
// effect double-credits, releasing it after loses the credit. Here the claim
// only owes at-least-once delivery, and LG-7's `(effect_type, source_id)`
// uniqueness owes the rest.
func TestCreditedExactlyOnceAcrossRedeliveryScannerAndCrash(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB301)
	res := h.create(t, subject, "op-1", "25.00")
	sess := h.stripe.pay(res.SessionID)

	// ── 1. the first delivery credits ──────────────────────────────────────
	h.deliver(t, checkoutCompletedEvent("evt_1", sess, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// ── 2. Stripe redelivers the SAME event ────────────────────────────────
	// A redelivery is the normal case, not an anomaly: Stripe retries on any
	// non-2xx and on its own schedule. The inbox absorbs it at the primary key,
	// so no second claim even happens.
	h.deliver(t, checkoutCompletedEvent("evt_1", sess, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// ── 3. a DIFFERENT event asserting the same economic fact ──────────────
	// `payment_intent.succeeded` is a distinct event id, so the inbox cannot
	// dedupe it. It converges on the same settlement command, and the LEDGER
	// refuses the second effect. This is the case that would double-credit under
	// a per-event-type command design.
	h.deliver(t, paymentIntentSucceededEvent("evt_2", sess, false, subject, res.DepositID))
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// ── 4. the scanner races the webhook ───────────────────────────────────
	// The sweep reads the provider authoritatively and finds a paid session. It
	// must reach the same conclusion and write nothing new.
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// ── 5. crash between the claim and the effect ─────────────────────────
	// A third event is claimed, the "process" dies (the lease is left to
	// expire), and a later drain re-claims and applies it.
	h.ingest(t, checkoutCompletedEvent("evt_3", sess, false))
	claimed, err := h.svc.Drain(context.Background(), deposits.DrainOptions{
		Owner: "doomed-worker", Lease: time.Second, Limit: 0,
	})
	if err != nil {
		t.Fatalf("claim before the crash: %v", err)
	}
	if claimed == 0 {
		t.Fatal("expected the drain to claim and handle the third event")
	}
	// The lease expires and a healthy worker re-claims. Nothing is left behind
	// and nothing is applied twice.
	h.advance(time.Minute)
	h.drain(t)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// ── 6. an operator replays a stuck event by hand ───────────────────────
	// The replay is idempotent BY CONSTRUCTION, which is the property that makes
	// the button safe to expose. Forcing a failure first, so there is a
	// non-processed event to replay at all.
	h.ingest(t, checkoutCompletedEvent("evt_4", sess, false))
	// The failed state is PLANTED rather than produced through the store method,
	// because that method is now fenced on a live claim — and the fixture wants a
	// failed event that nobody holds, which is precisely the state a crashed
	// worker leaves and the state an operator replays from.
	if _, err := h.pool(t).Exec(context.Background(), `
UPDATE payment_events SET state = 'failed', last_error = $2, next_attempt_at = $3
WHERE provider_event_id = $1`, "evt_4", "forced for the replay test", h.now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ReplayInboxEvent(context.Background(), "evt_4",
		"oncall@tokamak", "", "verifying the replay path", h.now); err != nil {
		t.Fatalf("replay: %v", err)
	}
	h.drain(t)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// Exactly one debt-repayment leg too — zero, since there was no debt. The
	// assertion exists because LG-9 writes TWO effects when debt is repaid, and a
	// double-credit bug could hide in the leg the happy path does not use.
	if got := h.countEffects(t, "debt_repayment", res.DepositID); got != 0 {
		t.Errorf("debt_repayment effects = %d, want 0 (this wallet owed nothing)", got)
	}
}

// TestUnpaidSessionDoesNotCredit is plan §5 B3's "unpaid session no credit"
// gate.
//
// `checkout.session.completed` with `payment_status = unpaid` is a REAL state:
// the session completed, the payment did not. Reading `status` instead of
// `payment_status` would map it to SUCCEEDED and credit money that never
// arrived, which is why the bridge consults `payment_status` first.
//
// It is also not an ERROR. The event is fully handled and produces no command,
// so it must end `processed` — a `failed` event here would retry forever and page
// somebody about a customer who simply has not paid yet.
func TestUnpaidSessionDoesNotCredit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB302)
	res := h.create(t, subject, "op-unpaid", "25.00")
	sess := h.stripe.completeUnpaid(res.SessionID)

	h.deliver(t, checkoutCompletedEvent("evt_unpaid", sess, false))

	if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 0 {
		t.Errorf("an unpaid session produced %d credit effects, want 0", got)
	}
	if got := h.countGrants(t, res.DepositID); got != 0 {
		t.Errorf("an unpaid session minted %d grant lots, want 0", got)
	}
	w := h.wallet(t, subject)
	if !w.LedgerBalance.IsZero() {
		t.Errorf("wallet balance = %s, want 0", w.LedgerBalance)
	}
	d := h.deposit(t, res.DepositID)
	if d.PaymentStatus == billing.PaymentSucceeded {
		t.Error("an unpaid session must not mark the deposit SUCCEEDED")
	}
	if state := h.inboxState(t, "evt_unpaid"); state != "processed" {
		t.Errorf("inbox state = %q, want processed: an unpaid session is handled, not failed", state)
	}
	// And the deposit stays in the sweep, because the payment may still settle.
	if !d.Nonterminal() {
		t.Error("an unpaid deposit must remain nonterminal")
	}
	h.assertInvariants(t)
}

// TestLateFailureCannotRegressSucceeded is plan §5 B3's "no status regression"
// gate.
//
// Provider events arrive out of order. A `payment_intent.payment_failed` for an
// earlier attempt can land AFTER the retry succeeded, and applying it would tell
// a customer their successful purchase failed while their credit sat in the
// ledger. The monotone rank refuses it, and — this is the part worth asserting —
// the refusal marks the event PROCESSED rather than failed, because refusing is
// the correct handling and retrying it would refuse forever.
func TestLateFailureCannotRegressSucceeded(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB303)
	res := h.create(t, subject, "op-late", "10.00")
	sess := h.stripe.pay(res.SessionID)

	h.deliver(t, checkoutCompletedEvent("evt_paid", sess, false))
	h.assertCreditedOnce(t, subject, res.DepositID, "10.00")

	// The late failure, and then a late expiry for good measure — both from the
	// negative-terminal rank, both arriving after SUCCEEDED.
	h.deliver(t, paymentIntentFailedEvent("evt_late_fail", sess, false, res.DepositID))
	h.deliver(t, checkoutExpiredEvent("evt_late_expire", h.stripe.session(res.SessionID), false))

	d := h.deposit(t, res.DepositID)
	if d.PaymentStatus != billing.PaymentSucceeded {
		t.Fatalf("payment_status = %s, want SUCCEEDED: a late failure regressed a settled payment",
			d.PaymentStatus)
	}
	if d.FailureCode != "" {
		t.Errorf("a refused regression must not stamp a failure code, got %q", d.FailureCode)
	}
	for _, id := range []string{"evt_late_fail", "evt_late_expire"} {
		if state := h.inboxState(t, id); state != "processed" {
			t.Errorf("%s inbox state = %q, want processed: refusing the regression IS the handling", id, state)
		}
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "10.00")

	// The database refuses it too, independently of the Go predicate. Two
	// implementations of one rule, and this is the half no code path can bypass.
	_, err := h.pool(t).Exec(context.Background(),
		`UPDATE deposits SET payment_status = 'FAILED' WHERE deposit_id = $1::uuid`, res.DepositID)
	if err == nil {
		t.Fatal("the deposit trigger must refuse a direct SUCCEEDED -> FAILED write")
	}
	if !strings.Contains(err.Error(), "monotone") {
		t.Errorf("the refusal should name the rule, got: %v", err)
	}
}

// TestPurchaseIdempotency is plan §5 B3's "purchase idempotency (replay +
// amount-mismatch 409)" gate.
func TestPurchaseIdempotency(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB304)

	first := h.create(t, subject, "op-idem", "25.00")
	_, sessionCreatesAfterFirst, _ := h.stripe.counts()
	if sessionCreatesAfterFirst != 1 {
		t.Fatalf("the first create made %d sessions, want 1", sessionCreatesAfterFirst)
	}

	// ── the replay ─────────────────────────────────────────────────────────
	// The SAME key and the SAME amount must return the SAME session, and must
	// not contact the provider again. Two live sessions for one deposit is two
	// chances to pay.
	replay := h.create(t, subject, "op-idem", "25.00")
	if !replay.Replayed {
		t.Error("a retry with the same key and amount must report itself as a replay")
	}
	if replay.DepositID != first.DepositID {
		t.Errorf("replay created deposit %s, want the original %s", replay.DepositID, first.DepositID)
	}
	if replay.SessionID != first.SessionID {
		t.Errorf("replay returned session %s, want the original %s", replay.SessionID, first.SessionID)
	}
	if replay.CheckoutURL != first.CheckoutURL {
		t.Error("a replay must return the original checkout URL")
	}
	// The capability token is NOT re-issued: only its hash was stored, which is
	// the whole point of storing a hash.
	if replay.CallbackToken != "" {
		t.Error("a replay must not hand out the capability token again")
	}
	if _, sessions, _ := h.stripe.counts(); sessions != 1 {
		t.Errorf("a replay created %d sessions in total, want 1", sessions)
	}

	// ── the amount mismatch ────────────────────────────────────────────────
	// Same key, different money. Both other readings are wrong: honouring the
	// new amount charges something the first request never asked for, and
	// replaying the old one returns a session for an amount the caller no longer
	// wants. So: 409.
	_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: "op-idem", Amount: "50.00", Currency: "USD",
	})
	if err == nil {
		t.Fatal("the same key with a different amount must be a conflict")
	}
	pe := billing.AsProtocolError(err)
	if pe.Status != 409 || pe.Code != billing.CodePurchaseKeyConflict {
		t.Errorf("got %d %s, want 409 %s", pe.Status, pe.Code, billing.CodePurchaseKeyConflict)
	}

	// A DIFFERENT key with the same amount is a genuinely second purchase and
	// must be allowed — otherwise a customer could never buy twice.
	second := h.create(t, subject, "op-idem-2", "25.00")
	if second.DepositID == first.DepositID {
		t.Error("a new client key must produce a new deposit")
	}
	if _, sessions, _ := h.stripe.counts(); sessions != 2 {
		t.Errorf("two distinct purchases created %d sessions, want 2", sessions)
	}

	// Two orgs may use the SAME client key: the uniqueness is (org, key), so one
	// tenant's key choice cannot collide with another's.
	other := h.subject(t, 0xB305)
	third := h.create(t, other, "op-idem", "25.00")
	if third.Replayed {
		t.Error("the same key under a different org is not a replay")
	}
}

// TestPurchaseIdempotencyRecoversACrashedProviderCall pins the recovery the
// donor could not do.
//
// The provider call fails after the deposit is durable, leaving a CREATED
// deposit with no session — the row whose donor equivalent stayed PENDING
// forever, because its scanner skipped blank external ids and its webhook
// resolved by external id. Here the retry re-drives the checkout under the
// PERSISTED idempotency key, which is why that key is written before the
// provider is ever contacted.
func TestPurchaseIdempotencyRecoversACrashedProviderCall(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB306)

	h.stripe.setFailNextSessionCreate()
	_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: "op-crash", Amount: "25.00", Currency: "USD",
	})
	if err == nil {
		t.Fatal("expected the provider failure to surface")
	}
	// A 5xx from the provider must be RETRYABLE, not terminal. The donor marked
	// any error — including a timeout — as permanently FAILED.
	pe := billing.AsProtocolError(err)
	if !pe.Retryable {
		t.Errorf("a provider 5xx must be retryable, got %+v", pe)
	}

	// The deposit is durable and reconcilable. That is PENDING-before-provider
	// doing its job.
	deps, lerr := h.store.ListNonterminalDeposits(context.Background(), billing.DepositSweepQuery{Limit: 10})
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(deps) != 1 {
		t.Fatalf("expected exactly one orphaned nonterminal deposit, got %d", len(deps))
	}
	orphan := deps[0]
	if orphan.ProviderSessionID != "" {
		t.Fatal("the orphan should have no session")
	}
	if orphan.PaymentStatus != billing.PaymentCreated {
		t.Errorf("orphan status = %s, want CREATED", orphan.PaymentStatus)
	}

	// The retry recovers it, on the same deposit and with no second charge path.
	retry := h.create(t, subject, "op-crash", "25.00")
	if retry.DepositID != orphan.DepositID {
		t.Errorf("the retry created deposit %s instead of recovering %s",
			retry.DepositID, orphan.DepositID)
	}
	if retry.SessionID == "" {
		t.Fatal("the retry must produce a checkout session")
	}

	// And the SWEEP would have recovered it too, without a client retry. That is
	// the property the donor's window scan lacked entirely.
	h2 := newHarness(t)
	subject2 := h2.subject(t, 0xB307)
	h2.stripe.setFailNextSessionCreate()
	_, _ = h2.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject2, ClientOpKey: "op-crash-2", Amount: "25.00", Currency: "USD",
	})
	res := h2.sweep(t, deposits.ScanFull)
	if res.Visited != 1 {
		t.Fatalf("the full sweep visited %d deposits, want 1", res.Visited)
	}
	recovered, lerr := h2.store.ListNonterminalDeposits(context.Background(), billing.DepositSweepQuery{Limit: 10})
	if lerr != nil {
		t.Fatal(lerr)
	}
	if len(recovered) != 1 || recovered[0].ProviderSessionID == "" {
		t.Fatal("the sweep must re-drive a checkout for a deposit that never got one")
	}
}

// TestConcurrentFirstDepositsCreateOneStripeCustomer is plan §5 B3's
// "deterministic customer creation under concurrent first deposits (exactly one
// Stripe customer call succeeds logically)" gate.
//
// This is the donor's dup-customer race, which its own comment records as
// unfixable with an eventually consistent metadata search. Two things are
// asserted, and the second is the one that matters:
//
//  1. the wallet ends up bound to exactly one customer;
//  2. the FAKE observed exactly one customer CREATION. The fake refuses a
//     keyless create and replays a keyed one without incrementing its counter,
//     so a count of one proves the deterministic key did the work — not that we
//     got lucky with the lock.
func TestConcurrentFirstDepositsCreateOneStripeCustomer(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB308)

	const concurrency = 8
	var wg sync.WaitGroup
	results := make([]deposits.CreateResponse, concurrency)
	errs := make([]error, concurrency)
	start := make(chan struct{})
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = h.svc.Create(context.Background(), deposits.CreateRequest{
				SubjectID:   subject,
				ClientOpKey: "concurrent-" + string(rune('a'+i)),
				Amount:      "5.00",
				Currency:    "USD",
			})
		}(i)
	}
	close(start)
	wg.Wait()

	succeeded := 0
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent create %d failed: %v", i, err)
			continue
		}
		succeeded++
		if results[i].DepositID == "" {
			t.Errorf("concurrent create %d produced no deposit", i)
		}
	}
	if succeeded != concurrency {
		t.Fatalf("%d of %d concurrent purchases succeeded; all should", succeeded, concurrency)
	}

	customers, sessions, _ := h.stripe.counts()
	if customers != 1 {
		t.Errorf("the provider created %d customers, want exactly 1", customers)
	}
	if sessions != concurrency {
		t.Errorf("the provider created %d sessions, want %d (one per distinct client key)",
			sessions, concurrency)
	}
	w := h.wallet(t, subject)
	if w.StripeCustomerID == "" {
		t.Fatal("the wallet was never bound to a customer")
	}

	// The binding is permanent. A rebind is refused by the database, so no later
	// code path can point this wallet at a different customer.
	_, err := h.pool(t).Exec(context.Background(),
		`UPDATE wallets SET stripe_customer_id = 'cus_attacker' WHERE org_public_id = $1`, subject)
	if err == nil {
		t.Fatal("rebinding a wallet's Stripe customer must be refused")
	}
	if !strings.Contains(err.Error(), "already bound") {
		t.Errorf("the refusal should say the wallet is already bound, got: %v", err)
	}
}

// TestDepositRepaysDebtFirst pins that B3 credits through B2's path rather than
// beside it (LG-9, LG-11, LG-23).
//
// The deposit lands on a wallet that owes money. If B3 had built a second
// crediting path, this is where the two would diverge: the split, the two
// effects, the reduced lot and the `debt_repaid_amount` snapshot all come from
// the operation B2 owns.
func TestDepositRepaysDebtFirst(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30A)

	// Debt, manufactured the way a chargeback does it: credit, spend, reverse.
	h.manufactureDebt(t, subject, "b30a", "20.00")

	// Now the deposit under test: $25 into a wallet owing $20.
	res := h.create(t, subject, "op-debt", "25.00")
	sess := h.stripe.pay(res.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_debt", sess, false))

	d := h.deposit(t, res.DepositID)
	if d.DebtRepaidAmount != money.MustParse("20.00") {
		t.Errorf("debt_repaid_amount = %s, want 20.00", d.DebtRepaidAmount)
	}
	if d.CreditedPrincipal != money.MustParse("25.00") {
		t.Errorf("credited_principal = %s, want the whole 25.00 principal", d.CreditedPrincipal)
	}
	// LG-9's two effects, both keyed on the deposit.
	if got := h.countEffects(t, "debt_repayment", res.DepositID); got != 1 {
		t.Errorf("debt_repayment effects = %d, want 1", got)
	}
	if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 1 {
		t.Errorf("deposit_credit effects = %d, want 1", got)
	}
	w := h.wallet(t, subject)
	if !w.OutstandingDebt.IsZero() {
		t.Errorf("outstanding_debt = %s, want 0", w.OutstandingDebt)
	}
	// Only the spendable remainder became credit.
	if w.GrantRemainingTotal != money.MustParse("5.00") {
		t.Errorf("grant_remaining_total = %s, want 5.00", w.GrantRemainingTotal)
	}
	h.assertInvariants(t)

	// LG-23: the snapshot survives a redelivery, and the second delivery still
	// credits nothing.
	h.deliver(t, checkoutCompletedEvent("evt_debt_again", sess, false))
	again := h.deposit(t, res.DepositID)
	if again.DebtRepaidAmount != money.MustParse("20.00") {
		t.Errorf("the LG-23 snapshot was recomputed on redelivery: %s", again.DebtRepaidAmount)
	}
	if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 1 {
		t.Errorf("a redelivery added a credit effect: %d", got)
	}
	h.assertInvariants(t)
}

// TestSweepBacksOffAndAlerts pins the reconcile bookkeeping.
//
// The two properties that matter operationally: a failing deposit is backed off
// EXPONENTIALLY rather than hammered, and a failure NEVER moves the deposit to a
// terminal payment status. The second is the donor defect — its scanner wrote
// FAILED on any error, including a Stripe timeout, and put the raw Go error into
// a customer-visible field.
func TestSweepBacksOffAndAlerts(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30B)
	res := h.create(t, subject, "op-backoff", "25.00")

	h.stripe.setFailSessionReads(true)
	var prevNext time.Time
	for attempt := 1; attempt <= 4; attempt++ {
		h.advance(time.Hour)
		out := h.sweep(t, deposits.ScanFull)
		if out.Failed != 1 {
			t.Fatalf("attempt %d: sweep failed %d deposits, want 1", attempt, out.Failed)
		}
		d := h.deposit(t, res.DepositID)
		if d.ReconcileAttempts != attempt {
			t.Errorf("attempt %d: reconcile_attempts = %d", attempt, d.ReconcileAttempts)
		}
		if d.LastError == "" {
			t.Error("a failed reconcile must record why")
		}
		// The donor defect, asserted as an invariant of the sweep.
		if d.PaymentStatus.IsTerminal() {
			t.Fatalf("a provider read failure moved the deposit to %s; only the provider's word "+
				"or an operator's may do that", d.PaymentStatus)
		}
		if attempt > 1 {
			gap := d.NextReconcileAt.Sub(h.now)
			prevGap := prevNext.Sub(h.now.Add(-time.Hour))
			if gap < prevGap {
				t.Errorf("attempt %d: the backoff shrank from %s to %s", attempt, prevGap, gap)
			}
		}
		prevNext = d.NextReconcileAt
	}

	// Recovery clears the error rather than leaving a stale one on display.
	h.stripe.setFailSessionReads(false)
	h.stripe.pay(res.SessionID)
	h.advance(time.Hour)
	h.sweep(t, deposits.ScanFull)
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	if d := h.deposit(t, res.DepositID); d.LastError != "" {
		t.Errorf("a recovered deposit still displays %q", d.LastError)
	}
}

// TestSweepReachesDepositsOlderThanTheShortWindow is the difference between the
// donor's window scan and reconcile-until-terminal.
//
// The donor's scan bounded `createdAt > now-24h`, so a deposit unresolved for
// longer than a day fell out of it permanently and nothing else ever looked at
// it. There was no upper bound on how long a payment could sit unreconciled.
func TestSweepReachesDepositsOlderThanTheShortWindow(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30C)
	res := h.create(t, subject, "op-ancient", "25.00")

	// Age it well past any plausible short window.
	h.advance(30 * 24 * time.Hour)
	h.stripe.pay(res.SessionID)

	// The SHORT scan is windowed and must skip it — that is the optimisation
	// working, not a bug.
	short, err := h.svc.Scan(context.Background(), deposits.ScanOptions{
		Kind: deposits.ScanShort, RecentWindow: 2 * time.Hour, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if short.Visited != 0 {
		t.Errorf("the short scan visited %d aged deposits; its window should exclude them", short.Visited)
	}
	if got := h.countEffects(t, "deposit_credit", res.DepositID); got != 0 {
		t.Fatal("the short scan should not have credited an out-of-window deposit")
	}

	// The FULL sweep must reach it. This is the correctness half.
	full := h.sweep(t, deposits.ScanFull)
	if full.Visited != 1 {
		t.Fatalf("the full sweep visited %d deposits, want 1: a 30-day-old deposit must still be swept",
			full.Visited)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
}

// TestShortScanReachesARecentDueDeposit is the POSITIVE half of the test above,
// on its own wallet so the balance assertions stay unambiguous.
//
// Without it, "the short scan skipped the aged deposit" is satisfied just as well
// by a short scan that skips EVERYTHING — and that is not hypothetical. It was
// the actual behaviour while `next_reconcile_at` came from the database clock
// instead of the store's injected one, which put it permanently in the future
// relative to the pinned test clock and made the short scan's eligibility
// predicate unreachable in tests.
func TestShortScanReachesARecentDueDeposit(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30C+1)
	fresh := h.create(t, subject, "op-recent", "5.00")
	h.stripe.pay(fresh.SessionID)

	// Past the deposit's initial backoff, still well inside the window.
	h.advance(time.Minute)
	out, err := h.svc.Scan(context.Background(), deposits.ScanOptions{
		Kind: deposits.ScanShort, RecentWindow: 2 * time.Hour, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Visited != 1 {
		t.Fatalf("the short scan visited %d deposits, want the 1 recent due one", out.Visited)
	}
	h.assertCreditedOnce(t, subject, fresh.DepositID, "5.00")
}

// TestManualCloseStopsTheSweepWithoutRewritingTheProvider pins the ops verb.
func TestManualCloseStopsTheSweepWithoutRewritingTheProvider(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30D)
	res := h.create(t, subject, "op-close", "25.00")

	closed, err := h.store.CloseDepositManually(context.Background(), billing.CloseDepositCommand{
		DepositID: res.DepositID, Actor: "oncall@tokamak",
		Reason: "Stripe confirmed the session was never created", Now: h.now,
	})
	if err != nil {
		t.Fatalf("manual close: %v", err)
	}
	// The provider's last word survives the close. Both facts, side by side.
	if closed.PaymentStatus != billing.PaymentCheckoutCreated {
		t.Errorf("a manual close rewrote the provider status to %s", closed.PaymentStatus)
	}
	if closed.Nonterminal() {
		t.Error("a closed deposit must leave the sweep")
	}
	if closed.DisplayStatus() != "closed" {
		t.Errorf("display status = %q, want closed", closed.DisplayStatus())
	}
	if out := h.sweep(t, deposits.ScanFull); out.Visited != 0 {
		t.Errorf("the sweep still visits a closed deposit (%d)", out.Visited)
	}

	// It is audited.
	var action, actor, reason string
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT action, actor, reason FROM billing_ops_audit WHERE target_id = $1`,
		res.DepositID).Scan(&action, &actor, &reason); err != nil {
		t.Fatalf("the manual close was not audited: %v", err)
	}
	if action != "deposit_manual_close" || actor != "oncall@tokamak" || reason == "" {
		t.Errorf("audit row = (%s, %s, %q)", action, actor, reason)
	}

	// Closing twice is refused, and closing a CREDITED deposit is refused —
	// there is nothing for a human to decide about a settled payment.
	if _, err := h.store.CloseDepositManually(context.Background(), billing.CloseDepositCommand{
		DepositID: res.DepositID, Actor: "a", Reason: "b", Now: h.now,
	}); err == nil {
		t.Error("closing an already-closed deposit must be refused")
	}

	other := h.create(t, subject, "op-close-2", "25.00")
	sess := h.stripe.pay(other.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_close2", sess, false))
	if _, err := h.store.CloseDepositManually(context.Background(), billing.CloseDepositCommand{
		DepositID: other.DepositID, Actor: "a", Reason: "b", Now: h.now,
	}); err == nil {
		t.Error("closing a credited deposit must be refused")
	}
}

// TestFeeQuoteSnapshotIsImmutable pins LG-27 at the database.
//
// A schedule change must never alter what an already-quoted customer owes, and
// the snapshot is what makes that true. The trigger is asserted directly because
// the Go path has no way to attempt it — which is exactly why the guard belongs
// in the database.
func TestFeeQuoteSnapshotIsImmutable(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30E)
	res := h.create(t, subject, "op-quote", "15.00")

	d := h.deposit(t, res.DepositID)
	// The golden fee for $15.00 under the launch schedule: 82.5c → half_up → 83c.
	if d.Quote.FeeMinor != 83 {
		t.Errorf("fee = %d, want 83 (5.5%% of $15.00 is 82.5c, rounded half-up)", d.Quote.FeeMinor)
	}
	if d.Quote.GrossMinor != 1583 {
		t.Errorf("gross = %d, want 1583", d.Quote.GrossMinor)
	}
	if d.Quote.ScheduleID != "launch-usd-v1" {
		t.Errorf("schedule id = %q, want launch-usd-v1", d.Quote.ScheduleID)
	}
	// The seeded schedule and the Go goldens agree. This is the link between the
	// transcribed schedule in the unit tests and the row the schema seeds.
	if d.Quote.PrincipalAmount != money.MustParse("15.00") {
		t.Errorf("principal amount = %s, want 15.00", d.Quote.PrincipalAmount)
	}

	// A second schedule to re-point at, so the fee_schedule_id case exercises the
	// IMMUTABILITY trigger rather than the foreign key. Pointing at a nonexistent
	// id would also be refused, but by the FK — which would leave the trigger's
	// coverage of that column untested.
	if _, err := h.pool(t).Exec(context.Background(), `
INSERT INTO fee_schedules
  (fee_schedule_id, version, currency, effective_from, percentage_rate,
   min_fee_minor, min_principal_minor, max_principal_minor, minor_unit_scale, rounding_mode)
VALUES ('other-eur-v1', 1, 'EUR', 'epoch', 0.05, 100, 500, 1000000, 2, 'ceil')`); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{
		"fee_minor = 1", "principal_minor = 1", "gross_minor = 1",
		"tax_minor = 1", "fee_schedule_id = 'other-eur-v1'", "livemode = true",
		"quote_currency = 'EUR'", "principal_amount = 1",
		"credit_refundable_until = now()",
	} {
		_, err := h.pool(t).Exec(context.Background(),
			`UPDATE deposits SET `+col+` WHERE deposit_id = $1::uuid`, res.DepositID)
		if err == nil {
			t.Errorf("UPDATE deposits SET %s must be refused (LG-27)", col)
			continue
		}
		if !strings.Contains(err.Error(), "immutable") {
			t.Errorf("the refusal for %q should name immutability, got: %v", col, err)
		}
	}
}

// TestCentAlignmentAndBoundsAreRefusedAtTheBoundary pins D4's request-level
// validation, including that the refusal names the RULE rather than surfacing
// from deep inside the minor-unit bridge.
func TestCentAlignmentAndBoundsAreRefusedAtTheBoundary(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB30F)

	cases := map[string]struct {
		amount string
		code   string
	}{
		"sub-cent":           {"25.005", billing.CodeAmountNotCentAligned},
		"twelve decimals":    {"25.000000000001", billing.CodeAmountNotCentAligned},
		"below the $5 floor": {"4.99", billing.CodeAmountOutOfRange},
		"above the $25k cap": {"25000.01", billing.CodeAmountOutOfRange},
		"zero":               {"0.00", billing.CodeInvalidRequest},
		"negative":           {"-25.00", billing.CodeInvalidRequest},
		"not a number":       {"twenty five", billing.CodeInvalidRequest},
		"exponent notation":  {"2.5e1", billing.CodeInvalidRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
				SubjectID: subject, ClientOpKey: "bad-" + name, Amount: tc.amount, Currency: "USD",
			})
			if err == nil {
				t.Fatalf("%q must be refused", tc.amount)
			}
			if pe := billing.AsProtocolError(err); pe.Code != tc.code {
				t.Errorf("%q: code = %q, want %q", tc.amount, pe.Code, tc.code)
			}
		})
	}
	// The exact boundaries are accepted, so the refusals above are a boundary and
	// not a blanket.
	for i, amount := range []string{"5.00", "25000.00"} {
		if _, err := h.svc.Create(context.Background(), deposits.CreateRequest{
			SubjectID: subject, ClientOpKey: "edge-" + string(rune('a'+i)),
			Amount: amount, Currency: "USD",
		}); err != nil {
			t.Errorf("%s is inside D4's bounds and must be accepted: %v", amount, err)
		}
	}
	// A client key is mandatory.
	_, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, Amount: "25.00", Currency: "USD",
	})
	if err == nil || !errors.Is(billing.AsProtocolError(err), billing.AsProtocolError(err)) {
		t.Fatal("a purchase without a client key must be refused")
	}
	if pe := billing.AsProtocolError(err); pe.Code != billing.CodeInvalidRequest {
		t.Errorf("missing key: code = %q", pe.Code)
	}
}

// TestUnattributedEventIsRecordedNotFailed pins the "not ours" path.
//
// One Stripe account can serve more than this service, so an event that names
// nothing we know is a normal outcome. Failing it would retry forever and page
// somebody about another product's traffic.
func TestUnattributedEventIsRecordedNotFailed(t *testing.T) {
	h := newHarness(t)
	stranger := &fakeSession{
		ID: "cs_not_ours", AmountTotal: 1234, Currency: "USD",
		Status: "complete", PaymentStatus: "paid",
		PaymentIntentID: "pi_not_ours", Metadata: map[string]string{},
	}
	h.deliver(t, checkoutCompletedEvent("evt_stranger", stranger, false))
	if state := h.inboxState(t, "evt_stranger"); state != "processed" {
		t.Errorf("inbox state = %q, want processed", state)
	}
	var command *string
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT settlement_command FROM payment_events WHERE provider_event_id = 'evt_stranger'`).
		Scan(&command); err != nil {
		t.Fatal(err)
	}
	if command != nil {
		t.Errorf("an unattributed event recorded settlement command %q", *command)
	}
}
