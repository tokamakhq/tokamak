package deposits_test

import (
	"context"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// TestConcurrentSettlementCreditsOnce is the exactly-once property under real
// contention, rather than in the sequenced order the gate test uses.
//
// Eight goroutines run the settlement command against ONE paid deposit
// simultaneously. Every one of them passes verification — they all see the same
// paid session — so nothing but the ledger's uniqueness stops eight credits.
// That is the point: the assertion is that the guarantee lives in the
// constraint, not in the ordering a test happened to produce.
//
// Exactly one call must report Applied; the rest must succeed as replays. A
// failure here is either a double credit or a lost one, and the four witnesses
// in assertCreditedOnce distinguish them.
func TestConcurrentSettlementCreditsOnce(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB401)
	res := h.create(t, subject, "op-race", "25.00")
	sess := h.stripe.pay(res.SessionID)
	d := h.deposit(t, res.DepositID)

	facts := billing.ProviderPaymentFacts{
		Provider:             billing.ProviderStripe,
		Paid:                 true,
		DepositID:            res.DepositID,
		SubjectID:            subject,
		AmountTotalMinor:     d.Quote.GrossMinor,
		Currency:             "USD",
		Livemode:             false,
		CheckoutSessionID:    sess.ID,
		PaymentIntentID:      sess.PaymentIntentID,
		ChargeID:             sess.ChargeID,
		BalanceTransactionID: sess.BalanceTxnID,
		Source:               "race-test",
	}

	const concurrency = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		applied int
		failed  []error
	)
	start := make(chan struct{})
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := h.svc.Credit(context.Background(), facts)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed = append(failed, err)
				return
			}
			if out.Applied {
				applied++
			}
		}()
	}
	close(start)
	wg.Wait()

	for _, err := range failed {
		t.Errorf("a concurrent settlement failed outright: %v", err)
	}
	if applied != 1 {
		t.Errorf("%d of %d concurrent settlements reported Applied, want exactly 1",
			applied, concurrency)
	}
	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")

	// The balance-transaction id — which only exists once the charge settles —
	// made it onto the row, so the late-arriving-id path in SettleDeposit is
	// exercised rather than merely present.
	if got := h.deposit(t, res.DepositID); got.ProviderSettlementID != sess.BalanceTxnID {
		t.Errorf("balance transaction id = %q, want %q", got.ProviderSettlementID, sess.BalanceTxnID)
	}
}

// TestConcurrentInboxDrainsCreditOnce is the same property one layer up: many
// WORKERS, not many calls.
//
// Four drains race over a backlog of events that all mean "this deposit is
// paid". `SKIP LOCKED` means they take disjoint batches, so the interesting case
// is not two workers on one event — it is four workers on four DIFFERENT events
// that converge on one settlement command.
func TestConcurrentInboxDrainsCreditOnce(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB402)
	res := h.create(t, subject, "op-drainrace", "25.00")
	sess := h.stripe.pay(res.SessionID)

	// Four distinct event ids, four distinct notifications of one economic fact.
	h.ingest(t, checkoutCompletedEvent("evt_r1", sess, false))
	h.ingest(t, paymentIntentSucceededEvent("evt_r2", sess, false, subject, res.DepositID))
	h.ingest(t, checkoutCompletedEvent("evt_r3", sess, false))
	h.ingest(t, paymentIntentSucceededEvent("evt_r4", sess, false, subject, res.DepositID))

	var wg sync.WaitGroup
	errs := make([]error, 4)
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = h.svc.Drain(context.Background(), deposits.DrainOptions{
				Owner: "worker-" + string(rune('a'+i)), Lease: time.Minute, Limit: 10,
			})
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("drain %d failed: %v", i, err)
		}
	}

	h.assertCreditedOnce(t, subject, res.DepositID, "25.00")
	for _, id := range []string{"evt_r1", "evt_r2", "evt_r3", "evt_r4"} {
		if state := h.inboxState(t, id); state != "processed" {
			t.Errorf("%s = %q, want processed", id, state)
		}
	}
}

