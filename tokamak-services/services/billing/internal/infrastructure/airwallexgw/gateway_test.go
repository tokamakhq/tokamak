package airwallexgw

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// The adapter over an httptest fake of exactly the Airwallex shapes it uses.
// What these tests pin is the adapter's OWN contract — boot behaviour, exact
// amounts, the derived request_id, the HMAC, the mappings — not Airwallex.

type fakeAWX struct {
	t        *testing.T
	srv      *httptest.Server
	logins   atomic.Int32
	loginRC  atomic.Int32 // 0 = ok
	handlers map[string]http.HandlerFunc
}

func newFakeAWX(t *testing.T) *fakeAWX {
	t.Helper()
	f := &fakeAWX{t: t, handlers: map[string]http.HandlerFunc{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/authentication/login" {
			f.logins.Add(1)
			if rc := f.loginRC.Load(); rc != 0 {
				w.WriteHeader(int(rc))
				_, _ = w.Write([]byte(`{"code":"credentials_invalid","message":"nope"}`))
				return
			}
			if r.Header.Get("x-client-id") == "" || r.Header.Get("x-api-key") == "" {
				w.WriteHeader(401)
				return
			}
			writeJSON(w, map[string]any{"token": "tok_" + strconv.Itoa(int(f.logins.Load())),
				"expires_at": time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)})
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(401)
			return
		}
		key := r.Method + " " + r.URL.Path
		if h, ok := f.handlers[key]; ok {
			h(w, r)
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"code":"not_found","message":"` + key + `"}`))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func testGateway(t *testing.T, f *fakeAWX, mutate func(*Config)) *Gateway {
	t.Helper()
	cfg := Config{
		ClientID: "cid", APIKey: "key", Env: EnvDemo, Live: false, BaseURL: f.srv.URL,
		WebhookSecret: "whsec_awx_test", Currency: "USD", BootTimeout: 2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

// TestNewRefusesEveryBandDisagreement pins MP-8 / MP-12's local checks: prod ⇔
// live, no base URL on live, env required, currency known.
func TestNewRefusesEveryBandDisagreement(t *testing.T) {
	f := newFakeAWX(t)
	base := Config{ClientID: "cid", APIKey: "key", Env: EnvDemo, BaseURL: f.srv.URL, Currency: "USD", BootTimeout: time.Second}
	cases := map[string]func(*Config){
		"prod on the test band": func(c *Config) { c.Env = EnvProd; c.Live = false },
		"demo on the live band": func(c *Config) { c.Env = EnvDemo; c.Live = true },
		"base url on live":      func(c *Config) { c.Env = EnvProd; c.Live = true },
		"no env":                func(c *Config) { c.Env = "" },
		"unknown currency":      func(c *Config) { c.Currency = "XXX" },
		"no client id":          func(c *Config) { c.ClientID = "" },
	}
	for name, mutate := range cases {
		cfg := base
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s must refuse boot", name)
		}
	}
	if _, err := ParseEnvironment("staging"); err == nil {
		t.Fatal("an unknown environment must be refused")
	}
	if _, err := ParseEnvironment(""); err == nil {
		t.Fatal("an empty environment has no default")
	}
}

// TestBootLoginDistinguishesConfigurationFromOutage pins MP-12: a rejected
// credential refuses boot; an unreachable provider registers unavailable and its
// calls answer a retryable 503 until a background login succeeds.
func TestBootLoginDistinguishesConfigurationFromOutage(t *testing.T) {
	f := newFakeAWX(t)
	f.loginRC.Store(401)
	if _, err := New(Config{ClientID: "cid", APIKey: "key", Env: EnvDemo, BaseURL: f.srv.URL, Currency: "USD", BootTimeout: time.Second}); err == nil ||
		!strings.Contains(err.Error(), "rejected") {
		t.Fatalf("a 401 at boot must refuse boot as a configuration error, got %v", err)
	}
	f.loginRC.Store(503)
	g, err := New(Config{ClientID: "cid", APIKey: "key", Env: EnvDemo, BaseURL: f.srv.URL, Currency: "USD", BootTimeout: time.Second,
		RetryContext: context.Background()})
	if err != nil {
		t.Fatalf("an unreachable provider must not refuse boot: %v", err)
	}
	if g.Available() {
		t.Fatal("the adapter must be UNAVAILABLE after an outage at boot")
	}
	_, cerr := g.ReadPaymentIntent(context.Background(), "int_1")
	pe := billing.AsProtocolError(cerr)
	if pe == nil || pe.Status != 503 || !pe.Retryable {
		t.Fatalf("a call on an unavailable adapter must answer a retryable 503, got %v", cerr)
	}
	// The background retry picks up once the provider answers.
	f.loginRC.Store(0)
	deadline := time.Now().Add(15 * time.Second)
	for !g.Available() && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if !g.Available() {
		t.Fatal("the adapter must become available once a login succeeds")
	}
}

// TestDerivedRequestIDIsFixedLengthAndFromTheKeyAlone pins MP-10's derivation:
// 61 characters, under Airwallex's 64, computed from the persisted key only.
func TestDerivedRequestIDIsFixedLengthAndFromTheKeyAlone(t *testing.T) {
	key := "setup-intent:" + strings.Repeat("a", 36) + ":" + strings.Repeat("b", 32) // 82 chars
	got := DerivedRequestID(key)
	if len(got) != 61 || !strings.HasPrefix(got, "awx1-") {
		t.Fatalf("derived key = %q (len %d), want awx1- + 56 hex", got, len(got))
	}
	if DerivedRequestID(key) != got || DerivedRequestID(key+"x") == got {
		t.Fatal("the derivation must be deterministic in the key and only the key")
	}
	g := testGateway(t, newFakeAWX(t), nil)
	if g.IdempotencyPolicy().MaxKeyLen != 64 || g.IdempotencyPolicy().RetentionWindow != 0 {
		t.Fatal("Airwallex declares a 64-char limit and an UNKNOWN retention window")
	}
	if g.IdempotencyPolicy().ReDriveAllowed(time.Second) {
		t.Fatal("an unknown window never allows a re-drive (MP-10)")
	}
}

// TestAmountsCrossThePortAsIntegersWithoutFloats pins MP-9.
func TestAmountsCrossThePortAsIntegersWithoutFloats(t *testing.T) {
	for _, tc := range []struct {
		minor int64
		scale int
		want  string
	}{
		{1050, 2, "10.50"}, {5, 2, "0.05"}, {0, 2, "0.00"}, {123456, 3, "123.456"}, {7, 0, "7"}, {-1050, 2, "-10.50"},
	} {
		if got := minorToDecimal(tc.minor, tc.scale); got != tc.want {
			t.Errorf("minorToDecimal(%d, %d) = %q, want %q", tc.minor, tc.scale, got, tc.want)
		}
	}
	if got, err := decimalToMinor("amount", json.Number("9.99"), 2); err != nil || got != 999 {
		t.Fatalf("9.99 → %d, %v", got, err)
	}
	if got, err := decimalToMinor("amount", json.Number("10"), 2); err != nil || got != 1000 {
		t.Fatalf("10 → %d, %v", got, err)
	}
	if _, err := decimalToMinor("amount", json.Number("9.995"), 2); err == nil {
		t.Fatal("a fraction of a minor unit must be REFUSED, never rounded")
	}
	if _, err := decimalToMinor("amount", json.Number("1e2"), 2); err == nil {
		t.Fatal("scientific notation is not an exact decimal")
	}
	if s, ok := CurrencyScale("jpy"); !ok || s != 0 {
		t.Fatal("JPY is zero-decimal")
	}
	if _, ok := CurrencyScale("XYZ"); ok {
		t.Fatal("an unknown currency has no exponent")
	}
}

// TestWebhookVerifiesHMACOverTimestampAndBody pins plan §5.3's order: signature
// first, then the tolerance window, then the band on our own metadata.
func TestWebhookVerifiesHMACOverTimestampAndBody(t *testing.T) {
	g := testGateway(t, newFakeAWX(t), nil)
	now := time.Now()
	body := []byte(`{"id":"evt_1","name":"payment_intent.succeeded","data":{"object":{"id":"int_1","metadata":{"tokamak_livemode":"false"}}}}`)
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	env := func(sig, tsv string, b []byte) billing.WebhookEnvelope {
		return billing.WebhookEnvelope{Headers: map[string][]string{"X-Signature": {sig}, "X-Timestamp": {tsv}}, Body: b, ReceivedAt: now}
	}
	ev, err := g.VerifyWebhook(env(SignWebhook("whsec_awx_test", ts, body), ts, body))
	if err != nil {
		t.Fatalf("a correctly signed event must verify: %v", err)
	}
	if ev.Provider != billing.ProviderAirwallex || ev.ID != "evt_1" || ev.Type != "payment_intent.succeeded" || ev.Livemode {
		t.Fatalf("event = %+v", ev)
	}
	if _, err := g.VerifyWebhook(env(SignWebhook("wrong", ts, body), ts, body)); err == nil {
		t.Fatal("a signature under another secret must be refused")
	}
	if _, err := g.VerifyWebhook(env(SignWebhook("whsec_awx_test", ts, body), ts, []byte(`{"id":"evt_1"}`))); err == nil {
		t.Fatal("a body that does not match the signature must be refused")
	}
	old := strconv.FormatInt(now.Add(-time.Hour).UnixMilli(), 10)
	if _, err := g.VerifyWebhook(env(SignWebhook("whsec_awx_test", old, body), old, body)); err == nil {
		t.Fatal("a stale timestamp must be refused")
	}
	live := []byte(`{"id":"evt_2","name":"payment_intent.succeeded","data":{"object":{"id":"int_2","metadata":{"tokamak_livemode":"true"}}}}`)
	if _, err := g.VerifyWebhook(env(SignWebhook("whsec_awx_test", ts, live), ts, live)); err == nil {
		t.Fatal("an object whose tokamak_livemode disagrees with the environment must be refused before storage")
	}
	noSecret := testGateway(t, newFakeAWX(t), func(c *Config) { c.WebhookSecret = "" })
	if noSecret.WebhookConfigured() {
		t.Fatal("no secret, no webhook")
	}
	if _, err := noSecret.VerifyWebhook(env(SignWebhook("", ts, body), ts, body)); err == nil {
		t.Fatal("verification with no secret must be refused")
	}
}

// TestClassifyFollowsMP16 pins plan §5.3's table: failures are RE-READ requests
// with no status hint, success is a paid claim, consents attach/detach, and the
// `mtd_` detach carries the customer.
func TestClassifyFollowsMP16(t *testing.T) {
	g := testGateway(t, newFakeAWX(t), nil)
	classify := func(name string, object map[string]any) billing.EventClassification {
		body, _ := json.Marshal(map[string]any{"id": "evt", "name": name, "data": map[string]any{"object": object}})
		c, err := g.Classify(billing.ProviderEvent{Provider: billing.ProviderAirwallex, ID: "evt", Type: name, Payload: body})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return c
	}
	intent := map[string]any{"id": "int_1", "status": "SUCCEEDED", "customer_id": "cus_1",
		"metadata":               map[string]string{"tokamak_deposit_id": "dep_1", "tokamak_billing_subject_id": "org_1"},
		"latest_payment_attempt": map[string]any{"id": "att_1"}}
	c := classify("payment_intent.succeeded", intent)
	if !c.PaidClaim || c.Kind != billing.EventKindPayment || c.PaymentIntentID != "int_1" || c.ChargeID != "att_1" ||
		c.DepositID != "dep_1" || c.SettlementCommand != billing.DepositCreditCommand("dep_1") {
		t.Fatalf("succeeded = %+v", c)
	}
	c = classify("payment_intent.payment_failed", map[string]any{"id": "int_1", "status": "REQUIRES_PAYMENT_METHOD",
		"last_error": map[string]any{"code": "card_declined"}})
	if !c.ReReadRequested || c.StatusHint != "" || c.FailureCode != "card_declined" || c.PaidClaim {
		t.Fatalf("payment_failed must request a re-read with no status hint, got %+v", c)
	}
	c = classify("payment_attempt.risk_declined", map[string]any{"id": "att_2", "payment_intent_id": "int_1"})
	if !c.ReReadRequested || c.StatusHint != "" || c.PaymentIntentID != "int_1" {
		t.Fatalf("attempt failure = %+v", c)
	}
	if c = classify("payment_attempt.settled", map[string]any{"id": "att_2"}); c.Actionable {
		t.Fatal("attempt-level progress events are stored with no effect")
	}
	c = classify("payment_intent.cancelled", map[string]any{"id": "int_1", "status": "CANCELLED"})
	if !c.ReReadRequested || c.StatusHint != "" {
		t.Fatal("cancelled is a re-read; the authoritative read maps CANCELLED")
	}
	c = classify("payment_intent.requires_customer_action", map[string]any{"id": "int_1"})
	if c.StatusHint != billing.PaymentRequiresAction || c.ReReadRequested {
		t.Fatal("requires_customer_action is a non-terminal status hint")
	}
	c = classify("refund.settled", map[string]any{"id": "rfd_1", "payment_attempt_id": "att_1", "payment_intent_id": "int_1"})
	if c.Kind != billing.EventKindRefund || c.RefundID != "rfd_1" || c.ChargeID != "att_1" {
		t.Fatalf("refund = %+v", c)
	}
	c = classify("payment_dispute.requires_response", map[string]any{"id": "dsp_1", "payment_attempt_id": "att_1", "stage": "CHARGEBACK", "status": "REQUIRES_RESPONSE"})
	if c.Kind != billing.EventKindDispute || c.DisputeID != "dsp_1" || c.ChargeID != "att_1" {
		t.Fatalf("dispute = %+v", c)
	}
	c = classify("payment_consent.verified", map[string]any{"id": "cst_1", "customer_id": "cus_1"})
	if c.PaymentMethodAction != billing.PaymentMethodAttach || c.SetupIntentID != "cst_1" {
		t.Fatalf("consent verified = %+v", c)
	}
	c = classify("payment_consent.disabled", map[string]any{"id": "cst_1", "customer_id": "cus_1"})
	if c.PaymentMethodAction != billing.PaymentMethodDetach || c.PaymentMethodID != "cst_1" {
		t.Fatalf("consent disabled = %+v", c)
	}
	c = classify("payment_method.detached", map[string]any{"id": "mtd_1", "customer_id": "cus_1"})
	if c.PaymentMethodAction != billing.PaymentMethodDetach || c.PaymentMethodID != "mtd_1" || c.CustomerID != "cus_1" {
		t.Fatalf("method detached = %+v", c)
	}
	if c = classify("something.else", map[string]any{"id": "x"}); c.Actionable {
		t.Fatal("unknown events are stored with no effect")
	}
}

// TestDisputeStateMappingParksTheUnconfirmedRow pins plan §5.7's table,
// including the PRE-CHARGEBACK ACCEPTED/EXPIRED/LOST row that stays UNMAPPED
// until Q2 is answered.
func TestDisputeStateMappingParksTheUnconfirmedRow(t *testing.T) {
	for _, tc := range []struct {
		stage, status string
		want          billing.DisputeState
	}{
		{"RFI", "REQUIRES_RESPONSE", billing.DisputeWarning},
		{"RFI", "PENDING_DECISION", billing.DisputeWarning},
		{"RFI", "EXPIRED", billing.DisputeWarningClosed},
		{"PRE-CHARGEBACK", "CHALLENGED", billing.DisputeWarning},
		{"PRE-CHARGEBACK", "WON", billing.DisputeWarningClosed},
		{"PRE-CHARGEBACK", "ACCEPTED", ""},
		{"PRE-CHARGEBACK", "EXPIRED", ""},
		{"PRE-CHARGEBACK", "LOST", ""},
		{"CHARGEBACK", "REQUIRES_RESPONSE", billing.DisputeNeedsResponse},
		{"CHARGEBACK", "PENDING_CLOSURE", billing.DisputeUnderReview},
		{"ARBITRATION", "WON", billing.DisputeWon},
		{"PRE-ARBITRATION", "REVERSED", billing.DisputeWon},
		{"CHARGEBACK", "LOST", billing.DisputeLost},
		{"CHARGEBACK", "EXPIRED", billing.DisputeLost},
		{"CHARGEBACK", "SOMETHING_NEW", ""},
		{"UNKNOWN_STAGE", "WON", ""},
	} {
		if got := DisputeStateOf(tc.stage, tc.status); got != tc.want {
			t.Errorf("DisputeStateOf(%s, %s) = %q, want %q", tc.stage, tc.status, got, tc.want)
		}
	}
	for raw, want := range map[string]billing.RefundState{"SETTLED": billing.RefundSucceeded, "FAILED": billing.RefundFailed,
		"RECEIVED": billing.RefundPending, "ACCEPTED": billing.RefundPending, "WEIRD": ""} {
		if got := RefundStatusToState(raw); got != want {
			t.Errorf("RefundStatusToState(%s) = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]billing.PaymentIntentState{"SUCCEEDED": billing.PaymentIntentSucceeded,
		"CANCELLED": billing.PaymentIntentCanceled, "REQUIRES_CUSTOMER_ACTION": billing.PaymentIntentRequiresAction,
		"REQUIRES_PAYMENT_METHOD": billing.PaymentIntentRequiresPaymentMethod, "PENDING_REVIEW": billing.PaymentIntentProcessing,
		"NEW_THING": billing.PaymentIntentProcessing} {
		if got := IntentStatusToState(raw); got != want {
			t.Errorf("IntentStatusToState(%s) = %q, want %q", raw, got, want)
		}
	}
}

// TestCapabilitiesAreTheInverseOfStripes pins §5.9's declaration.
func TestCapabilitiesAreTheInverseOfStripes(t *testing.T) {
	g := testGateway(t, newFakeAWX(t), nil)
	c := g.Capabilities()
	if c.HostedSessions || c.ServerMintedCheckoutURL || c.ProviderReceiptURL || c.ProviderDefaultCard ||
		c.LivemodeOnEvents || c.FundsWithdrawnEvents || c.SettlementID || c.SaveCardDuringPayment {
		t.Fatalf("capabilities = %+v", c)
	}
	if !c.SeparateConfirm || !c.DisputeListingByTime || !c.PausableCards {
		t.Fatalf("capabilities = %+v", c)
	}
	if g.Name() != billing.ProviderAirwallex || g.Livemode() {
		t.Fatal("demo is test money")
	}
	if _, err := g.ReadPayment(context.Background(), "cs_x"); err == nil {
		t.Fatal("ReadPayment is not supported: there are no sessions")
	}
}

// TestCreatePaymentIntentIsCreateOnlyAndConfirmDeclinesOffSessionChallenge
// pins MP-15 and plan §5.8's confirm semantics, plus the exact decimal body.
func TestCreatePaymentIntentIsCreateOnlyAndConfirmDeclinesOffSessionChallenge(t *testing.T) {
	f := newFakeAWX(t)
	var created map[string]any
	f.handlers["POST /api/v1/pa/payment_intents/create"] = func(w http.ResponseWriter, r *http.Request) {
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		_ = dec.Decode(&created)
		writeJSON(w, map[string]any{"id": "int_1", "status": "REQUIRES_PAYMENT_METHOD", "amount": json.Number("10.50"),
			"currency": "USD", "customer_id": "cus_1", "client_secret": "sec_1", "metadata": created["metadata"]})
	}
	f.handlers["POST /api/v1/pa/payment_intents/int_1/confirm"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "int_1", "status": "REQUIRES_CUSTOMER_ACTION", "amount": json.Number("10.50"),
			"currency": "USD", "customer_id": "cus_1"})
	}
	g := testGateway(t, f, nil)
	pi, err := g.CreatePaymentIntent(context.Background(), billing.CreatePaymentIntentInput{
		DepositID: "dep_1", SubjectID: "org_1", CustomerID: "cus_1", GrossMinor: 1050, Currency: "USD",
		PrincipalMinor: 1000, FeeMinor: 50, IdempotencyKey: "deposit-payment-intent:dep_1",
		PaymentMethodID: "cst_1", OffSession: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if pi.State != billing.PaymentIntentRequiresPaymentMethod || pi.Declined || pi.AmountMinor != 1050 || pi.ClientSecret != "sec_1" {
		t.Fatalf("create must be create-only: %+v", pi)
	}
	if created["amount"] != json.Number("10.50") || created["request_id"] != DerivedRequestID("deposit-payment-intent:dep_1") ||
		created["merchant_order_id"] != "dep_1" {
		t.Fatalf("create body = %v", created)
	}
	if md, _ := created["metadata"].(map[string]any); md["tokamak_livemode"] != "false" || md["tokamak_deposit_id"] != "dep_1" {
		t.Fatalf("metadata = %v", created["metadata"])
	}
	// A merchant-triggered confirm answered REQUIRES_CUSTOMER_ACTION is a DECLINE.
	confirmed, err := g.ConfirmPaymentIntent(context.Background(), billing.ConfirmPaymentIntentInput{
		DepositID: "dep_1", PaymentIntentID: "int_1", PaymentMethodID: "cst_1", OffSession: true,
		IdempotencyKey: billing.ConfirmIdempotencyKey("dep_1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !confirmed.Declined || confirmed.FailureCode != "authentication_required" || confirmed.Succeeded() {
		t.Fatalf("off-session challenge must be a decline: %+v", confirmed)
	}
	// SaveForFutureUse is refused (Q4).
	if _, err := g.CreatePaymentIntent(context.Background(), billing.CreatePaymentIntentInput{
		DepositID: "dep_2", CustomerID: "cus_1", GrossMinor: 100, Currency: "USD", IdempotencyKey: "k", SaveForFutureUse: true,
	}); err == nil {
		t.Fatal("saving a card during a payment is refused until Q4 is answered")
	}
}

// TestConfirmRefusalIsReReadNotAssumed pins the confirm's 4xx branch (MP-16):
// the intent's own state decides, the re-read's failure is the answer when it
// fails, a foreign intent is a provenance refusal, and only a decline code on
// THIS refusal makes a decline — the intent's `last_error` may be an earlier
// attempt's.
func TestConfirmRefusalIsReReadNotAssumed(t *testing.T) {
	f := newFakeAWX(t)
	confirmStatus, confirmCode := 402, "card_declined"
	f.handlers["POST /api/v1/pa/payment_intents/int_1/confirm"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(confirmStatus)
		_, _ = w.Write([]byte(`{"code":"` + confirmCode + `","message":"refused"}`))
	}
	intent := map[string]any{"id": "int_1", "status": "REQUIRES_PAYMENT_METHOD", "amount": json.Number("10.50"),
		"currency": "USD", "customer_id": "cus_1",
		"last_error": map[string]any{"code": "insufficient_funds", "message": "an earlier attempt"}}
	var readStatus int
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		if readStatus != 0 {
			w.WriteHeader(readStatus)
			_, _ = w.Write([]byte(`{"code":"internal","message":"down"}`))
			return
		}
		writeJSON(w, intent)
	}
	g := testGateway(t, f, nil)
	in := billing.ConfirmPaymentIntentInput{DepositID: "dep_1", PaymentIntentID: "int_1", PaymentMethodID: "cst_1",
		OffSession: true, IdempotencyKey: billing.ConfirmIdempotencyKey("dep_1")}

	// A decline code on the refusal itself + a payable intent = the decline, in
	// THIS refusal's words.
	pi, err := g.ConfirmPaymentIntent(context.Background(), in)
	if err != nil || !pi.Declined || pi.FailureCode != "card_declined" || pi.State != billing.PaymentIntentFailed {
		t.Fatalf("decline = %+v, %v", pi, err)
	}
	// A non-decline 4xx is NOT promoted to a decline by the intent's last_error.
	confirmStatus, confirmCode = 400, "validation_error"
	if _, err = g.ConfirmPaymentIntent(context.Background(), in); err == nil || billing.AsProtocolError(err) == nil ||
		!billing.AsProtocolError(err).Terminal || !strings.Contains(err.Error(), "validation_error") {
		t.Fatalf("a request refusal must propagate as the refusal, got %v", err)
	}
	// The intent already charged: the re-read's SUCCEEDED is the answer.
	intent["status"] = "SUCCEEDED"
	intent["latest_payment_attempt"] = map[string]any{"id": "att_1", "payment_intent_id": "int_1"}
	if pi, err = g.ConfirmPaymentIntent(context.Background(), in); err != nil || !pi.Succeeded() || pi.LatestChargeID != "att_1" {
		t.Fatalf("a charged intent behind a refused confirm = %+v, %v", pi, err)
	}
	// The re-read failed: ITS failure is returned (retryable, so the caller parks
	// or retries), not the confirm's terminal 4xx.
	readStatus = 503
	_, err = g.ConfirmPaymentIntent(context.Background(), in)
	if pe := billing.AsProtocolError(err); pe == nil || !pe.Retryable || pe.Terminal || !strings.Contains(pe.Message, "retrieve payment intent") {
		t.Fatalf("the re-read's own failure must be the answer, got %v", err)
	}
	// The re-read answered another intent: a provenance refusal.
	readStatus = 0
	intent["id"] = "int_2"
	_, err = g.ConfirmPaymentIntent(context.Background(), in)
	if pe := billing.AsProtocolError(err); pe == nil || pe.Code != billing.CodeVerificationFailed {
		t.Fatalf("a foreign intent on the re-read must be a verification refusal, got %v", err)
	}
}

// TestDecimalOfRefusesAnUnknownExponent: the outbound bridge fails closed like
// the inbound one — no currency or an unknown one is a refusal, never the
// deployment's default scale.
func TestDecimalOfRefusesAnUnknownExponent(t *testing.T) {
	g := testGateway(t, newFakeAWX(t), nil)
	if got, err := g.decimalOf(1050, "USD"); err != nil || got != "10.50" {
		t.Fatalf("USD 1050 = %q, %v", got, err)
	}
	if got, err := g.decimalOf(1050, "JPY"); err != nil || got != "1050" {
		t.Fatalf("JPY 1050 = %q, %v", got, err)
	}
	if _, err := g.decimalOf(1050, ""); err == nil {
		t.Fatal("an amount with no currency must be refused, not scaled by the default")
	}
	if _, err := g.decimalOf(1050, "XYZ"); err == nil {
		t.Fatal("an unknown currency must be refused")
	}
}

// TestReadPaymentIntentIsPaidOnlyWhenCapturedEqualsAmount pins §5.2's facts.
func TestReadPaymentIntentIsPaidOnlyWhenCapturedEqualsAmount(t *testing.T) {
	f := newFakeAWX(t)
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "int_1", "status": "SUCCEEDED", "amount": json.Number("10.50"),
			"captured_amount": json.Number("10.50"), "currency": "USD", "customer_id": "cus_1",
			"metadata": map[string]string{"tokamak_deposit_id": "dep_1", "tokamak_billing_subject_id": "org_1"},
			"latest_payment_attempt": map[string]any{"id": "att_1", "payment_intent_id": "int_1", "refunded_amount": json.Number("0"),
				"payment_method": map[string]any{"type": "card", "card": map[string]any{"brand": "VISA", "last4": "4242"}}}})
	}
	f.handlers["GET /api/v1/pa/payment_disputes"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": []any{}, "has_more": false})
	}
	g := testGateway(t, f, nil)
	facts, err := g.ReadPaymentIntent(context.Background(), "int_1")
	if err != nil {
		t.Fatal(err)
	}
	if !facts.Paid || facts.AmountTotalMinor != 1050 || facts.ChargeID != "att_1" || facts.CardBrand != "visa" ||
		facts.CardLast4 != "4242" || facts.Disputed || facts.Provider != billing.ProviderAirwallex || facts.Livemode ||
		facts.BalanceTransactionID != "" || facts.ReceiptURL != "" {
		t.Fatalf("facts = %+v", facts)
	}
	// An embedded attempt that names NO parent has its provenance READ, never
	// assumed: the attempt's own record decides, and a foreign or parentless one
	// is refused before it can become the charge handle.
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "int_1", "status": "SUCCEEDED", "amount": json.Number("10.50"),
			"captured_amount": json.Number("10.50"), "currency": "USD",
			"latest_payment_attempt": map[string]any{"id": "att_9"}})
	}
	if _, err := g.ReadPaymentIntent(context.Background(), "int_1"); err == nil {
		t.Fatal("a parentless attempt that cannot be read must be refused")
	}
	f.handlers["GET /api/v1/pa/payment_attempts/att_9"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "att_9", "payment_intent_id": "int_2", "currency": "USD",
			"captured_amount": json.Number("10.50"), "refunded_amount": json.Number("0")})
	}
	if _, err := g.ReadPaymentIntent(context.Background(), "int_1"); billing.AsProtocolError(err) == nil ||
		billing.AsProtocolError(err).Code != billing.CodeVerificationFailed {
		t.Fatalf("an attempt that belongs to another intent must be a verification refusal, got %v", err)
	}
	f.handlers["GET /api/v1/pa/payment_attempts/att_9"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "att_9", "payment_intent_id": "int_1", "currency": "USD",
			"captured_amount": json.Number("10.50"), "refunded_amount": json.Number("2.00"),
			"payment_method": map[string]any{"type": "card", "card": map[string]any{"brand": "MASTERCARD", "last4": "4444"}}})
	}
	facts, err = g.ReadPaymentIntent(context.Background(), "int_1")
	if err != nil {
		t.Fatal(err)
	}
	if !facts.Paid || facts.ChargeID != "att_9" || facts.AmountRefundedMinor != 200 || facts.CardBrand != "mastercard" {
		t.Fatalf("the READ attempt is the one projected, got %+v", facts)
	}
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "int_1", "status": "SUCCEEDED", "amount": json.Number("10.50"),
			"captured_amount": json.Number("10.00"), "currency": "USD"})
	}
	facts, err = g.ReadPaymentIntent(context.Background(), "int_1")
	if err != nil {
		t.Fatal(err)
	}
	if facts.Paid {
		t.Fatal("a partial capture is not paid")
	}
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": "int_1", "status": "SUCCEEDED", "amount": json.Number("10.505"),
			"captured_amount": json.Number("10.505"), "currency": "USD"})
	}
	if _, err := g.ReadPaymentIntent(context.Background(), "int_1"); err == nil {
		t.Fatal("a non-minor-aligned amount must be refused, never rounded (MP-9)")
	}
}

// TestTokenIsRefreshedOnA401Once pins the token client's one retry.
func TestTokenIsRefreshedOnA401Once(t *testing.T) {
	f := newFakeAWX(t)
	var calls atomic.Int32
	f.handlers["GET /api/v1/pa/payment_intents/int_1"] = func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(401)
			return
		}
		writeJSON(w, map[string]any{"id": "int_1", "status": "CANCELLED", "amount": json.Number("1.00"), "currency": "USD"})
	}
	g := testGateway(t, f, nil)
	facts, err := g.ReadPaymentIntent(context.Background(), "int_1")
	if err != nil {
		t.Fatal(err)
	}
	if facts.Status != billing.PaymentCancelled || f.logins.Load() != 2 {
		t.Fatalf("status = %s, logins = %d", facts.Status, f.logins.Load())
	}
}
