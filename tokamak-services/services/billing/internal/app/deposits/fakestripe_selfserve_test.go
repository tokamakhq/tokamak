package deposits_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The P2 half of the fake: PaymentIntents, SetupIntents and payment methods.
//
// Same rules as the checkout half. Every endpoint models EXACTLY the shape this
// service sends and reads, idempotency keys are honoured (and a reused key with a
// different body is refused), and every state change a real customer or bank
// would cause is a test CONTROL rather than something the fake does on its own.
//
// What it models that the checkout half does not:
//
//   - a CONFIRMED create can be DECLINED: Stripe answers 402 `card_error` with the
//     intent it created inside the error object. That shape is the whole reason
//     the bridge treats a decline as a result.
//   - a saved card can require authentication off-session
//     (`authentication_required`), which is a decline for a charge with no
//     customer present.

type fakePaymentIntent struct {
	ID              string
	ClientSecret    string
	Status          string
	CustomerID      string
	Amount          int64
	Currency        string
	Metadata        map[string]string
	PaymentMethodID string
	ChargeID        string
	BalanceTxnID    string
	ReceiptURL      string
	CardBrand       string
	CardLast4       string
	AmountRefunded  int64
	Disputed        bool
	Livemode        bool
	LastErrorCode   string
	LastErrorMsg    string
}

type fakeSetupIntent struct {
	ID              string
	ClientSecret    string
	Status          string
	CustomerID      string
	PaymentMethodID string
}

type fakeCard struct {
	ID         string
	CustomerID string
	Brand      string
	Last4      string
	ExpMonth   int64
	ExpYear    int64
	Created    int64
	// declineCode makes every confirmed charge against this card fail with the
	// given code (`card_declined`, `authentication_required`, …).
	declineCode string
}

// selfServeState is embedded in fakeStripe (see fakestripe_test.go) so the
// checkout half's mutex covers it.
type selfServeState struct {
	intentsByKey     map[string]*fakePaymentIntent
	intentsByID      map[string]*fakePaymentIntent
	setupByKey       map[string]*fakeSetupIntent
	setupByID        map[string]*fakeSetupIntent
	cardsByID        map[string]*fakeCard
	customerEmails   map[string]string
	customerDefaults map[string]string

	intentCreates int
	intentReads   int
	intentCancels int
	// failDetaches makes the next N detach calls answer a 500, the way an
	// outage would, without touching the card.
	failDetaches int
	setupCreates int
	cardLists    int
	cardDetaches int

	// intentHold / detachHold park the NEXT payment-intent create / card detach
	// at the fake until the test releases it: the deterministic stand-in for a
	// slow provider round trip. One-shot; armed with [fakeStripe.holdNext].
	intentHold *fakeHold
	detachHold *fakeHold
}

// fakeHold is one parked provider request. `arrived` is closed when the request
// reaches the fake; the request proceeds once `release` is closed.
type fakeHold struct {
	arrived chan struct{}
	release chan struct{}
}

// holdNext arms a one-shot hold on the next request of one kind. The hold is
// taken BEFORE the fake's mutex, so other requests keep being served while this
// one is parked — a slow provider delays one caller, not the whole provider.
func (f *fakeStripe) holdNext(slot **fakeHold) *fakeHold {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := &fakeHold{arrived: make(chan struct{}), release: make(chan struct{})}
	*slot = h
	return h
}

// park waits on an armed hold, if any. It must be called WITHOUT f.mu held.
func (f *fakeStripe) park(slot **fakeHold) {
	f.mu.Lock()
	h := *slot
	*slot = nil
	f.mu.Unlock()
	if h == nil {
		return
	}
	close(h.arrived)
	<-h.release
}

func newSelfServeState() selfServeState {
	return selfServeState{
		intentsByKey:     map[string]*fakePaymentIntent{},
		intentsByID:      map[string]*fakePaymentIntent{},
		setupByKey:       map[string]*fakeSetupIntent{},
		setupByID:        map[string]*fakeSetupIntent{},
		cardsByID:        map[string]*fakeCard{},
		customerEmails:   map[string]string{},
		customerDefaults: map[string]string{},
	}
}

