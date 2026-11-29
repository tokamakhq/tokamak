// Command fakestripe is a DEVELOPMENT-ONLY stand-in for the Stripe API,
// sufficient to drive the whole purchase, dispute and refund flow against a
// local stack.
//
// WHY IT EXISTS. The economic half of B3/B4a/B4b is proven by the DB-backed
// deposits suite, which drives an in-process fake over real PostgreSQL. That
// suite cannot exercise the HTTP surfaces a customer actually touches: the
// gateway's route policy, the delegation JWT, the checkout callback's binding
// token, the webhook's signature verification, the balance the web app reads.
// This binary is what closes that gap on a developer's machine, by answering
// the nine Stripe calls stripegw makes.
//
// IT IS NOT A STRIPE SIMULATOR. It implements the fields this codebase reads
// and nothing else, and it is deliberately not wired into any compose file or
// Makefile target that a deployment uses. Point a TEST-BAND billing service at
// it with TOKAMAK_BILLING_STRIPE_BASE_URL; stripegw refuses that variable on
// the live band, so it cannot be turned on in production by configuration.
//
//	go run ./scripts/dev/fakestripe -addr :12111 -webhook-secret whsec_...
//
// Beyond the Stripe surface it exposes control endpoints, because the flows
// under test need a provider that can be told what happened:
//
//	POST /_control/pay?session=cs_...         mark a session paid, emit
//	                                          payment_intent.succeeded and
//	                                          checkout.session.completed
//	POST /_control/dispute?charge=ch_...      open a dispute, emit
//	                                          charge.dispute.created
//	POST /_control/external-refund?charge=... refund outside our own saga,
//	                                          emit charge.refunded
//	POST /_control/confirm?intent=pi_|seti_   succeed an intent (the customer
//	          [&payment_method=pm_]           completed 3DS), emit
//	                                          payment_intent.succeeded or
//	                                          setup_intent.succeeded
//	POST /_control/decline?intent=pi_         fail it with card_declined, emit
//	                                          payment_intent.payment_failed
//	POST /_control/decline?pm=pm_             script a saved card to decline on
//	                                          every later confirm
//	POST /_control/require-action?intent=pi_  park it in requires_action, emit
//	                                          payment_intent.requires_action
//	POST /_control/require-action?pm=pm_      script a saved card to need 3DS
//	GET  /_control/state                      everything the fake holds
//
// Each one signs its webhook the way Stripe does (t=…,v1=HMAC-SHA256 of
// "t.payload") and POSTs it to -webhook-url, so the receiving service's
// signature check is exercised rather than bypassed.
//
// The Elements-shaped surface (setup intents, payment intents, payment methods,
// customer updates) lives in intents.go, its control endpoints and browser
// pages in control.go; the browser legs are /pay/<session>, /setup/<setup_intent>
// and /receipts/<charge>.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// card is the slice of a card Stripe exposes on payment methods and charges.
type card struct {
	Brand    string
	Last4    string
	ExpMonth int64
	ExpYear  int64
}

// defaultCard stands in wherever a charge exists without a payment method of
// its own — a hosted-checkout payment, where the fake never saw a card.
var defaultCard = card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: 2034}

type charge struct {
	ID            string
	IntentID      string
	SessionID     string
	AmountMinor   int64
	RefundedMinor int64
	Currency      string
	Disputed      bool
	BalanceTxnID  string
	CustomerID    string
	// Status is succeeded or failed: a declined confirm mints a FAILED charge,
	// as Stripe does, and the intent's latest_charge points at it.
	Status          string
	FailureCode     string
	FailureMessage  string
	PaymentMethodID string
	Card            card
	Description     string
	Created         int64
}

type session struct {
	ID            string
	URL           string
	Status        string // open | complete | expired
	PaymentStatus string // unpaid | paid | no_payment_required
	AmountMinor   int64
	Currency      string
	CustomerID    string
	IntentID      string
	ChargeID      string
	ExpiresAt     int64
	Metadata      map[string]string
	// IntentMetadata is payment_intent_data[metadata], which Stripe copies onto
	// the payment intent the session creates; the payment_intent.succeeded event
	// for a checkout payment carries THIS map, not the session's.
	IntentMetadata map[string]string
	SuccessURL     string
	CancelURL      string
}

