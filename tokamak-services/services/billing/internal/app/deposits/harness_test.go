package deposits_test

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/billing/internal/infrastructure/ledger"
	"tokamak/billing/internal/infrastructure/stripegw"
	"tokamak/contract/dbutil"
)

// The B3 gate suite.
//
// These are DB-backed on purpose. Plan §5 row B3's gate is "credited exactly
// once across redelivery × scanner × crash", and exactly-once is provided by a
// UNIQUE constraint on `ledger_effects` — a fake store would have to reimplement
// that constraint, at which point the test proves the fake works.
//
// The provider side, by contrast, IS faked (see fakestripe_test.go), because the
// properties under test are about our idempotency keys and our verification, and
// those need a provider whose paid/unpaid state and failure timing the test
// controls.
//
// Every test skips without a DSN, so `go test ./...` needs no infrastructure —
// and none of them is optional before a money change ships.

const testDBEnv = "TOKAMAK_BILLING_TEST_DB_DSN"

// webhookSecret is the signing secret the fake events are signed with.
const webhookSecret = "whsec_test_b3_gate_suite"

type harness struct {
	t     *testing.T
	store *ledger.Store
	svc   *deposits.Service
	// gw is kept so a test can build a SECOND service over the same store and
	// provider with one configuration value changed — which is how a knob's
	// off-position gets tested without standing up a second database.
	gw       *stripegw.Gateway
	registry *billing.ProviderRegistry
	stripe   *fakeStripe
	schema   string
	dsn      string
	now      time.Time
	subjects map[string]bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dsn := envOrSkip(t)
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "billing_b3_" + hex.EncodeToString(raw)
	ctx := context.Background()
	if err := billingdatabase.RunMigrations(ctx, billingdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("migrate into %s: %v", schema, err)
	}

	// The clock is pinned and ADVANCED explicitly by tests. A backoff-driven
	// sweep cannot be tested against a real clock without sleeping, and a sweep
	// test that sleeps is a sweep test that is flaky on a loaded CI box.
	//
	// It is ANCHORED to the wall clock rather than to a fixed date, and that is
	// load-bearing rather than tidy. A few columns are stamped by the DATABASE
	// (`payment_status_at`, by the guard trigger, so that no writer can move it
	// backwards under contention), and the sweep compares them against this
	// clock — so a fixed anchor puts an arbitrary offset between the two, and
	// every age-based assertion then measures the offset instead of the
	// behaviour. Anchoring makes the two agree exactly as they do in production,
	// while `advance` keeps the determinism the pinning is for.
	h := &harness{
		t:        t,
		schema:   schema,
		dsn:      dsn,
		now:      time.Now().UTC().Truncate(time.Second),
		stripe:   newFakeStripe(t),
		subjects: map[string]bool{},
	}

	store, err := ledger.Open(ctx, ledger.Config{
		DSN:       dsn,
		Schema:    schema,
		Retention: billing.DefaultRetentionPolicy(),
		MaxConns:  12,
		Now:       h.clock,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h.store = store
	t.Cleanup(func() {
		store.Close()
		pool, perr := pgxpool.New(context.Background(), dsn)
		if perr != nil {
			t.Logf("cleanup pool: %v", perr)
			return
		}
		defer pool.Close()
		if _, derr := pool.Exec(context.Background(),
			fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema)); derr != nil {
			t.Logf("cleanup: drop schema %s: %v", schema, derr)
		}
	})

	gw, err := stripegw.New(stripegw.Config{
		SecretKey:     "sk_test_b3gate",
		WebhookSecret: webhookSecret,
		Band:          stripegw.BandTest,
		SessionTTL:    time.Hour,
		BaseURL:       h.stripe.URL(),
		Now:           h.clock,
	})
	if err != nil {
		t.Fatalf("build stripe gateway: %v", err)
	}

	h.gw = gw
	// The one-member registry (MP-1) with Stripe as the default (MP-5): the shape
	// every deployment has until a second adapter is configured.
	h.registry, err = billing.NewProviderRegistry(billing.ProviderStripe, gw)
	if err != nil {
		t.Fatalf("build provider registry: %v", err)
	}

	svc, err := deposits.New(store, h.registry, h.depositConfig(), deposits.NewMetrics(), h.clock)
	if err != nil {
		t.Fatalf("build deposit service: %v", err)
	}
	h.svc = svc
	return h
}

// testBindingSecret keys the product binding in the suite. It is a fixed string
// rather than a random one so a payload minted in one place and verified in
// another can be reasoned about, and it is over the 32-character floor because
// the binder refuses a shorter one at construction.
const testBindingSecret = "b3-test-deposit-binding-secret-0001"

// depositConfig is the harness's production-shaped service configuration.
func (h *harness) depositConfig() deposits.Config {
	return deposits.Config{
		ReturnBaseURL:      "https://api.tokamak.test",
		CreditLifetime:     365 * 24 * time.Hour,
		RefundWindow:       24 * time.Hour,
		CallbackTokenTTL:   48 * time.Hour,
		CheckoutSessionTTL: time.Hour,
		Currency:           "USD",
		BindingSecrets:     []string{testBindingSecret},
		// The B3 suite's `create` is a hosted checkout; the P2 tests name
		// `elements` explicitly. Elements is ENABLED so they can.
		CardEntry: billing.CardEntryCheckout,
		// Every provider is browser-ready in the harness; the service fails CLOSED
		// without this (MP-12).
		ClientConfigured: func(billing.ProviderName) bool { return true },
	}
}

// binder is the same binder the service holds, so a test can mint the tag a
// legitimate provider object would carry — and, by tampering with the tuple,
// the tag a foreign one would.
func (h *harness) binder(t *testing.T) billing.DepositBinder {
	t.Helper()
	b, err := billing.NewDepositBinder([]string{testBindingSecret})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// serviceWith builds a second service over the SAME store and provider with one
// configuration value changed, which is how a knob's off-position gets tested
// without a second database.
//
// Its metrics are a fresh, unregistered set: two services sharing one
// registration would panic on the duplicate collector, and a test that asserts
// on a counter wants its own anyway.
func (h *harness) serviceWith(t *testing.T, mutate func(*deposits.Config)) *deposits.Service {
	t.Helper()
	cfg := h.depositConfig()
	mutate(&cfg)
	svc, err := deposits.New(h.store, h.registry, cfg, deposits.NewMetrics(), h.clock)
	if err != nil {
		t.Fatalf("build deposit service: %v", err)
	}
	return svc
}

// serviceWithProviderWindow builds a service whose Stripe adapter declares a
// different idempotency retention (MP-10): the window is the PROVIDER's, so the
// knob lives on the adapter rather than on the service configuration.
func (h *harness) serviceWithProviderWindow(t *testing.T, window time.Duration) *deposits.Service {
	t.Helper()
	gw, err := stripegw.New(stripegw.Config{
		SecretKey:         "sk_test_b3gate",
		WebhookSecret:     webhookSecret,
		Band:              stripegw.BandTest,
		SessionTTL:        time.Hour,
		BaseURL:           h.stripe.URL(),
		IdempotencyWindow: window,
		Now:               h.clock,
	})
	if err != nil {
		t.Fatalf("build stripe gateway: %v", err)
	}
	registry, err := billing.NewProviderRegistry(billing.ProviderStripe, gw)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := deposits.New(h.store, registry, h.depositConfig(), deposits.NewMetrics(), h.clock)
	if err != nil {
		t.Fatalf("build deposit service: %v", err)
	}
	return svc
}

func (h *harness) serviceWithGrace(t *testing.T, grace time.Duration) *deposits.Service {
	t.Helper()
	return h.serviceWith(t, func(c *deposits.Config) { c.TerminalGrace = grace })
}

func envOrSkip(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(testDBEnv)
	if dsn == "" {
		t.Skip(testDBEnv + " not set; skipping the DB-backed B3 gate suite")
	}
	return dsn
}

func (h *harness) clock() time.Time { return h.now }

// advance moves the pinned clock. Every backoff assertion goes through it, so no
// test sleeps.
func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

// subject provisions a wallet and returns its billing subject id.
func (h *harness) subject(t *testing.T, n int) string {
	t.Helper()
	id := fmt.Sprintf("org_%016x", n)
	if _, _, err := h.store.ProvisionWallet(context.Background(), id); err != nil {
		t.Fatalf("provision %s: %v", id, err)
	}
	h.subjects[id] = true
	return id
}

// create runs a purchase and returns the response.
func (h *harness) create(t *testing.T, subject, key, amount string) deposits.CreateResponse {
	t.Helper()
	res, err := h.svc.Create(context.Background(), deposits.CreateRequest{
		SubjectID: subject, ClientOpKey: key, Amount: amount, Currency: "USD",
	})
	if err != nil {
		t.Fatalf("create deposit (%s, %s): %v", key, amount, err)
	}
	return res
}

// deliver signs an event payload and pushes it through the FULL webhook path:
// verify, band-check, ingest, then drain. That is deliberately the whole path
// rather than a direct call to the settlement command — the properties under
// test are about redelivery and crash recovery, and both live in the seam
// between ingest and drain.
func (h *harness) deliver(t *testing.T, payload []byte) {
	t.Helper()
	h.ingest(t, payload)
	h.drain(t)
}

// ingest verifies and stores without draining, so a test can interleave a second
// delivery, a scanner pass, or a simulated crash between the two.
func (h *harness) ingest(t *testing.T, payload []byte) {
	t.Helper()
	// Signed with WALL-CLOCK time, not the harness's pinned business clock.
	//
	// The two clocks measure different things and conflating them breaks the
	// test rather than the code: Stripe's signature tolerance is a defence
	// against replayed HTTP requests and is measured against real time, while
	// `h.now` is the business clock that backoffs and refund windows are measured
	// against — and tests advance it by days.
	signed := signStripePayload(payload, webhookSecret, time.Now())
	// Through the ADAPTER's verifier (MP-6), exactly as the webhook route does.
	ev, err := h.gw.VerifyWebhook(billing.WebhookEnvelope{
		Headers:    map[string][]string{"Stripe-Signature": {signed}},
		Body:       payload,
		ReceivedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("verify event: %v", err)
	}
	if _, err := h.svc.Ingest(context.Background(), ev); err != nil {
		t.Fatalf("ingest event: %v", err)
	}
}

// drain runs one inbox pass with a lease long enough that nothing expires
// mid-test.
func (h *harness) drain(t *testing.T) int {
	t.Helper()
	n, err := h.svc.Drain(context.Background(), deposits.DrainOptions{
		Owner: "test", Lease: time.Minute, Limit: 100,
	})
	if err != nil {
		t.Fatalf("drain inbox: %v", err)
	}
	return n
}

func (h *harness) sweep(t *testing.T, kind deposits.ScanKind) deposits.ScanResult {
	t.Helper()
	res, err := h.svc.Scan(context.Background(), deposits.ScanOptions{
		Kind: kind, RecentWindow: 24 * time.Hour, Limit: 100, AlertAfter: time.Hour,
	})
	if err != nil {
		t.Fatalf("%s sweep: %v", kind, err)
	}
	return res
}

// manufactureDebt puts a wallet into debt the way a chargeback does: credit a
// deposit, spend the credit, then reverse the payment.
//
// There is no "create debt" operation to call — debt is a CONSEQUENCE in this
// ledger (LG-6a), and the only way to reach it is the sequence that produces it
// in production. That is the point: a test that fabricated a debt row directly
// would prove nothing about the path a deposit then has to repay through.
//
// `prefix` namespaces every id the sequence writes, so two tests can use it
// against the same schema without colliding on a charge event or a dispute id.
func (h *harness) manufactureDebt(t *testing.T, subject, prefix, amount string) money.Amount {
	t.Helper()
	ctx := context.Background()

	seed := h.create(t, subject, prefix+"-seed", amount)
	seedSess := h.stripe.pay(seed.SessionID)
	h.deliver(t, checkoutCompletedEvent("evt_"+prefix+"_seed", seedSess, false))

	if _, err := h.store.Authorize(ctx, billing.AuthorizeCommand{
		ChargeEventID: prefix + "-ce", SubjectID: subject, MaxAmount: money.MustParse(amount),
		Currency: "USD", PricingVersion: "pv-1", OperationEpoch: h.now, Now: h.now,
	}); err != nil {
		t.Fatalf("authorize for %s: %v", prefix, err)
	}
	if _, err := h.store.Resolve(ctx, billing.ResolveCommand{
		ChargeEventID: prefix + "-ce",
		Resolution: billing.Resolution{
			Kind: "CAPTURE", ExecutionID: prefix + "-ex", Currency: "USD",
			PricingVersion: "pv-1", SettlementPolicyVersion: "sp-1",
			RatedActualKnown: true,
			RatedActual:      money.MustParse(amount),
			CustomerCharge:   money.MustParse(amount),
			AuthorizedAmount: money.MustParse(amount),
			LossKind:         "NONE",
			// AT-19 requires a positive fence token on any resolution; the
			// constraint refuses a zero one outright.
			FenceToken: 1,
			OccurredAt: h.now,
		},
		OperationEpoch: h.now, Now: h.now,
	}); err != nil {
		t.Fatalf("resolve for %s: %v", prefix, err)
	}
	rev, err := h.store.ApplyReversal(ctx, billing.ReversalCommand{
		SubjectID: subject, DisputeID: prefix + "-dis", DepositID: seed.DepositID,
		Amount: money.MustParse(amount), IncurredAt: h.now, Now: h.now,
	})
	if err != nil {
		t.Fatalf("reversal for %s: %v", prefix, err)
	}
	if !rev.DebtCreated.IsPositive() {
		t.Fatalf("expected the reversal to create debt, got %s", rev.DebtCreated)
	}
	return rev.DebtCreated
}

// sessionlessDeposit finds the deposit a crashed create left behind: durable,
// nonterminal, with no provider session recorded. It is the state every recovery
// path in B3 is measured against.
func (h *harness) sessionlessDeposit(t *testing.T, subject string) billing.Deposit {
	t.Helper()
	deps, err := h.store.ListNonterminalDeposits(context.Background(),
		billing.DepositSweepQuery{Limit: 50, Now: h.now, IncludeParked: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range deps {
		if d.SubjectID == subject && d.ProviderSessionID == "" {
			return d
		}
	}
	t.Fatalf("no session-less deposit exists for %s", subject)
	return billing.Deposit{}
}

func (h *harness) deposit(t *testing.T, id string) billing.Deposit {
	t.Helper()
	d, err := h.store.ReadDeposit(context.Background(), id)
	if err != nil {
		t.Fatalf("read deposit %s: %v", id, err)
	}
	return d
}

func (h *harness) wallet(t *testing.T, subject string) billing.Wallet {
	t.Helper()
	w, err := h.store.ReadWallet(context.Background(), subject)
	if err != nil {
		t.Fatalf("read wallet %s: %v", subject, err)
	}
	return w
}

func (h *harness) pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	bound, berr := dbutil.WithSearchPath(h.dsn, h.schema)
	if berr != nil {
		t.Fatal(berr)
	}
	pool, err := pgxpool.New(context.Background(), bound)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// countEffects is the exactly-once assertion's primitive: how many ledger
// effects exist for this deposit. It reads the ledger directly rather than
// trusting the deposit row, because the row is what a bug would also update.
func (h *harness) countEffects(t *testing.T, effectType, depositID string) int {
	t.Helper()
	var n int
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT count(*) FROM ledger_effects WHERE effect_type = $1 AND source_id = $2`,
		effectType, depositID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *harness) countGrants(t *testing.T, depositID string) int {
	t.Helper()
	var n int
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT count(*) FROM credit_grants WHERE source_key = $1`, depositID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// settlementCommand is what the inbox recorded as this event's economic effect.
// Empty means "handled, nothing moved", which is a claim the row makes and a
// reader relies on.
func (h *harness) settlementCommand(t *testing.T, eventID string) string {
	t.Helper()
	var cmd string
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT coalesce(settlement_command,'') FROM payment_events WHERE provider_event_id = $1`,
		eventID).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// countAudit counts operator audit rows for one action on one target.
func (h *harness) countAudit(t *testing.T, action, targetID string) int {
	t.Helper()
	var n int
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT count(*) FROM billing_ops_audit WHERE action = $1 AND target_id = $2`,
		action, targetID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// auditDetail returns the newest audit row's detail JSON for one action on one
// target, so a test can assert on what the row RECORDED rather than only that it
// exists. On the refund verb the figure an admin typed lives nowhere else: the
// request is refused a moment later.
func (h *harness) auditDetail(t *testing.T, action, targetID string) string {
	t.Helper()
	var detail string
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT coalesce(detail::text,'') FROM billing_ops_audit
		 WHERE action = $1 AND target_id = $2 ORDER BY created_at DESC, id DESC LIMIT 1`,
		action, targetID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	return detail
}

func (h *harness) inboxState(t *testing.T, eventID string) string {
	t.Helper()
	var state string
	if err := h.pool(t).QueryRow(context.Background(),
		`SELECT state FROM payment_events WHERE provider_event_id = $1`, eventID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// assertInvariants re-derives every LG invariant from the rows. It runs after
// every interesting transition, because LG-1 holding at the END of a sequence is
// much weaker than it holding after each step.
func (h *harness) assertInvariants(t *testing.T) {
	t.Helper()
	for subject := range h.subjects {
		failures, err := h.store.CheckWalletInvariants(context.Background(), subject)
		if err != nil {
			t.Fatalf("check invariants for %s: %v", subject, err)
		}
		if len(failures) > 0 {
			t.Fatalf("wallet %s violates its invariants: %v", subject, failures)
		}
	}
}

// assertCreditedOnce is the gate assertion, and it checks FOUR independent
// witnesses rather than one.
//
// A bug that double-credited would have to fool all four: the ledger effect
// count, the grant lot count, the wallet aggregate and the deposit row. Checking
// only the wallet balance would miss a compensating pair of effects; checking
// only the effect count would miss a lot minted twice.
func (h *harness) assertCreditedOnce(t *testing.T, subject, depositID, principal string) {
	t.Helper()
	if got := h.countEffects(t, "deposit_credit", depositID); got != 1 {
		t.Errorf("deposit_credit effects for %s = %d, want exactly 1", depositID, got)
	}
	if got := h.countGrants(t, depositID); got != 1 {
		t.Errorf("grant lots for %s = %d, want exactly 1", depositID, got)
	}
	w := h.wallet(t, subject)
	want := money.MustParse(principal)
	if w.GrantRemainingTotal != want {
		t.Errorf("wallet grant_remaining_total = %s, want %s", w.GrantRemainingTotal, want)
	}
	if w.LedgerBalance != want {
		t.Errorf("wallet ledger_balance = %s, want %s", w.LedgerBalance, want)
	}
	d := h.deposit(t, depositID)
	if d.CreditedPrincipal != want {
		t.Errorf("deposit credited_principal = %s, want %s", d.CreditedPrincipal, want)
	}
	if d.PaymentStatus != billing.PaymentSucceeded {
		t.Errorf("deposit payment_status = %s, want SUCCEEDED", d.PaymentStatus)
	}
	h.assertInvariants(t)
}

// signStripePayload builds a `Stripe-Signature` header the way Stripe does —
// `t=<unix>,v1=<hex HMAC-SHA256(secret, "<unix>.<payload>")>` — without
// importing the SDK: the SDK is fenced to the adapter package (B3), tests
// included, and the signature scheme is three lines.
func signStripePayload(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(payload)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}