// handleSelfServe dispatches the P2 endpoints. Returns false when the path is not
// one of them.
func (f *fakeStripe) handleSelfServe(w http.ResponseWriter, r *http.Request, key, body string) bool {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && p == "/v1/payment_intents":
		f.createIntent(w, key, body)
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/v1/payment_intents/") && strings.HasSuffix(p, "/cancel"):
		f.cancelIntent(w, strings.TrimSuffix(strings.TrimPrefix(p, "/v1/payment_intents/"), "/cancel"))
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1/payment_intents/"):
		f.readIntent(w, strings.TrimPrefix(p, "/v1/payment_intents/"))
	case r.Method == http.MethodPost && p == "/v1/setup_intents":
		f.createSetupIntent(w, key, body)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1/setup_intents/"):
		f.readSetupIntent(w, strings.TrimPrefix(p, "/v1/setup_intents/"))
	case r.Method == http.MethodGet && p == "/v1/payment_methods":
		f.listCards(w, r.URL.Query().Get("customer"))
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/v1/payment_methods/") && strings.HasSuffix(p, "/detach"):
		f.detachCard(w, strings.TrimSuffix(strings.TrimPrefix(p, "/v1/payment_methods/"), "/detach"))
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/v1/payment_methods/"):
		f.readCard(w, strings.TrimPrefix(p, "/v1/payment_methods/"))
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/v1/customers/"):
		f.updateCustomer(w, strings.TrimPrefix(p, "/v1/customers/"), body)
	default:
		return false
	}
	return true
}

func (f *fakeStripe) createIntent(w http.ResponseWriter, key, body string) {
	f.park(&f.intentHold)
	f.mu.Lock()
	defer f.mu.Unlock()
	if key == "" {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing",
			"this fake requires an Idempotency-Key on payment intent creation")
		return
	}
	if existing, ok := f.intentsByKey[key]; ok {
		if prior := f.bodyByKey[key]; prior != body {
			f.stripeError(w, http.StatusBadRequest, "idempotency_error", "idempotency_key_in_use",
				"the idempotency key was reused with different parameters")
			return
		}
		if existing.LastErrorCode != "" && existing.Status == "requires_payment_method" {
			// Stripe replays the ERROR for a declined confirm under the same key.
			f.cardError(w, existing)
			return
		}
		writeJSON(w, intentJSON(existing, false))
		return
	}
	form := parseForm(body)
	f.seq++
	pi := &fakePaymentIntent{
		ID:              fmt.Sprintf("pi_fake%03d", f.seq),
		ClientSecret:    fmt.Sprintf("pi_fake%03d_secret_%03d", f.seq, f.seq),
		Status:          "requires_payment_method",
		CustomerID:      form["customer"],
		Amount:          atoi64(form["amount"]),
		Currency:        strings.ToUpper(form["currency"]),
		Metadata:        map[string]string{},
		PaymentMethodID: form["payment_method"],
	}
	for k, v := range form {
		if strings.HasPrefix(k, "metadata[") && strings.HasSuffix(k, "]") {
			pi.Metadata[strings.TrimSuffix(strings.TrimPrefix(k, "metadata["), "]")] = v
		}
	}
	f.intentsByKey[key] = pi
	f.intentsByID[pi.ID] = pi
	f.bodyByKey[key] = body
	f.intentCreates++
	if f.dropNextIntentResponse {
		// The intent EXISTS and is keyed; the caller never learns its id — the
		// Elements twin of dropNextSessionResponse.
		f.dropNextIntentResponse = false
		f.stripeError(w, http.StatusInternalServerError, "api_error", "",
			"the fake created the payment intent and lost the response")
		return
	}

	if form["confirm"] == "true" {
		card := f.cardsByID[pi.PaymentMethodID]
		switch {
		case card == nil || card.CustomerID != pi.CustomerID:
			f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "resource_missing",
				"no such payment method on this customer: "+pi.PaymentMethodID)
			return
		case card.declineCode != "":
			pi.LastErrorCode = card.declineCode
			pi.LastErrorMsg = "the fake declined this card: " + card.declineCode
			f.cardError(w, pi)
			return
		default:
			f.settleIntent(pi, card)
		}
	}
	writeJSON(w, intentJSON(pi, false))
}

