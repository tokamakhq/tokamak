package deposits_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStripe is an httptest server that models the EXACT Stripe API shapes this
// service uses, and nothing else.
//
// # Why httptest and not stripe-mock
//
// stripe-mock is a separate binary driven by Stripe's OpenAPI spec. It would
// give broader coverage of shapes we do not use, at the cost of a
// network-fetched, version-pinned external process in CI. What these tests
// actually need to assert is narrower and sharper than "the SDK can talk to
// Stripe": they need to control WHEN a session becomes paid, force a specific
// failure at a specific call, and — most importantly — prove that our
// IDEMPOTENCY KEYS work, which means the fake has to implement idempotency
// semantics deliberately rather than incidentally.
//
// So the fake implements exactly four behaviours and each one is a claim about
// the real API that these tests depend on:
//
//  1. `POST /v1/customers` honours `Idempotency-Key`: the same key returns the
//     SAME customer object without creating a second one. This is the property
//     the deterministic customer key rests on.
//  2. `POST /v1/checkout/sessions` honours `Idempotency-Key` the same way, and
//     REJECTS a reused key whose request body differs — which is real Stripe
//     behaviour and is why the return URL must be deterministic.
//  3. `GET /v1/checkout/sessions/{id}` returns the session in whatever
//     paid/unpaid state the test has put it in, with `payment_intent`,
//     `latest_charge` and `balance_transaction` expanded.
//  4. every call is counted, so a test can assert "exactly one customer was
//     created" rather than inferring it.
type fakeStripe struct {
	t      *testing.T
	server *httptest.Server

	mu sync.Mutex
	// customers and sessions are keyed by idempotency key, which is what makes
	// the fake's replay behaviour match the property under test.
	customersByKey map[string]*fakeCustomer
	sessionsByKey  map[string]*fakeSession
	sessionsByID   map[string]*fakeSession
	// sessionsByCharge is B4a's index. A dispute and a refund name a CHARGE, and
	// the charge is the only handle either of them has on the payment — which is
	// also why `deposits.stripe_charge_id` is the attribution the service prefers.
	sessionsByCharge map[string]*fakeSession
	disputes         map[string]*fakeDispute
	disputesByCharge map[string][]string
	refundsByCharge  map[string][]*fakeRefund
	// bodyByKey is what makes the "same key, different body" rejection possible.
	bodyByKey map[string]string

	// Counters. Public to the test through accessors so an assertion reads as a
	// claim about behaviour rather than a peek at internals.
	customerCreates int
	sessionCreates  int
	sessionReads    int
	disputeReads    int
	disputeLists    int
	chargeReads     int
	refundLists     int
	refundReads     int

	// failNextSessionCreate makes the next create return a 500, for the
	// crash-between-claim-and-provider-call case.
	failNextSessionCreate bool
	// dropNextSessionResponse is the AMBIGUOUS SUCCESS: the session is created
	// and stored under its idempotency key, and then the response is lost. It is
	// the case the whole persisted-key mechanism exists for and the only one that
	// cannot be resolved by trying again — the caller does not know whether it
	// charged the customer, so it must be able to ask the same question and get
	// the same answer.
	dropNextSessionResponse bool
	// dropNextIntentResponse is the same ambiguous success for an Elements
	// create (fakestripe_selfserve_test.go).
	dropNextIntentResponse bool
	// omitNextSessionPaymentIntent makes the next CREATE response leave
	// `payment_intent` out, while the session still has one internally and
	// returns it on retrieve.
	//
	// That is a real Stripe shape — what a create response includes depends on
	// expansion, and a webhook's expansion is configured in the dashboard rather
	// than by us — and it is the ONLY way to reach the legitimate metadata-only
	// recovery: a deposit that has a session but never recorded an intent, so a
	// `payment_intent.succeeded` for it carries no id we know.
	omitNextSessionPaymentIntent bool
	// failSessionReads makes every retrieve return a 500, for the
	// provider-unavailable path.
	failSessionReads bool
	// failDisputeRead does the same for a dispute retrieve: a provider failure on
	// the read a money effect rests on must be RETRYABLE, never a verdict.
	failDisputeRead bool

	// B4b's refund knobs and records, declared as their own struct in
	// fakerefundcreate_test.go and EMBEDDED here. Promotion means every call site
	// still reads `f.nextRefundCreateStatus`, and the twelve fields live next to the
	// handler that honours them rather than in a struct that is mostly about
	// checkout sessions.
	refundControls
	// P2's intents, setup intents and cards, declared in
	// fakestripe_selfserve_test.go and embedded for the same reason.
	selfServeState

	seq int
}

