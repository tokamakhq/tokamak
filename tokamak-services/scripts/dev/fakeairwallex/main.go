// Command fakeairwallex is a DEVELOPMENT-ONLY stand-in for the Airwallex
// Payment Acceptance API, sufficient to drive the whole purchase, saved-card,
// dispute and refund flow against a local stack — the Airwallex half of the
// provider matrix scripts/dev/fakestripe covers for Stripe.
//
// WHY IT EXISTS. The economic half of the multi-provider plan is proven by the
// DB-backed deposits suite over an in-process fake. That suite cannot exercise
// the HTTP surfaces a customer touches: the gateway's route policy for
// /v1/billing/webhooks/airwallex, the HMAC over x-timestamp ‖ body, the boot
// login, the request_id idempotency, the config route's providers map. This
// binary closes that gap by answering the Airwallex calls airwallexgw makes.
//
// IT IS NOT AN AIRWALLEX SIMULATOR. It implements the fields this codebase
// reads and nothing else, and it is wired only into compose.billing-dev.yml.
// Point a TEST-BAND billing service at it with TOKAMAK_BILLING_AIRWALLEX_BASE_URL
// (env demo); airwallexgw refuses that variable on the live band, so it cannot
// be turned on in production by configuration.
//
//	go run ./scripts/dev/fakeairwallex -addr :12112 -webhook-secret ...
//
// Beyond the API it exposes control endpoints, because the flows under test
// need a provider that can be told what happened:
//
//	POST /_control/pay?intent=int_…              the customer paid in the drop-in:
//	          [&consent=cst_…][&card=4242…]      attempt SETTLED, intent SUCCEEDED,
//	                                             emit payment_intent.succeeded
//	POST /_control/decline?intent=int_…          the attempt failed: intent back to
//	                                             REQUIRES_PAYMENT_METHOD, emit
//	                                             payment_attempt.failed_to_process
//	                                             and payment_intent.payment_failed
//	POST /_control/require-action?intent=int_…   park it in REQUIRES_CUSTOMER_ACTION
//	POST /_control/verify?consent=cst_…          the customer verified the consent
//	          [&card=4242…]                      in the drop-in: VERIFIED, emit
//	                                             payment_consent.verified
//	POST /_control/decline?consent=cst_…         script a consent to decline every
//	                                             later merchant-triggered confirm
//	POST /_control/require-action?consent=cst_…  script a consent to need 3DS
//	POST /_control/pause?consent=cst_…           PAUSED (present, not chargeable)
//	POST /_control/dispute?intent=int_…          open a dispute, default stage
//	          [&stage=&status=]                  CHARGEBACK / REQUIRES_RESPONSE,
//	                                             emit payment_dispute.<status>
//	POST /_control/dispute-move?dispute=dsp_…    move it (stage/status), emit
//	          &stage=&status=                    payment_dispute.<status>
//	POST /_control/external-refund?attempt=att_… refund outside our own saga,
//	          [&amount=10.00]                    SUCCEEDED, emit refund.succeeded
//	POST /_control/settle-refunds                settle every RECEIVED refund now
//	POST /_control/outage?login=503|0            make the login fail (MP-12 demo)
//	GET  /_control/state                         everything the fake holds
//
// Each one signs its webhook the way Airwallex does — x-signature is the hex
// HMAC-SHA256 of x-timestamp ‖ raw body under the subscription secret — and
// POSTs it to -webhook-url, so the receiver's verification is exercised rather
// than bypassed. Objects carry no livemode; the fake is the demo environment.
//
// The browser leg is /pay/<intent>: the page a web stub adapter lands on in
// place of the Airwallex drop-in, with a Pay and a Fail button.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type card struct {
	Brand, Last4, ExpMonth, ExpYear string
}

type customer struct {
	ID                 string
	MerchantCustomerID string
	Email              string
	Metadata           map[string]string
	Created            time.Time
}

type intent struct {
	ID              string
	RequestID       string
	AmountMinor     int64
	CapturedMinor   int64
	Currency        string
	MerchantOrderID string
	CustomerID      string
	Status          string
	ClientSecret    string
	ReturnURL       string
	Metadata        map[string]string
	Attempts        []string
	LastError       *apiError
	Created         time.Time
	Updated         time.Time
	CancelledAt     *time.Time
}

type attempt struct {
	ID            string
	IntentID      string
	Status        string
	AmountMinor   int64
	CapturedMinor int64
	RefundedMinor int64
	Currency      string
	ConsentID     string
	Card          card
	FailureCode   string
	FailureReason string
	Created       time.Time
}