type customer struct {
	ID                     string
	Email                  string
	Name                   string
	DefaultPaymentMethodID string
	Metadata               map[string]string
	Created                int64
}

// Scripts a payment method can carry. Stripe's test card numbers decide the
// outcome of every confirm that uses them; the fake keeps that on the method.
const (
	scriptDecline       = "decline"
	scriptRequireAction = "require_action"
)

type paymentMethod struct {
	ID         string
	Card       card
	CustomerID string // "" until attached, and again after detach
	Detached   bool   // a detached method can be read but never re-attached
	Script     string // "" | scriptDecline | scriptRequireAction
	Created    int64
}

type setupIntent struct {
	ID                 string
	ClientSecret       string
	Status             string // requires_payment_method | requires_confirmation | requires_action | succeeded
	CustomerID         string
	Usage              string
	PaymentMethodID    string
	PaymentMethodTypes []string
	Metadata           map[string]string
	LastSetupError     map[string]any
	NextAction         map[string]any
	Created            int64
}

type paymentIntent struct {
	ID                 string
	ClientSecret       string
	Status             string // requires_payment_method | requires_confirmation | requires_action | succeeded
	AmountMinor        int64
	Currency           string
	CustomerID         string
	PaymentMethodID    string
	ChargeID           string // latest_charge
	Description        string
	SetupFutureUsage   string
	OffSession         bool
	PaymentMethodTypes []string
	Metadata           map[string]string
	LastPaymentError   map[string]any
	NextAction         map[string]any
	SessionID          string // set when a checkout session minted it
	Created            int64
}

type refund struct {
	ID          string
	ChargeID    string
	AmountMinor int64
	Currency    string
	Status      string
	Metadata    map[string]string
	Created     int64
}

type dispute struct {
	ID          string
	ChargeID    string
	AmountMinor int64
	Currency    string
	Status      string
	Reason      string
	Created     int64
}

type server struct {
	mu sync.Mutex

	sessions       map[string]*session
	charges        map[string]*charge
	refunds        map[string]*refund
	disputes       map[string]*dispute
	customers      map[string]*customer
	paymentMethods map[string]*paymentMethod
	setupIntents   map[string]*setupIntent
	paymentIntents map[string]*paymentIntent

	// idempotency remembers a create's answer under its key, the way Stripe
	// does for about 24 hours. The persisted-request machinery in B3/B4b exists
	// for exactly this behaviour, so a fake without it would let a broken
	// re-drive pass.
	idem map[string]idemEntry

	seq           int
	webhookURL    string
	webhookSecret string
	livemode      bool
	// publicURL is the origin a BROWSER can reach this fake on. Checkout sessions
	// carry `url` pointing at /pay/<session> under it, so a web app that follows
	// the redirect lands on a page that can pay or cancel — the browser leg of
	// the flow, which the _control endpoints alone cannot exercise.
	publicURL string
	// nonce makes every id this process mints distinct from those of a previous
	// run. Stripe ids are globally unique; a counter that restarts at 1 is not,
	// and billing's UNIQUE(stripe_checkout_session_id) turns the collision into
	// a 500 on the next purchase after a fake restart.
	// See newNonce for why it carries nanoseconds and random bytes.
	nonce string
}