// cardError is Stripe's decline envelope: 402, type card_error, the intent
// inside. `decline_code` travels beside `code` for a card_declined.
func (f *fakeStripe) cardError(w http.ResponseWriter, pi *fakePaymentIntent) {
	code, decline := pi.LastErrorCode, ""
	if code != "authentication_required" {
		code, decline = "card_declined", pi.LastErrorCode
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	err := map[string]any{
		"type": "card_error", "code": code, "message": pi.LastErrorMsg,
		"payment_intent": intentJSON(pi, false),
	}
	if decline != "" {
		err["decline_code"] = decline
	}
	writeJSON(w, map[string]any{"error": err})
}

// settleIntent is what the bank does: the charge exists, the receipt exists.
func (f *fakeStripe) settleIntent(pi *fakePaymentIntent, card *fakeCard) {
	pi.Status = "succeeded"
	f.seq++
	pi.ChargeID = fmt.Sprintf("ch_fake%03d", f.seq)
	pi.BalanceTxnID = fmt.Sprintf("txn_fake%03d", f.seq)
	pi.ReceiptURL = "https://pay.stripe.test/receipts/" + pi.ChargeID
	if card != nil {
		pi.PaymentMethodID, pi.CardBrand, pi.CardLast4 = card.ID, card.Brand, card.Last4
	} else {
		pi.CardBrand, pi.CardLast4 = "visa", "4242"
	}
}

func (f *fakeStripe) readIntent(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intentReads++
	pi, ok := f.intentsByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "no such payment intent: "+id)
		return
	}
	writeJSON(w, intentJSON(pi, true))
}

func (f *fakeStripe) cancelIntent(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.intentCancels++
	pi, ok := f.intentsByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "no such payment intent: "+id)
		return
	}
	if pi.Status == "succeeded" {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "payment_intent_unexpected_state",
			"a succeeded intent cannot be canceled")
		return
	}
	pi.Status = "canceled"
	writeJSON(w, intentJSON(pi, true))
}

func intentJSON(pi *fakePaymentIntent, expand bool) map[string]any {
	out := map[string]any{
		"id":            pi.ID,
		"object":        "payment_intent",
		"client_secret": pi.ClientSecret,
		"status":        pi.Status,
		"amount":        pi.Amount,
		"currency":      strings.ToLower(pi.Currency),
		"customer":      pi.CustomerID,
		"livemode":      pi.Livemode,
		"metadata":      pi.Metadata,
	}
	if pi.Status == "succeeded" {
		out["amount_received"] = pi.Amount
	}
	if pi.PaymentMethodID != "" {
		out["payment_method"] = pi.PaymentMethodID
	}
	if pi.LastErrorCode != "" {
		out["last_payment_error"] = map[string]any{"code": pi.LastErrorCode, "message": pi.LastErrorMsg}
	}
	if pi.ChargeID == "" {
		return out
	}
	if !expand {
		out["latest_charge"] = pi.ChargeID
		return out
	}
	charge := map[string]any{
		"id": pi.ChargeID, "object": "charge", "created": 1700000000,
		"amount": pi.Amount, "amount_refunded": pi.AmountRefunded,
		"refunded": pi.AmountRefunded >= pi.Amount && pi.Amount > 0,
		"disputed": pi.Disputed, "receipt_url": pi.ReceiptURL,
		"payment_method_details": map[string]any{
			"type": "card",
			"card": map[string]any{"brand": pi.CardBrand, "last4": pi.CardLast4},
		},
	}
	if pi.BalanceTxnID != "" {
		charge["balance_transaction"] = map[string]any{"id": pi.BalanceTxnID, "object": "balance_transaction"}
	}
	out["latest_charge"] = charge
	return out
}