// TestSQLAndGoAgreeOnTheMonotoneRule pins the two implementations of one
// ordering against each other.
//
// The Go predicate names the rule when it refuses; the SQL trigger is the one no
// code path can bypass. Keeping both is deliberate (ADR-0003 makes the same bet
// about the ledger identity), and the cost of two implementations is exactly
// this test: every ordered pair is attempted against a real row, and the
// database's verdict must match `billing.CanTransition`.
func TestSQLAndGoAgreeOnTheMonotoneRule(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB403)
	statuses := []billing.PaymentStatus{
		billing.PaymentCreated, billing.PaymentCheckoutCreated,
		billing.PaymentProcessing, billing.PaymentRequiresAction,
		billing.PaymentSucceeded, billing.PaymentFailed, billing.PaymentCancelled,
	}
	pool := h.pool(t)
	ctx := context.Background()

	for i, from := range statuses {
		for j, to := range statuses {
			// A fresh deposit per pair, so no pair inherits another's state. The
			// row is planted directly rather than driven through the flow: the
			// subject under test is the TRIGGER, and reaching every `from` state
			// through the API would take a different provider scenario each time.
			depositID := plantDeposit(t, pool, subject, from, i*len(statuses)+j)
			_, err := pool.Exec(ctx, transitionSQL, depositID, string(to))
			sqlAllowed := err == nil
			goAllowed := billing.CanTransition(from, to)
			if sqlAllowed != goAllowed {
				t.Errorf("%s -> %s: SQL allowed = %v, billing.CanTransition = %v (err: %v)",
					from, to, sqlAllowed, goAllowed, err)
			}
			if !sqlAllowed && err != nil && !strings.Contains(err.Error(), "monotone") {
				t.Errorf("%s -> %s: the refusal should name the rule, got %v", from, to, err)
			}
		}
	}
}

// TestSQLRankMatchesGoRankUnderRandomWalks is the property half of the same
// agreement.
//
// The pairwise test above cannot see an ordering bug that only appears after a
// SEQUENCE — a rank function that is correct pairwise but not transitive, for
// instance. This walks random event orders against a real row and asserts the
// database and the Go predicate stay in step at every step.
func TestSQLRankMatchesGoRankUnderRandomWalks(t *testing.T) {
	h := newHarness(t)
	subject := h.subject(t, 0xB404)
	statuses := []billing.PaymentStatus{
		billing.PaymentCreated, billing.PaymentCheckoutCreated,
		billing.PaymentProcessing, billing.PaymentRequiresAction,
		billing.PaymentSucceeded, billing.PaymentFailed, billing.PaymentCancelled,
	}
	pool := h.pool(t)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(0xB404))

	for walk := 0; walk < 40; walk++ {
		depositID := plantDeposit(t, pool, subject, billing.PaymentCreated, 1000+walk)
		current := billing.PaymentCreated
		for step := 0; step < 10; step++ {
			proposed := statuses[rng.Intn(len(statuses))]
			_, err := pool.Exec(ctx, transitionSQL, depositID, string(proposed))
			accepted := err == nil
			if accepted != billing.CanTransition(current, proposed) {
				t.Fatalf("walk %d step %d: %s -> %s SQL=%v Go=%v",
					walk, step, current, proposed, accepted, billing.CanTransition(current, proposed))
			}
			if accepted {
				current = proposed
			}
			// The stored value must match what we believe it is, or the two
			// implementations have diverged without either refusing.
			var stored string
			if err := pool.QueryRow(ctx,
				`SELECT payment_status FROM deposits WHERE deposit_id = $1::uuid`, depositID).
				Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if billing.PaymentStatus(stored) != current {
				t.Fatalf("walk %d step %d: stored %s, expected %s", walk, step, stored, current)
			}
		}
	}
}

// transitionSQL is the statement both agreement tests attempt.
//
// It carries the CREDIT alongside a move to SUCCEEDED, and that is not the test
// bending to the schema — it is the schema's statement of what SUCCEEDED means.
// The schema makes "SUCCEEDED and uncredited" unrepresentable
// (`deposits_succeeded_iff_credited`), because that combination is money Stripe
// holds that no wallet has. So a bare status write to SUCCEEDED would now be
// refused by a CHECK rather than by the monotone trigger, and the two tests
// would be measuring the wrong refusal.
//
// The credit planted here is the LG-9 debt-only one — credited principal equals
// the repaid amount, so no grant lot exists and `deposits_grant_iff_spendable`
// is satisfied with a NULL grant_id. That is what makes the fixture a single
// statement with no `credit_grants` row to create.
const transitionSQL = `
UPDATE deposits SET
  payment_status = $2,
  credited_principal = CASE WHEN $2 = 'SUCCEEDED' THEN principal_amount ELSE credited_principal END,
  debt_repaid_amount = CASE WHEN $2 = 'SUCCEEDED' THEN principal_amount ELSE debt_repaid_amount END,
  credited_at = CASE WHEN $2 = 'SUCCEEDED' THEN coalesce(credited_at, now()) ELSE credited_at END
WHERE deposit_id = $1::uuid`