// envOr gives each flag a default from the environment, for deployments that set
// env but not args (the developer template's common chart has no args). An
// explicit flag still wins.
func envOr(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func main() {
	// LOOPBACK BY DEFAULT. /_control/* has no authentication — it forces sessions
	// to succeed and mints signed webhooks that credit wallets — so a binary that
	// listened on every interface out of the box exposed that surface to the
	// network on any shared dev box. Compose overrides this to ":12111" inside the
	// container, where the port mapping (127.0.0.1:12111:12111) is the boundary.
	addr := flag.String("addr", envOr("FAKESTRIPE_ADDR", "127.0.0.1:12111"), "listen address (loopback by default; the control surface is unauthenticated)")
	webhookURL := flag.String("webhook-url", envOr("FAKESTRIPE_WEBHOOK_URL", ""), "where to POST signed events (empty = do not deliver)")
	webhookSecret := flag.String("webhook-secret", envOr("FAKESTRIPE_WEBHOOK_SECRET", ""), "the whsec_… the receiver verifies against")
	livemode := flag.Bool("livemode", false, "report objects as livemode (for band-mismatch testing)")
	publicURL := flag.String("public-url", envOr("FAKESTRIPE_PUBLIC_URL", "http://localhost:12111"), "browser-reachable origin used in checkout session URLs")
	flag.Parse()

	s := newServer(*webhookURL, *webhookSecret, *publicURL, *livemode)
	log.Printf("fakestripe listening on %s (webhook -> %q, livemode=%v)", *addr, *webhookURL, *livemode)
	srv := &http.Server{Addr: *addr, Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func newServer(webhookURL, webhookSecret, publicURL string, livemode bool) *server {
	return &server{
		sessions:       map[string]*session{},
		charges:        map[string]*charge{},
		refunds:        map[string]*refund{},
		disputes:       map[string]*dispute{},
		customers:      map[string]*customer{},
		paymentMethods: map[string]*paymentMethod{},
		setupIntents:   map[string]*setupIntent{},
		paymentIntents: map[string]*paymentIntent{},
		idem:           map[string]idemEntry{},
		webhookURL:     webhookURL,
		webhookSecret:  webhookSecret,
		livemode:       livemode,
		publicURL:      strings.TrimRight(publicURL, "/"),
		nonce:          newNonce(),
	}
}

// newNonce is twelve lowercase hex characters: the low 24 bits of the wall
// clock in NANOseconds, then three random bytes. The first cut used whole
// seconds, which let a fast restart mint the same ids as the run it replaced —
// the very collision the nonce exists to prevent.
func newNonce() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%06x%s", time.Now().UnixNano()&0xffffff, hex.EncodeToString(b[:]))
}

// routes wires the whole surface. The checkout-era handlers dispatch on the
// path themselves; the Elements-era ones in intents.go use method patterns.
func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/customers", s.createCustomer)
	mux.HandleFunc("GET /v1/customers/{id}", s.retrieveCustomer)
	mux.HandleFunc("POST /v1/customers/{id}", s.updateCustomer)
	mux.HandleFunc("/v1/checkout/sessions", s.checkoutSessions)
	mux.HandleFunc("/v1/checkout/sessions/", s.retrieveSession)
	mux.HandleFunc("/v1/charges/", s.retrieveCharge)
	mux.HandleFunc("/v1/refunds", s.refundsCollection)
	mux.HandleFunc("/v1/refunds/", s.retrieveRefund)
	mux.HandleFunc("/v1/disputes", s.listDisputes)
	mux.HandleFunc("/v1/disputes/", s.retrieveDispute)
	mux.HandleFunc("POST /v1/setup_intents", s.createSetupIntent)
	mux.HandleFunc("GET /v1/setup_intents/{id}", s.retrieveSetupIntent)
	mux.HandleFunc("POST /v1/setup_intents/{id}/confirm", s.confirmSetupIntent)
	mux.HandleFunc("POST /v1/payment_intents", s.createPaymentIntent)
	mux.HandleFunc("GET /v1/payment_intents/{id}", s.retrievePaymentIntent)
	mux.HandleFunc("POST /v1/payment_intents/{id}/confirm", s.confirmPaymentIntent)
	mux.HandleFunc("POST /v1/payment_methods", s.createPaymentMethod)
	mux.HandleFunc("GET /v1/payment_methods", s.listPaymentMethods)
	mux.HandleFunc("GET /v1/payment_methods/{id}", s.retrievePaymentMethod)
	mux.HandleFunc("POST /v1/payment_methods/{id}/attach", s.attachPaymentMethod)
	mux.HandleFunc("POST /v1/payment_methods/{id}/detach", s.detachPaymentMethod)
	mux.HandleFunc("/_control/pay", s.controlPay)
	mux.HandleFunc("/_control/dispute", s.controlDispute)
	mux.HandleFunc("/_control/external-refund", s.controlExternalRefund)
	mux.HandleFunc("/_control/confirm", s.controlConfirm)
	mux.HandleFunc("/_control/decline", s.controlDecline)
	mux.HandleFunc("/_control/require-action", s.controlRequireAction)
	mux.HandleFunc("/_control/state", s.controlState)
	// The browser legs: the page a checkout session's `url` points at, the page
	// a setup intent's hosted flow lands on, and the receipt a charge links to.
	mux.HandleFunc("/pay/", s.payPage)
	mux.HandleFunc("/setup/", s.setupPage)
	mux.HandleFunc("GET /receipts/{id}", s.receiptPage)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return withCORS(mux)
}

// ── Stripe surface ─────────────────────────────────────────────────────────

func (s *server) createCustomer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.fail(w, 405, "invalid_request_error", "", "method not allowed")
		return
	}
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	s.seq++
	c := &customer{
		ID: fmt.Sprintf("cus_fake%s%04d", s.nonce, s.seq), Email: form.Get("email"),
		Name: form.Get("name"), Metadata: metadataFromForm(form), Created: time.Now().Unix(),
	}
	s.customers[c.ID] = c
	out := s.customerJSON(c)
	s.remember(r, out)
	writeJSON(w, out)
}