type fakeCustomer struct {
	ID    string
	Email string
}

type fakeSession struct {
	ID              string
	CustomerID      string
	AmountTotal     int64
	Currency        string
	Metadata        map[string]string
	ExpiresAt       int64
	Livemode        bool
	Status          string
	PaymentStatus   string
	PaymentIntentID string
	ChargeID        string
	BalanceTxnID    string
	// AmountRefunded and Disputed are the CURRENT state of the money. Stripe
	// leaves `payment_status` at `paid` through both, which is exactly why they
	// have to be modelled: a fake that could not represent "paid, then refunded"
	// could not test that a replay refuses it.
	AmountRefunded int64
	Disputed       bool
}

func newFakeStripe(t *testing.T) *fakeStripe {
	t.Helper()
	f := &fakeStripe{
		t:                t,
		customersByKey:   map[string]*fakeCustomer{},
		sessionsByKey:    map[string]*fakeSession{},
		sessionsByID:     map[string]*fakeSession{},
		sessionsByCharge: map[string]*fakeSession{},
		disputes:         map[string]*fakeDispute{},
		disputesByCharge: map[string][]string{},
		refundsByCharge:  map[string][]*fakeRefund{},
		bodyByKey:        map[string]string{},
		selfServeState:   newSelfServeState(),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeStripe) URL() string { return f.server.URL }

func (f *fakeStripe) handle(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := string(raw)
	key := r.Header.Get("Idempotency-Key")

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
		f.createCustomer(w, key, body)
	case f.handleSelfServe(w, r, key, body):
	case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
		f.createSession(w, key, body)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/checkout/sessions/"):
		f.readSession(w, strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"))
	case r.Method == http.MethodGet && r.URL.Path == "/v1/disputes":
		// The list query, which is the ONLY way from a charge to its disputes:
		// Stripe puts no dispute list on a charge object.
		f.listDisputes(w, r.URL.Query().Get("charge"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/disputes/"):
		f.readDispute(w, strings.TrimPrefix(r.URL.Path, "/v1/disputes/"))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/refunds":
		f.createRefund(w, key, body)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/refunds":
		// The refunds of one charge, paged. The bridge enumerates here rather than
		// reading the charge's embedded list, which carries only one page.
		f.listRefunds(w, r.URL.Query().Get("charge"), r.URL.Query().Get("starting_after"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/refunds/"):
		f.readRefund(w, strings.TrimPrefix(r.URL.Path, "/v1/refunds/"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/charges/"):
		if f.failNextChargeRead {
			f.failNextChargeRead = false
			f.stripeError(w, http.StatusInternalServerError, "api_error", "",
				"the fake failed one charge read")
			return
		}
		f.readCharge(w, strings.TrimPrefix(r.URL.Path, "/v1/charges/"))
	default:
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
			"the fake models only the endpoints this service uses; got "+r.Method+" "+r.URL.Path)
	}
}

func (f *fakeStripe) createCustomer(w http.ResponseWriter, key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key == "" {
		// Real Stripe would happily create a second customer. The fake refuses,
		// because a keyless customer create is the donor defect being fixed and a
		// test that made one should fail loudly rather than pass by luck.
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing",
			"this fake requires an Idempotency-Key on customer creation")
		return
	}
	if existing, ok := f.customersByKey[key]; ok {
		// The replay. No counter increment: from Stripe's side no customer was
		// created, and that is exactly what the deterministic-key test asserts.
		writeJSON(w, map[string]any{"id": existing.ID, "object": "customer", "livemode": false})
		return
	}
	f.seq++
	c := &fakeCustomer{ID: fmt.Sprintf("cus_fake%03d", f.seq), Email: parseForm(body)["email"]}
	f.customersByKey[key] = c
	f.customerEmails[c.ID] = c.Email
	f.customerCreates++
	writeJSON(w, map[string]any{"id": c.ID, "object": "customer", "livemode": false})
}

func (f *fakeStripe) createSession(w http.ResponseWriter, key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNextSessionCreate {
		f.failNextSessionCreate = false
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake was asked to fail this checkout create")
		return
	}
	if key == "" {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing",
			"this fake requires an Idempotency-Key on checkout session creation")
		return
	}
	if existing, ok := f.sessionsByKey[key]; ok {
		if prior := f.bodyByKey[key]; prior != body {
			// REAL Stripe behaviour, and the reason the success URL must be
			// deterministic: a reused key with a different body is rejected
			// outright rather than replayed.
			f.stripeError(w, http.StatusBadRequest, "idempotency_error", "idempotency_key_in_use",
				"the idempotency key was reused with different parameters")
			return
		}
		writeJSON(w, sessionJSON(existing, false))
		return
	}
	form := parseForm(body)
	f.seq++
	s := &fakeSession{
		ID:              fmt.Sprintf("cs_fake%03d", f.seq),
		CustomerID:      form["customer"],
		AmountTotal:     atoi64(form["line_items[0][price_data][unit_amount]"]),
		Currency:        strings.ToUpper(form["line_items[0][price_data][currency]"]),
		Metadata:        map[string]string{},
		ExpiresAt:       atoi64(form["expires_at"]),
		Status:          "open",
		PaymentStatus:   "unpaid",
		PaymentIntentID: fmt.Sprintf("pi_fake%03d", f.seq),
	}
	for k, v := range form {
		if strings.HasPrefix(k, "metadata[") && strings.HasSuffix(k, "]") {
			s.Metadata[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
		}
	}
	f.sessionsByKey[key] = s
	f.sessionsByID[s.ID] = s
	f.bodyByKey[key] = body
	f.sessionCreates++
	if f.omitNextSessionPaymentIntent {
		f.omitNextSessionPaymentIntent = false
		out := sessionJSON(s, false)
		delete(out, "payment_intent")
		writeJSON(w, out)
		return
	}
	if f.dropNextSessionResponse {
		// The session EXISTS and is keyed. The caller just never finds out — which
		// is precisely why the retry has to present a byte-identical body: the
		// provider will answer from the record above, and only if the body matches.
		f.dropNextSessionResponse = false
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake created the session and lost the response")
		return
	}
	writeJSON(w, sessionJSON(s, false))
}

func (f *fakeStripe) readSession(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionReads++
	if f.failSessionReads {
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake was asked to fail session reads")
		return
	}
	s, ok := f.sessionsByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing",
			"no such checkout session: "+id)
		return
	}
	writeJSON(w, sessionJSON(s, true))
}

// sessionJSON renders a session the way Stripe would.
//
// `expand` controls whether `payment_intent` is an object or a bare id string,
// because BOTH shapes occur in production — a create response carries the id, a
// retrieve with `expand` carries the object — and the bridge's nil-guarded
// dereferences exist for exactly that reason. A fake that always expanded would
// never exercise them.
func sessionJSON(s *fakeSession, expand bool) map[string]any {
	out := map[string]any{
		"id":             s.ID,
		"object":         "checkout.session",
		"livemode":       s.Livemode,
		"amount_total":   s.AmountTotal,
		"currency":       strings.ToLower(s.Currency),
		"status":         s.Status,
		"payment_status": s.PaymentStatus,
		"url":            "https://checkout.stripe.test/c/pay/" + s.ID,
		"expires_at":     s.ExpiresAt,
		"metadata":       s.Metadata,
		"customer":       s.CustomerID,
		"mode":           "payment",
	}
	if !expand {
		out["payment_intent"] = s.PaymentIntentID
		return out
	}
	pi := map[string]any{"id": s.PaymentIntentID, "object": "payment_intent"}
	if s.ChargeID != "" {
		charge := map[string]any{
			"id":              s.ChargeID,
			"object":          "charge",
			"amount_refunded": s.AmountRefunded,
			"refunded":        s.AmountRefunded >= s.AmountTotal && s.AmountTotal > 0,
			"disputed":        s.Disputed,
		}
		if s.BalanceTxnID != "" {
			charge["balance_transaction"] = map[string]any{
				"id": s.BalanceTxnID, "object": "balance_transaction",
			}
		}
		pi["latest_charge"] = charge
	}
	out["payment_intent"] = pi
	return out
}

// ── test controls ───────────────────────────────────────────────────────────

// pay moves a session to paid, the way a real customer completing checkout
// would, and mints the charge and balance-transaction ids that only exist once
// the payment settles.
func (f *fakeStripe) pay(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessionsByID[sessionID]
	if !ok {
		f.t.Fatalf("fake stripe: no session %s", sessionID)
	}
	s.Status = "complete"
	s.PaymentStatus = "paid"
	f.seq++
	s.ChargeID = fmt.Sprintf("ch_fake%03d", f.seq)
	s.BalanceTxnID = fmt.Sprintf("txn_fake%03d", f.seq)
	// The charge index, so a later dispute or refund can find the payment by the
	// only id it carries.
	f.sessionsByCharge[s.ChargeID] = s
	return s
}

// completeUnpaid is `checkout.session.completed` with `payment_status = unpaid`
// — the state plan §5 B3 requires must NOT credit. It is reachable in production
// whenever a session completes through a payment method that settles later.
func (f *fakeStripe) completeUnpaid(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	s.Status = "complete"
	s.PaymentStatus = "unpaid"
	return s
}

func (f *fakeStripe) expire(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	s.Status = "expired"
	s.PaymentStatus = "unpaid"
	return s
}

// expireKeepingPayment is the awkward combination Stripe can genuinely produce:
// the window closes but an asynchronous method has already settled. It exists so
// the `payment_status`-before-`status` ordering has something to be tested with.
func (f *fakeStripe) expireKeepingPayment(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	s.Status = "expired"
	return s
}

// refund takes the money back, the way a real refund does: the session's
// `payment_status` STAYS `paid` and only the charge changes. That is the whole
// hazard — a stored payload, or a naive read, still says the payment settled.
func (f *fakeStripe) refund(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil {
		f.t.Fatalf("fake stripe: no session %s", sessionID)
	}
	s.AmountRefunded = s.AmountTotal
	return s
}

// dispute opens a chargeback. Same shape as refund: the session still reports
// paid.
func (f *fakeStripe) dispute(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil {
		f.t.Fatalf("fake stripe: no session %s", sessionID)
	}
	s.Disputed = true
	return s
}

// tamper makes the PROVIDER's own view of a session disagree with the quote, and
// returns the pre-tamper snapshot so a subtest can put it back.
//
// It exists because the credit no longer rests on the caller's facts at all: the
// settlement re-reads the provider, so the only way to test the exact-match
// verification is to make the PROVIDER wrong. A mutation must REPLACE the
// metadata map rather than mutate it in place, or the snapshot (a value copy,
// sharing the map) cannot restore it.
func (f *fakeStripe) tamper(sessionID string, mutate func(*fakeSession)) fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil {
		f.t.Fatalf("fake stripe: no session %s", sessionID)
	}
	snapshot := *s
	mutate(s)
	return snapshot
}

// restoreSession puts a snapshot back, so each subtest starts from the same
// provider state.
func (f *fakeStripe) restoreSession(sessionID string, snapshot fakeSession) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.sessionsByID[sessionID]; s != nil {
		*s = snapshot
	}
}

// plantPaidSession creates a PAID session at the provider out of band, with
// metadata the caller chooses.
//
// It models the object no flow of ours produced: a second real payment in the
// same Stripe account carrying the same deposit metadata — including a copied
// product binding. That is not a hypothetical shape. Two operators recovering one
// parked deposit can each find a different paid session for the same customer and
// amount, and a customer who paid twice through two abandoned checkouts produces
// exactly this. The fake has to be able to represent it, or the concurrency test
// has nothing to race with.
func (f *fakeStripe) plantPaidSession(metadata map[string]string, amountMinor int64, currency string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	meta := make(map[string]string, len(metadata))
	for k, v := range metadata {
		meta[k] = v
	}
	s := &fakeSession{
		ID:              fmt.Sprintf("cs_planted%03d", f.seq),
		AmountTotal:     amountMinor,
		Currency:        strings.ToUpper(currency),
		Metadata:        meta,
		Status:          "complete",
		PaymentStatus:   "paid",
		PaymentIntentID: fmt.Sprintf("pi_planted%03d", f.seq),
		ChargeID:        fmt.Sprintf("ch_planted%03d", f.seq),
		BalanceTxnID:    fmt.Sprintf("txn_planted%03d", f.seq),
	}
	f.sessionsByID[s.ID] = s
	return s.ID
}

// sessionForIdempotencyKey is the session that exists at the provider under a
// key, whether or not the caller ever saw the response.
//
// It stands in for what an operator does in the Stripe dashboard when a deposit
// has no session recorded: search, find the object, and read its id. The fake can
// answer it directly because it keyed the session at creation — which is exactly
// the record the lost response left behind.
func (f *fakeStripe) sessionForIdempotencyKey(t *testing.T, key string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByKey[key]
	if s == nil {
		t.Fatalf("fake stripe: no session under idempotency key %q", key)
	}
	return s.ID
}

func (f *fakeStripe) session(sessionID string) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionsByID[sessionID]
}