func (f *fakeStripe) createSetupIntent(w http.ResponseWriter, key, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key == "" {
		f.stripeError(w, http.StatusBadRequest, "invalid_request_error", "parameter_missing",
			"this fake requires an Idempotency-Key on setup intent creation")
		return
	}
	if existing, ok := f.setupByKey[key]; ok {
		writeJSON(w, setupIntentJSON(existing))
		return
	}
	form := parseForm(body)
	f.seq++
	si := &fakeSetupIntent{
		ID:           fmt.Sprintf("seti_fake%03d", f.seq),
		ClientSecret: fmt.Sprintf("seti_fake%03d_secret", f.seq),
		Status:       "requires_payment_method",
		CustomerID:   form["customer"],
	}
	f.setupByKey[key] = si
	f.setupByID[si.ID] = si
	f.setupCreates++
	writeJSON(w, setupIntentJSON(si))
}

func (f *fakeStripe) readSetupIntent(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	si, ok := f.setupByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "no such setup intent: "+id)
		return
	}
	writeJSON(w, setupIntentJSON(si))
}

func setupIntentJSON(si *fakeSetupIntent) map[string]any {
	out := map[string]any{
		"id": si.ID, "object": "setup_intent", "client_secret": si.ClientSecret,
		"status": si.Status, "customer": si.CustomerID, "livemode": false, "usage": "off_session",
	}
	if si.PaymentMethodID != "" {
		out["payment_method"] = si.PaymentMethodID
	}
	return out
}

func (f *fakeStripe) listCards(w http.ResponseWriter, customer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardLists++
	data := []map[string]any{}
	for _, c := range f.cardsByID {
		if c.CustomerID == customer && customer != "" {
			data = append(data, cardJSON(c))
		}
	}
	writeJSON(w, map[string]any{"object": "list", "data": data, "has_more": false, "url": "/v1/payment_methods"})
}

func (f *fakeStripe) readCard(w http.ResponseWriter, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.cardsByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "no such payment method: "+id)
		return
	}
	writeJSON(w, cardJSON(c))
}

func (f *fakeStripe) detachCard(w http.ResponseWriter, id string) {
	f.park(&f.detachHold)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cardDetaches++
	if f.failDetaches > 0 {
		f.failDetaches--
		f.stripeError(w, http.StatusInternalServerError, "api_error", "", "the fake is having an outage")
		return
	}
	c, ok := f.cardsByID[id]
	if !ok {
		f.stripeError(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "no such payment method: "+id)
		return
	}
	c.CustomerID = ""
	writeJSON(w, cardJSON(c))
}

func (f *fakeStripe) updateCustomer(w http.ResponseWriter, id, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	form := parseForm(body)
	if pm := form["invoice_settings[default_payment_method]"]; pm != "" {
		f.customerDefaults[id] = pm
	}
	writeJSON(w, map[string]any{"id": id, "object": "customer", "livemode": false,
		"email":            f.customerEmails[id],
		"invoice_settings": map[string]any{"default_payment_method": f.customerDefaults[id]}})
}

func cardJSON(c *fakeCard) map[string]any {
	out := map[string]any{
		"id": c.ID, "object": "payment_method", "type": "card", "livemode": false, "created": c.Created,
		"card": map[string]any{"brand": c.Brand, "last4": c.Last4, "exp_month": c.ExpMonth, "exp_year": c.ExpYear},
	}
	if c.CustomerID != "" {
		out["customer"] = c.CustomerID
	} else {
		out["customer"] = nil
	}
	return out
}

// ── test controls ───────────────────────────────────────────────────────────

// payIntent is the browser confirming an in-page purchase with a card the
// customer typed: the intent settles and a charge appears.
func (f *fakeStripe) setDropNextIntentResponse() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropNextIntentResponse = true
}

// intentForIdempotencyKey is the intent that exists at the provider under a
// key, whether or not the caller ever saw the response (what an operator finds
// in the dashboard by merchant order id).
func (f *fakeStripe) intentForIdempotencyKey(t *testing.T, key string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	pi := f.intentsByKey[key]
	if pi == nil {
		t.Fatalf("fake stripe: no payment intent under idempotency key %q", key)
	}
	return pi.ID
}