func (s *server) checkoutSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.fail(w, 405, "invalid_request_error", "", "method not allowed")
		return
	}
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	// The amount arrives as a line item; this fake reads the one shape the
	// gateway sends (price_data with a unit_amount).
	amount, _ := strconv.ParseInt(firstNonEmpty(
		form.Get("line_items[0][price_data][unit_amount]"),
		form.Get("amount_total"),
	), 10, 64)
	currency := strings.ToUpper(firstNonEmpty(
		form.Get("line_items[0][price_data][currency]"), form.Get("currency"), "usd"))
	if amount <= 0 {
		s.fail(w, 400, "invalid_request_error", "", "a checkout session needs a positive unit_amount")
		return
	}
	s.seq++
	n := s.seq
	sess := &session{
		ID:             fmt.Sprintf("cs_fake%s%04d", s.nonce, n),
		Status:         "open",
		PaymentStatus:  "unpaid",
		AmountMinor:    amount,
		Currency:       currency,
		CustomerID:     form.Get("customer"),
		IntentID:       fmt.Sprintf("pi_fake%s%04d", s.nonce, n),
		ExpiresAt:      time.Now().Add(time.Hour).Unix(),
		Metadata:       metadataFromForm(form),
		IntentMetadata: metadataFromFormPrefix(form, "payment_intent_data[metadata]["),
	}
	sess.URL = fmt.Sprintf("%s/pay/%s", s.publicURL, sess.ID)
	sess.SuccessURL = form.Get("success_url")
	sess.CancelURL = form.Get("cancel_url")
	s.sessions[sess.ID] = sess
	out := s.sessionJSON(sess, nil)
	s.remember(r, out)
	writeJSON(w, out)
}

func (s *server) retrieveSession(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/")
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such checkout session: "+id)
		return
	}
	writeJSON(w, s.sessionJSON(sess, expandOf(r, nil)))
}

func (s *server) retrieveCharge(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/charges/")
	s.mu.Lock()
	defer s.mu.Unlock()
	ch := s.charges[id]
	if ch == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such charge: "+id)
		return
	}
	writeJSON(w, s.chargeJSON(ch, expandOf(r, nil)))
}

func (s *server) refundsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.createRefund(w, r)
	case http.MethodGet:
		s.listRefunds(w, r)
	default:
		s.fail(w, 405, "invalid_request_error", "", "method not allowed")
	}
}