func (f *fakeStripe) counts() (customers, sessionCreates, sessionReads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.customerCreates, f.sessionCreates, f.sessionReads
}

func (f *fakeStripe) setFailNextSessionCreate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNextSessionCreate = true
}

func (f *fakeStripe) setOmitNextSessionPaymentIntent() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.omitNextSessionPaymentIntent = true
}

func (f *fakeStripe) setDropNextSessionResponse() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropNextSessionResponse = true
}

// sessionMetadata is what the provider stored, so a test can assert that the
// binding tag actually travelled — and that a re-drive did not replace it.
func (f *fakeStripe) sessionMetadata(sessionID string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.sessionsByID[sessionID]
	if s == nil {
		return nil
	}
	out := make(map[string]string, len(s.Metadata))
	for k, v := range s.Metadata {
		out[k] = v
	}
	return out
}

func (f *fakeStripe) setFailSessionReads(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSessionReads = v
}

// ── event payloads ──────────────────────────────────────────────────────────

// checkoutCompletedEvent builds the webhook payload Stripe would send.
//
// The `api_version` is deliberately an OLD one. The bridge passes
// IgnoreAPIVersionMismatch, and this is what proves it: with the SDK's default
// the whole event would be rejected, which is the failure mode that makes Stripe
// retry for days while the money never lands.
func checkoutCompletedEvent(eventID string, s *fakeSession, livemode bool) []byte {
	return eventEnvelope(eventID, "checkout.session.completed", livemode,
		sessionEventObject(s, livemode))
}