// plantUnpaidIntent is an intent that exists at the provider, unpaid, carrying
// the metadata and amount given — the object a second recovery attempt might
// find and offer.
func (f *fakeStripe) plantUnpaidIntent(metadata map[string]string, amountMinor int64, currency string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	meta := make(map[string]string, len(metadata))
	for k, v := range metadata {
		meta[k] = v
	}
	pi := &fakePaymentIntent{
		ID:           fmt.Sprintf("pi_planted%03d", f.seq),
		ClientSecret: fmt.Sprintf("pi_planted%03d_secret", f.seq),
		Status:       "requires_payment_method",
		Amount:       amountMinor,
		Currency:     strings.ToUpper(currency),
		Metadata:     meta,
	}
	f.intentsByID[pi.ID] = pi
	return pi.ID
}

func (f *fakeStripe) payIntent(intentID string) *fakePaymentIntent {
	f.mu.Lock()
	defer f.mu.Unlock()
	pi, ok := f.intentsByID[intentID]
	if !ok {
		f.t.Fatalf("fake stripe: no payment intent %s", intentID)
	}
	f.settleIntent(pi, nil)
	return pi
}

func (f *fakeStripe) intent(intentID string) *fakePaymentIntent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intentsByID[intentID]
}

// attachCard is the browser confirming a SetupIntent: the card is created and
// attached to the intent's customer, and the intent succeeds.
func (f *fakeStripe) attachCard(setupIntentID, brand, last4 string) *fakeCard {
	f.mu.Lock()
	defer f.mu.Unlock()
	si, ok := f.setupByID[setupIntentID]
	if !ok {
		f.t.Fatalf("fake stripe: no setup intent %s", setupIntentID)
	}
	f.seq++
	c := &fakeCard{
		ID: fmt.Sprintf("pm_fake%03d", f.seq), CustomerID: si.CustomerID,
		Brand: brand, Last4: last4, ExpMonth: 12, ExpYear: 2030, Created: 1700000000 + int64(f.seq),
	}
	f.cardsByID[c.ID] = c
	si.Status = "succeeded"
	si.PaymentMethodID = c.ID
	return c
}

// setDecline makes every confirmed charge against the card fail.
func (f *fakeStripe) setDecline(cardID, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.cardsByID[cardID]; c != nil {
		c.declineCode = code
	}
}

func (f *fakeStripe) customerEmail(customerID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.customerEmails[customerID]
}

func (f *fakeStripe) selfServeCounts() (intentCreates, intentReads, intentCancels, setupCreates, cardLists int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.intentCreates, f.intentReads, f.intentCancels, f.setupCreates, f.cardLists
}

// ── event payloads ──────────────────────────────────────────────────────────

func intentSucceededEvent(eventID string, pi *fakePaymentIntent) []byte {
	return eventEnvelope(eventID, "payment_intent.succeeded", false, map[string]any{
		"id": pi.ID, "object": "payment_intent", "status": pi.Status,
		"amount": pi.Amount, "amount_received": pi.Amount,
		"currency": strings.ToLower(pi.Currency), "livemode": false,
		"customer": pi.CustomerID, "latest_charge": pi.ChargeID, "metadata": pi.Metadata,
	})
}

func setupIntentSucceededEvent(eventID string, si *fakeSetupIntent) []byte {
	return eventEnvelope(eventID, "setup_intent.succeeded", false, map[string]any{
		"id": si.ID, "object": "setup_intent", "status": si.Status,
		"customer": si.CustomerID, "payment_method": si.PaymentMethodID, "livemode": false,
	})
}

func paymentMethodDetachedEvent(eventID, cardID string) []byte {
	return eventEnvelope(eventID, "payment_method.detached", false, map[string]any{
		"id": cardID, "object": "payment_method", "type": "card", "customer": nil, "livemode": false,
	})
}