func (s *server) createRefund(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	chargeID := form.Get("charge")
	if chargeID == "" {
		for _, ch := range s.charges {
			if ch.IntentID == form.Get("payment_intent") {
				chargeID = ch.ID
				break
			}
		}
	}
	ch := s.charges[chargeID]
	if ch == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such charge: "+chargeID)
		return
	}
	amount, err := strconv.ParseInt(form.Get("amount"), 10, 64)
	if err != nil || amount <= 0 {
		s.fail(w, 400, "invalid_request_error", "", "a refund needs an explicit positive amount")
		return
	}
	if ch.RefundedMinor >= ch.AmountMinor {
		// Stripe's own answer, and NOT stored under the idempotency key: the
		// saga's convergence path depends on being able to ask again after
		// adopting the refund that already exists.
		s.fail(w, 400, "invalid_request_error", "charge_already_refunded",
			"the charge has already been refunded")
		return
	}
	s.seq++
	ref := &refund{
		ID: fmt.Sprintf("re_fake%s%04d", s.nonce, s.seq), ChargeID: ch.ID,
		AmountMinor: amount, Currency: ch.Currency, Status: "succeeded",
		Metadata: metadataFromForm(form), Created: time.Now().Unix(),
	}
	ch.RefundedMinor += amount
	s.refunds[ref.ID] = ref
	out := s.refundJSON(ref, true)
	s.remember(r, out)
	writeJSON(w, out)
}

func (s *server) listRefunds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	data := []any{}
	for _, ref := range s.refunds {
		if c := q.Get("charge"); c != "" && ref.ChargeID != c {
			continue
		}
		data = append(data, s.refundJSON(ref, false))
	}
	writeJSON(w, map[string]any{
		"object": "list", "url": "/v1/refunds", "has_more": false, "data": data,
	})
}

func (s *server) retrieveRefund(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/refunds/")
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.refunds[id]
	if ref == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such refund: "+id)
		return
	}
	writeJSON(w, s.refundJSON(ref, true))
}

func (s *server) listDisputes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	data := []any{}
	for _, d := range s.disputes {
		if c := q.Get("charge"); c != "" && d.ChargeID != c {
			continue
		}
		data = append(data, s.disputeJSON(d))
	}
	writeJSON(w, map[string]any{
		"object": "list", "url": "/v1/disputes", "has_more": false, "data": data,
	})
}

func (s *server) retrieveDispute(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/disputes/")
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.disputes[id]
	if d == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such dispute: "+id)
		return
	}
	writeJSON(w, s.disputeJSON(d))
}

// ── control surface ────────────────────────────────────────────────────────

func (s *server) controlPay(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("session")
	events, ok := s.markPaid(id)
	if !ok {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such session: "+id)
		return
	}
	writeJSON(w, s.deliverAll(events))
}

// markPaid completes a session, minting its charge and payment intent on first
// payment, and returns the events to deliver: payment_intent.succeeded then
// checkout.session.completed, the order Stripe produces them in. Paying twice
// returns the SAME event shapes for the same charge — which is exactly the
// redelivery the receiver must dedupe.
func (s *server) markPaid(id string) ([]map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil {
		return nil, false
	}
	pi := s.paymentIntents[sess.IntentID]
	if pi == nil {
		// Stripe creates the session's payment intent lazily; the fake mints it
		// here, at the moment it becomes observable, carrying the metadata the
		// gateway put in payment_intent_data.
		pi = &paymentIntent{
			ID: sess.IntentID, ClientSecret: sess.IntentID + "_secret_" + s.nonce,
			Status: "requires_payment_method", AmountMinor: sess.AmountMinor, Currency: sess.Currency,
			CustomerID: sess.CustomerID, PaymentMethodTypes: []string{"card"},
			Metadata: sess.IntentMetadata, SessionID: sess.ID, Created: time.Now().Unix(),
		}
		s.paymentIntents[pi.ID] = pi
	}
	if sess.ChargeID == "" {
		ch := s.mintCharge(pi, nil, "")
		sess.ChargeID = ch.ID
	}
	pi.Status = "succeeded"
	sess.Status = "complete"
	sess.PaymentStatus = "paid"
	return []map[string]any{
		s.eventJSON("payment_intent.succeeded", s.paymentIntentJSON(pi, nil)),
		s.eventJSON("checkout.session.completed", s.sessionJSON(sess, nil)),
	}, true
}