func checkoutExpiredEvent(eventID string, s *fakeSession, livemode bool) []byte {
	return eventEnvelope(eventID, "checkout.session.expired", livemode,
		sessionEventObject(s, livemode))
}

func paymentIntentFailedEvent(eventID string, s *fakeSession, livemode bool, depositID string) []byte {
	return eventEnvelope(eventID, "payment_intent.payment_failed", livemode, map[string]any{
		"id":       s.PaymentIntentID,
		"object":   "payment_intent",
		"status":   "requires_payment_method",
		"amount":   s.AmountTotal,
		"currency": strings.ToLower(s.Currency),
		"livemode": livemode,
		"metadata": map[string]string{"tokamak_deposit_id": depositID},
		"last_payment_error": map[string]any{
			"code": "card_declined", "message": "Your card was declined.",
		},
	})
}

// unboundIntentSucceededEvent is a `payment_intent.succeeded` whose intent id we
// have NEVER recorded, so the only thing that can attribute it to a deposit is
// its metadata.
//
// It is both the legitimate recovery case — a session create whose response we
// lost, so the intent was never stamped — and the attack: another product on the
// same Stripe account (or an API key from a different account paired with our
// webhook secret) naming our deposit id, our amount, our currency and our band.
// The two are indistinguishable except by the product binding, which is the
// whole point of the parameter.
func unboundIntentSucceededEvent(
	eventID, intentID string, s *fakeSession, livemode bool, subjectID, depositID, binding string,
) []byte {
	meta := map[string]string{
		"tokamak_deposit_id":         depositID,
		"tokamak_billing_subject_id": subjectID,
	}
	if binding != "" {
		meta["tokamak_binding"] = binding
	}
	return eventEnvelope(eventID, "payment_intent.succeeded", livemode, map[string]any{
		"id":              intentID,
		"object":          "payment_intent",
		"status":          "succeeded",
		"amount":          s.AmountTotal,
		"amount_received": s.AmountTotal,
		"currency":        strings.ToLower(s.Currency),
		"livemode":        livemode,
		"metadata":        meta,
	})
}