type consent struct {
	ID              string
	CustomerID      string
	Status          string
	Metadata        map[string]string
	Card            card
	PaymentMethodID string
	// Script decides what a merchant-triggered confirm does with this consent:
	// "" succeeds, "decline" fails the attempt, "require_action" demands 3DS.
	Script  string
	Created time.Time
}

type refund struct {
	ID          string
	RequestID   string
	IntentID    string
	AttemptID   string
	AmountMinor int64
	Currency    string
	Status      string
	Reason      string
	Metadata    map[string]string
	Created     time.Time
}

type dispute struct {
	ID          string
	IntentID    string
	AttemptID   string
	Stage       string
	Status      string
	Reason      string
	AmountMinor int64
	Currency    string
	Created     time.Time
	Updated     time.Time
	DueAt       time.Time
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Source  string `json:"source,omitempty"`
}

type server struct {
	mu sync.Mutex

	customers map[string]*customer
	intents   map[string]*intent
	attempts  map[string]*attempt
	consents  map[string]*consent
	refunds   map[string]*refund
	disputes  map[string]*dispute
	// idem remembers a create's answer under (path, request_id). The persisted
	// request machinery in the service exists for exactly this behaviour, so a
	// fake without it would let a broken re-drive pass.
	idem   map[string]idemEntry
	tokens map[string]time.Time

	seq           int
	clientID      string
	apiKey        string
	webhookURL    string
	webhookSecret string
	publicURL     string
	settleDelay   time.Duration
	loginStatus   int
	nonce         string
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
	// LOOPBACK BY DEFAULT: /_control/* has no authentication. Compose overrides
	// this to ":12112" inside the container, where the port mapping
	// (127.0.0.1:12112:12112) is the boundary.
	addr := flag.String("addr", envOr("FAKEAIRWALLEX_ADDR", "127.0.0.1:12112"), "listen address (loopback by default; the control surface is unauthenticated)")
	clientID := flag.String("client-id", envOr("FAKEAIRWALLEX_CLIENT_ID", ""), "the x-client-id the login must present (empty = any non-empty)")
	apiKey := flag.String("api-key", envOr("FAKEAIRWALLEX_API_KEY", ""), "the x-api-key the login must present (empty = any non-empty)")
	webhookURL := flag.String("webhook-url", envOr("FAKEAIRWALLEX_WEBHOOK_URL", ""), "where to POST signed events (empty = do not deliver)")
	webhookSecret := flag.String("webhook-secret", envOr("FAKEAIRWALLEX_WEBHOOK_SECRET", ""), "the HMAC secret the receiver verifies against")
	publicURL := flag.String("public-url", envOr("FAKEAIRWALLEX_PUBLIC_URL", "http://localhost:12112"), "browser-reachable origin used by the /pay page")
	settleDelay := flag.Duration("refund-settle-delay", time.Second, "how long a refund stays RECEIVED before it settles and emits refund.succeeded (0 = settle inline)")
	flag.Parse()

	s := newServer(*clientID, *apiKey, *webhookURL, *webhookSecret, *publicURL, *settleDelay)
	log.Printf("fakeairwallex listening on %s (webhook -> %q)", *addr, *webhookURL)
	srv := &http.Server{Addr: *addr, Handler: s.routes(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func newServer(clientID, apiKey, webhookURL, webhookSecret, publicURL string, settleDelay time.Duration) *server {
	return &server{
		customers:     map[string]*customer{},
		intents:       map[string]*intent{},
		attempts:      map[string]*attempt{},
		consents:      map[string]*consent{},
		refunds:       map[string]*refund{},
		disputes:      map[string]*dispute{},
		idem:          map[string]idemEntry{},
		tokens:        map[string]time.Time{},
		clientID:      clientID,
		apiKey:        apiKey,
		webhookURL:    webhookURL,
		webhookSecret: webhookSecret,
		publicURL:     strings.TrimRight(publicURL, "/"),
		settleDelay:   settleDelay,
		nonce:         newNonce(),
	}
}

// newNonce keeps ids distinct across restarts (see fakestripe for why the
// wall clock alone was not enough).
func newNonce() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%06x%s", time.Now().UnixNano()&0xffffff, hex.EncodeToString(b[:]))
}

func (s *server) id(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_fake%s%04d", prefix, s.nonce, s.seq)
}

// routes wires the whole surface. Every /api/v1/pa/* route sits behind the
// bearer check, exactly as the real API does; login and the control surface
// do not.
func (s *server) routes() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("POST /api/v1/pa/customers/create", s.createCustomer)
	api.HandleFunc("GET /api/v1/pa/customers", s.listCustomers)
	api.HandleFunc("GET /api/v1/pa/customers/{id}", s.retrieveCustomer)
	api.HandleFunc("GET /api/v1/pa/customers/{id}/generate_client_secret", s.customerClientSecret)
	api.HandleFunc("POST /api/v1/pa/payment_intents/create", s.createIntent)
	api.HandleFunc("GET /api/v1/pa/payment_intents/{id}", s.retrieveIntent)
	api.HandleFunc("POST /api/v1/pa/payment_intents/{id}/confirm", s.confirmIntent)
	api.HandleFunc("POST /api/v1/pa/payment_intents/{id}/cancel", s.cancelIntent)
	api.HandleFunc("GET /api/v1/pa/payment_attempts/{id}", s.retrieveAttempt)
	api.HandleFunc("POST /api/v1/pa/payment_consents/create", s.createConsent)
	api.HandleFunc("GET /api/v1/pa/payment_consents", s.listConsents)
	api.HandleFunc("GET /api/v1/pa/payment_consents/{id}", s.retrieveConsent)
	api.HandleFunc("POST /api/v1/pa/payment_consents/{id}/disable", s.disableConsent)
	api.HandleFunc("POST /api/v1/pa/refunds/create", s.createRefund)
	api.HandleFunc("GET /api/v1/pa/refunds", s.listRefunds)
	api.HandleFunc("GET /api/v1/pa/refunds/{id}", s.retrieveRefund)
	api.HandleFunc("GET /api/v1/pa/payment_disputes", s.listDisputes)
	api.HandleFunc("GET /api/v1/pa/payment_disputes/{id}", s.retrieveDispute)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/authentication/login", s.login)
	mux.Handle("/api/v1/pa/", s.requireBearer(api))
	mux.HandleFunc("/_control/pay", s.controlPay)
	mux.HandleFunc("/_control/decline", s.controlDecline)
	mux.HandleFunc("/_control/require-action", s.controlRequireAction)
	mux.HandleFunc("/_control/verify", s.controlVerify)
	mux.HandleFunc("/_control/pause", s.controlPause)
	mux.HandleFunc("/_control/dispute", s.controlDispute)
	mux.HandleFunc("/_control/dispute-move", s.controlDisputeMove)
	mux.HandleFunc("/_control/external-refund", s.controlExternalRefund)
	mux.HandleFunc("/_control/settle-refunds", s.controlSettleRefunds)
	mux.HandleFunc("/_control/outage", s.controlOutage)
	mux.HandleFunc("/_control/state", s.controlState)
	mux.HandleFunc("/pay/", s.payPage)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	return withCORS(mux)
}

// ── authentication ──────────────────────────────────────────────────────────

// login is `POST /api/v1/authentication/login` with x-client-id and x-api-key:
// a bearer token that expires in 30 minutes. A missing or (when configured)
// wrong credential is 401 — the answer the adapter treats as a configuration
// error at boot; -outage flips it to 503, the answer it treats as an outage.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	outage := s.loginStatus
	s.mu.Unlock()
	if outage != 0 {
		s.fail(w, outage, "service_unavailable", "the fake is in a scripted outage")
		return
	}
	cid, key := r.Header.Get("x-client-id"), r.Header.Get("x-api-key")
	if cid == "" || key == "" || (s.clientID != "" && cid != s.clientID) || (s.apiKey != "" && key != s.apiKey) {
		s.fail(w, http.StatusUnauthorized, "credentials_invalid", "the client id or api key is not recognised")
		return
	}
	s.mu.Lock()
	tok := "tok_" + s.id("auth")
	exp := time.Now().Add(30 * time.Minute)
	s.tokens[tok] = exp
	s.mu.Unlock()
	writeJSON(w, map[string]any{"token": tok, "expires_at": awxTime(exp)})
}

func (s *server) requireBearer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		exp, ok := s.tokens[tok]
		s.mu.Unlock()
		if !ok || time.Now().After(exp) {
			s.fail(w, http.StatusUnauthorized, "unauthorized", "the access token is missing, unknown or expired")
			return
		}
		next.ServeHTTP(w, r)
	})
}