// deliverAll delivers events in order. The LAST one is the primary result —
// callers that existed before payment intents were modelled read
// `webhook_status` off the checkout.session.completed delivery — and the
// earlier ones ride along under `also`.
func (s *server) deliverAll(events []map[string]any) map[string]any {
	also := []any{}
	for _, ev := range events[:len(events)-1] {
		also = append(also, s.deliver(ev))
	}
	out := s.deliver(events[len(events)-1])
	if len(also) > 0 {
		out["also"] = also
	}
	return out
}

// payPage is the browser leg: GET renders a page with Pay and Cancel; POST
// .../confirm pays (delivering the signed webhook FIRST, so the return leg
// races the inbox the way it does with Stripe) and redirects to success_url;
// POST .../cancel redirects to cancel_url. Nothing here is a Stripe API shape;
// it is the minimum a web app needs to walk the purchase without a card.
//
// Both redirects go through safeReturnURL, as the setup page's return_url does:
// success_url and cancel_url arrive on the session from whoever created it,
// and a browser redirect to a scheme like javascript: or to a bare path is not
// something the fake should be the one place in the tree willing to issue.
func (s *server) payPage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/pay/")
	id, action, _ := strings.Cut(rest, "/")
	s.mu.Lock()
	sess := s.sessions[id]
	s.mu.Unlock()
	if sess == nil {
		http.Error(w, "no such checkout session: "+id, http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodGet && action == "":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Escaped like its siblings (setupPage, receiptPage). The id is minted here
		// and cannot carry markup today; the pattern is what gets copied.
		fmt.Fprintf(w, payPageHTML, html.EscapeString(sess.ID), float64(sess.AmountMinor)/100,
			html.EscapeString(strings.ToUpper(sess.Currency)), html.EscapeString(sess.ID), html.EscapeString(sess.ID))
	case r.Method == http.MethodPost && action == "confirm":
		// The lookup above released the lock before markPaid took it again, so
		// the session can have been swept in between; a nil event list would send
		// deliverAll indexing an empty slice. Same answer as _control/pay: 404.
		events, ok := s.markPaid(id)
		if !ok {
			http.Error(w, "no such checkout session: "+id, http.StatusNotFound)
			return
		}
		res := s.deliverAll(events)
		log.Printf("fakestripe: browser paid %s -> webhook %v", id, res["webhook_status"])
		if sess.SuccessURL == "" {
			writeJSON(w, res)
			return
		}
		// Stripe substitutes the literal template {CHECKOUT_SESSION_ID} in
		// success_url with the session id; the return leg's capability check
		// reads that query parameter, so the fake must do the same.
		u, ok := safeReturnURL(strings.ReplaceAll(sess.SuccessURL, "{CHECKOUT_SESSION_ID}", sess.ID))
		if !ok {
			http.Error(w, "bad success_url: an absolute http(s) URL is required", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, u.String(), http.StatusSeeOther)
	case r.Method == http.MethodPost && action == "cancel":
		s.mu.Lock()
		if sess.Status == "open" {
			sess.Status = "expired"
		}
		s.mu.Unlock()
		if sess.CancelURL == "" {
			writeJSON(w, map[string]any{"cancelled": true})
			return
		}
		u, ok := safeReturnURL(sess.CancelURL)
		if !ok {
			http.Error(w, "bad cancel_url: an absolute http(s) URL is required", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, u.String(), http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

const payPageHTML = `<!doctype html><html><head><meta charset="utf-8"><title>fakestripe checkout</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#222}
button{font:inherit;padding:.6rem 1.2rem;border-radius:.4rem;border:1px solid #888;cursor:pointer}
button.pay{background:#635bff;color:#fff;border-color:#635bff}</style></head><body>
<h1>fakestripe</h1><p>This is a development stand-in for Stripe Checkout. No card is involved.</p>
<p>Session <code>%s</code></p><p><strong>Total: %.2f %s</strong></p>
<form method="post" action="/pay/%s/confirm" style="display:inline"><button class="pay" id="fakestripe-pay">Pay</button></form>
<form method="post" action="/pay/%s/cancel" style="display:inline;margin-left:.5rem"><button id="fakestripe-cancel">Cancel</button></form>
</body></html>`

func (s *server) controlDispute(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("charge")
	s.mu.Lock()
	ch := s.charges[id]
	if ch == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such charge: "+id)
		return
	}
	ch.Disputed = true
	s.seq++
	d := &dispute{
		ID: fmt.Sprintf("dp_fake%s%04d", s.nonce, s.seq), ChargeID: ch.ID,
		AmountMinor: ch.AmountMinor, Currency: ch.Currency,
		Status: "needs_response", Reason: "fraudulent", Created: time.Now().Unix(),
	}
	s.disputes[d.ID] = d
	event := s.eventJSON("charge.dispute.created", s.disputeJSON(d))
	s.mu.Unlock()
	writeJSON(w, s.deliver(event))
}

func (s *server) controlExternalRefund(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("charge")
	s.mu.Lock()
	ch := s.charges[id]
	if ch == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such charge: "+id)
		return
	}
	amount := ch.AmountMinor - ch.RefundedMinor
	if v := r.URL.Query().Get("amount"); v != "" {
		amount, _ = strconv.ParseInt(v, 10, 64)
	}
	if amount <= 0 {
		// A real provider does not create a zero-amount refund on a fully
		// refunded charge; it refuses. The fake used to compute the remainder and
		// create a $0 object, which is a shape no receiver should have to accept.
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_request_error", "charge_already_refunded",
			"the charge has nothing left to refund")
		return
	}
	s.seq++
	// NO metadata, deliberately: an operator's dashboard refund carries none of
	// our tags, which is what makes it externally-attributed.
	ref := &refund{
		ID: fmt.Sprintf("re_ext%04d", s.seq), ChargeID: ch.ID,
		AmountMinor: amount, Currency: ch.Currency, Status: "succeeded",
		Created: time.Now().Unix(),
	}
	ch.RefundedMinor += amount
	s.refunds[ref.ID] = ref
	event := s.eventJSON("charge.refunded", s.chargeJSON(ch, []string{"refunds"}))
	s.mu.Unlock()
	writeJSON(w, s.deliver(event))
}

func (s *server) controlState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sessions := []any{}
	for _, sess := range s.sessions {
		sessions = append(sessions, map[string]any{
			"id": sess.ID, "status": sess.Status, "payment_status": sess.PaymentStatus,
			"charge": sess.ChargeID, "amount_total": sess.AmountMinor, "metadata": sess.Metadata,
		})
	}
	charges := []any{}
	for _, ch := range s.charges {
		charges = append(charges, map[string]any{
			"id": ch.ID, "amount": ch.AmountMinor, "amount_refunded": ch.RefundedMinor,
			"disputed": ch.Disputed, "status": ch.Status, "payment_intent": ch.IntentID,
			"payment_method": ch.PaymentMethodID,
		})
	}
	customers := []any{}
	for _, c := range s.customers {
		customers = append(customers, s.customerJSON(c))
	}
	paymentMethods := []any{}
	for _, pm := range s.paymentMethods {
		j := s.paymentMethodJSON(pm)
		j["detached"], j["script"] = pm.Detached, pm.Script
		paymentMethods = append(paymentMethods, j)
	}
	setupIntents := []any{}
	for _, si := range s.setupIntents {
		setupIntents = append(setupIntents, s.setupIntentJSON(si, nil))
	}
	paymentIntents := []any{}
	for _, pi := range s.paymentIntents {
		paymentIntents = append(paymentIntents, s.paymentIntentJSON(pi, nil))
	}
	writeJSON(w, map[string]any{
		"sessions": sessions, "charges": charges, "customers": customers,
		"payment_methods": paymentMethods, "setup_intents": setupIntents,
		"payment_intents": paymentIntents,
	})
}