// paymentIntentSucceededEventWithCharge is the same event carrying a DIFFERENT
// charge id than the one already bound to the deposit.
//
// Two charges for one deposit has no innocent reading: either two payments
// exist, of which we would be crediting one and ignoring the other, or the event
// came from somewhere else. Both need a human, and neither is visible if the
// disagreement is silently discarded by a `coalesce(stored, new)`.
func paymentIntentSucceededEventWithCharge(
	eventID string, s *fakeSession, livemode bool, subjectID, depositID, chargeID string,
) []byte {
	return eventEnvelope(eventID, "payment_intent.succeeded", livemode, map[string]any{
		"id":              s.PaymentIntentID,
		"object":          "payment_intent",
		"status":          "succeeded",
		"amount":          s.AmountTotal,
		"amount_received": s.AmountTotal,
		"currency":        strings.ToLower(s.Currency),
		"livemode":        livemode,
		"latest_charge":   chargeID,
		"metadata": map[string]string{
			"tokamak_deposit_id":         depositID,
			"tokamak_billing_subject_id": subjectID,
		},
	})
}

// paymentIntentFailedEventWithIntent is a failure event for an intent we have
// never recorded, naming a deposit through METADATA only.
//
// It is the "poison the status" shape: a foreign product on the same Stripe
// account can write any deposit id it likes into its own object's metadata, and
// before the attribution gate covered non-paying events that was enough to mark
// somebody's live purchase FAILED.
func paymentIntentFailedEventWithIntent(
	eventID, intentID, depositID, subjectID, binding string, amountMinor int64,
) []byte {
	meta := map[string]string{
		"tokamak_deposit_id":         depositID,
		"tokamak_billing_subject_id": subjectID,
	}
	if binding != "" {
		meta["tokamak_binding"] = binding
	}
	return eventEnvelope(eventID, "payment_intent.payment_failed", false, map[string]any{
		"id":       intentID,
		"object":   "payment_intent",
		"status":   "requires_payment_method",
		"amount":   amountMinor,
		"currency": "usd",
		"livemode": false,
		"metadata": meta,
		"last_payment_error": map[string]any{
			"code": "card_declined", "message": "Your card was declined.",
		},
	})
}