// plantDeposit inserts a deposit directly in a given payment status.
//
// It bypasses the flow deliberately: these tests are about the TRIGGER, and
// driving each `from` state through the real API would need a different provider
// scenario per state — which would test the flow, not the guard. The insert is a
// direct write rather than a store method precisely because no store method can
// create a deposit in an arbitrary status, which is itself the property under
// test everywhere else.
//
// A planted SUCCEEDED row carries its credit, for the reason [transitionSQL]
// gives.
func plantDeposit(t *testing.T, pool *pgxpool.Pool, subject string, status billing.PaymentStatus, seq int) string {
	t.Helper()
	var depositID string
	err := pool.QueryRow(context.Background(), `
INSERT INTO deposits
  (deposit_id, wallet_id, org_public_id, payment_status,
   fee_schedule_id, quote_currency, principal_minor, fee_minor, tax_minor, gross_minor,
   principal_amount, livemode,
   credited_principal, debt_repaid_amount, credited_at)
SELECT gen_random_uuid(), w.wallet_id, w.org_public_id, $2,
       'launch-usd-v1', 'USD', 2500, 138, 0, 2638, 25, false,
       CASE WHEN $2 = 'SUCCEEDED' THEN 25 ELSE 0 END,
       CASE WHEN $2 = 'SUCCEEDED' THEN 25 ELSE 0 END,
       CASE WHEN $2 = 'SUCCEEDED' THEN now() END
FROM wallets w WHERE w.org_public_id = $1
RETURNING deposit_id::text`, subject, string(status)).Scan(&depositID)
	if err != nil {
		t.Fatalf("plant deposit #%d in %s: %v", seq, status, err)
	}
	return depositID
}

// TestFeeSchedulesSeedMatchesTheGoldenSchedule links the seeded row to the unit
// tests' transcription.
//
// The golden tests in the domain package transcribe the schema's schedule
// rather than reading it, so that a change to both would not pass silently. This
// is the other half of that bargain: it proves the transcription is faithful, so
// the goldens are testing the schedule the service actually prices against.
func TestFeeSchedulesSeedMatchesTheGoldenSchedule(t *testing.T) {
	h := newHarness(t)
	sc, err := h.store.ActiveFeeSchedule(context.Background(), "USD", h.now, false)
	if err != nil {
		t.Fatalf("read the seeded schedule: %v", err)
	}
	if sc.ID != "launch-usd-v1" || sc.Version != 1 || sc.Currency != "USD" {
		t.Errorf("schedule identity = (%s, %d, %s)", sc.ID, sc.Version, sc.Currency)
	}
	// 0.055000 must arrive as an EXACT rational. A float64 scan would produce a
	// value that is merely close, and every fee derived from it would be off by a
	// fraction of a cent that rounding sometimes turns into a whole one.
	if sc.RateNumerator != 55000 || sc.RateDenominator != 1000000 {
		t.Errorf("rate = %d/%d, want 55000/1000000", sc.RateNumerator, sc.RateDenominator)
	}
	if sc.MinFeeMinor != 80 {
		t.Errorf("min fee = %d, want 80 ($0.80)", sc.MinFeeMinor)
	}
	if sc.MinPrincipalMinor != 500 || sc.MaxPrincipalMinor != 2500000 {
		t.Errorf("bounds = [%d, %d], want [500, 2500000] ($5–$25,000)",
			sc.MinPrincipalMinor, sc.MaxPrincipalMinor)
	}
	if sc.MinorUnitScale != 2 {
		t.Errorf("minor unit scale = %d, want 2", sc.MinorUnitScale)
	}
	if sc.RoundingMode != money.RoundHalfUp {
		t.Errorf("rounding mode = %q, want half_up", sc.RoundingMode)
	}
	if sc.CollectsTax {
		t.Error("the launch schedule must not claim to collect tax")
	}
	if sc.EffectiveTo != nil {
		t.Error("the launch schedule is the open-ended current one")
	}
}

// TestNoFeeScheduleRefusesRatherThanDefaults pins the fail-closed pricing path.
//
// A currency with no covering schedule must REFUSE. Pricing against an invented
// default is exactly the silent fallback plan §5 forbids, and it would charge a
// customer a fee nobody ratified.
func TestNoFeeScheduleRefusesRatherThanDefaults(t *testing.T) {
	h := newHarness(t)
	_, err := h.store.ActiveFeeSchedule(context.Background(), "JPY", h.now, false)
	if err == nil {
		t.Fatal("an uncovered currency must be refused")
	}
	pe := billing.AsProtocolError(err)
	if pe.Code != billing.CodeNoFeeSchedule {
		t.Errorf("code = %q, want %q", pe.Code, billing.CodeNoFeeSchedule)
	}
	// 503, not 402: this is a platform-side gap, not a credit problem (AZ-31).
	if pe.Status != 503 {
		t.Errorf("status = %d, want 503", pe.Status)
	}
}