func paymentIntentSucceededEvent(eventID string, s *fakeSession, livemode bool, subjectID, depositID string) []byte {
	return eventEnvelope(eventID, "payment_intent.succeeded", livemode, map[string]any{
		"id":     s.PaymentIntentID,
		"object": "payment_intent",
		"status": "succeeded",
		// `amount_received`, not `amount`: the authoritative settled figure. Using
		// `amount` would let a partial capture pass an exact-equality check.
		"amount":          s.AmountTotal,
		"amount_received": s.AmountTotal,
		"currency":        strings.ToLower(s.Currency),
		"livemode":        livemode,
		"latest_charge":   s.ChargeID,
		"metadata": map[string]string{
			"tokamak_deposit_id":         depositID,
			"tokamak_billing_subject_id": subjectID,
		},
	})
}

func sessionEventObject(s *fakeSession, livemode bool) map[string]any {
	return map[string]any{
		"id":             s.ID,
		"object":         "checkout.session",
		"status":         s.Status,
		"payment_status": s.PaymentStatus,
		"amount_total":   s.AmountTotal,
		"currency":       strings.ToLower(s.Currency),
		"livemode":       livemode,
		"metadata":       s.Metadata,
		"customer":       s.CustomerID,
		// A bare id, which is how a webhook payload usually carries it: the
		// expansion of a webhook's objects is configured in the Stripe dashboard,
		// not by us.
		"payment_intent": s.PaymentIntentID,
	}
}

func eventEnvelope(eventID, eventType string, livemode bool, object map[string]any) []byte {
	body, err := json.Marshal(map[string]any{
		"id":     eventID,
		"object": "event",
		// An API version from a DIFFERENT release train than the SDK's, on
		// purpose. See checkoutCompletedEvent.
		"api_version": "2024-06-20.acacia",
		"created":     time.Now().Unix(),
		"livemode":    livemode,
		"type":        eventType,
		"data":        map[string]any{"object": object},
	})
	if err != nil {
		panic(err)
	}
	return body
}

// ── helpers ─────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// stripeError renders Stripe's error envelope, so the SDK's typed *stripe.Error
// path — and therefore the bridge's retryable/terminal classification — is
// actually exercised.
func (f *fakeStripe) stripeError(w http.ResponseWriter, status int, typ, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": typ, "code": code, "message": msg},
	})
}

func parseForm(body string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(body, "&") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		out[urlUnescape(k)] = urlUnescape(v)
	}
	return out
}

func urlUnescape(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func atoi64(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
