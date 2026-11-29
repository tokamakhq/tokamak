package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The fake is exercised the way the billing service and the web app's stub
// adapter drive it: form-encoded requests over HTTP, JSON back, and a webhook
// receiver that verifies the Stripe-Signature the way stripegw does.

const testSecret = "whsec_test_0000"

type webhook struct {
	Type  string
	Sig   string
	Body  []byte
	Event map[string]any
}

type env struct {
	t     *testing.T
	s     *server
	base  string
	hooks chan webhook
}

func newEnv(t *testing.T) *env {
	t.Helper()
	hooks := make(chan webhook, 64)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev map[string]any
		_ = json.Unmarshal(body, &ev)
		hooks <- webhook{Type: str(ev["type"]), Sig: r.Header.Get("Stripe-Signature"), Body: body, Event: ev}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(receiver.Close)
	s := newServer(receiver.URL, testSecret, "", false)
	fake := httptest.NewServer(s.routes())
	t.Cleanup(fake.Close)
	// receipt_url and the pay/setup pages are minted under publicURL, which is
	// only known once the listener exists; nothing has hit the fake yet.
	s.publicURL = fake.URL
	return &env{t: t, s: s, base: fake.URL, hooks: hooks}
}

func (e *env) do(method, path string, form url.Values, headers map[string]string) (int, http.Header, map[string]any, []byte) {
	e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, e.base+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, resp.Header, out, raw
}

func (e *env) post(path string, form url.Values) (int, map[string]any) {
	status, _, out, _ := e.do(http.MethodPost, path, form, nil)
	return status, out
}

func (e *env) get(path string) (int, map[string]any) {
	status, _, out, _ := e.do(http.MethodGet, path, nil, nil)
	return status, out
}

// next is the next webhook the receiver saw, in delivery order.
func (e *env) next() webhook {
	e.t.Helper()
	select {
	case h := <-e.hooks:
		verifySig(e.t, h.Sig, h.Body)
		return h
	case <-time.After(5 * time.Second):
		e.t.Fatal("no webhook arrived within 5s")
		return webhook{}
	}
}

// event waits for a webhook of the given type, letting unrelated ones pass.
func (e *env) event(kind string) map[string]any {
	e.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case h := <-e.hooks:
			verifySig(e.t, h.Sig, h.Body)
			if h.Type == kind {
				return sub(h.Event["data"], "object")
			}
		case <-deadline:
			e.t.Fatalf("no %s webhook arrived within 5s", kind)
		}
	}
}

// noEvent asserts nothing further arrives for a short while — the check that a
// replayed create did NOT re-run its side effects.
func (e *env) noEvent() {
	e.t.Helper()
	select {
	case h := <-e.hooks:
		e.t.Fatalf("unexpected webhook %s", h.Type)
	case <-time.After(300 * time.Millisecond):
	}
}

// verifySig recomputes Stripe's v1 scheme: HMAC-SHA256 over "t.payload".
func verifySig(t *testing.T, sig string, body []byte) {
	t.Helper()
	var ts, v1 string
	for _, part := range strings.Split(sig, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			v1 = v
		}
	}
	if ts == "" || v1 == "" {
		t.Fatalf("malformed Stripe-Signature %q", sig)
	}
	mac := hmac.New(sha256.New, []byte(testSecret))
	fmt.Fprintf(mac, "%s.%s", ts, body)
	if got := hex.EncodeToString(mac.Sum(nil)); got != v1 {
		t.Fatalf("Stripe-Signature does not verify: got %s want %s", got, v1)
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func num(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

func sub(v any, key string) map[string]any {
	m, _ := v.(map[string]any)
	out, _ := m[key].(map[string]any)
	return out
}

func list(v any) []any {
	l, _ := v.(map[string]any)["data"].([]any)
	return l
}

func want(t *testing.T, what string, got, expected any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(expected) {
		t.Fatalf("%s: got %v, want %v", what, got, expected)
	}
}

func form(kv ...string) url.Values {
	out := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		out.Add(kv[i], kv[i+1])
	}
	return out
}

func (e *env) customer() string {
	_, cus := e.post("/v1/customers", form("email", "dev@example.test"))
	return str(cus["id"])
}

func (e *env) card(number string) map[string]any {
	e.t.Helper()
	status, pm := e.post("/v1/payment_methods", form(
		"type", "card", "card[number]", number, "card[exp_month]", "12", "card[exp_year]", "2031", "card[cvc]", "123"))
	want(e.t, "create payment method", status, 200)
	return pm
}

func TestFakeStripe(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T, e *env)
	}{
		{"card payment: pm, confirmed intent, charge with receipt, signed webhook", testCardPayment},
		{"declined test card: card_declined, failed charge, payment_failed webhook", testDecline},
		{"client_secret: a publishable-key confirm must present it, and a wrong one is refused", testClientSecretOnConfirm},
		{"setup intent: control confirm attaches, list shows, default set, detach removes", testSetupIntent},
		{"idempotency: same key replays the body, different body is refused", testIdempotency},
		{"3DS test card: requires_action until _control/confirm; off_session refuses", testRequiresAction},
		{"scripted card: _control/decline?pm= fails later confirms until cleared", testScriptedCard},
		{"checkout: paying emits payment_intent.succeeded then checkout.session.completed", testCheckoutEmitsBoth},
		{"browser: /setup page saves a visa 4242 and redirects to return_url", testSetupPage},
		{"CORS: browser-facing paths answer preflight, server-only ones do not", testCORS},
		{"browser: /pay page pays and redirects only to absolute http(s) success_url/cancel_url", testPayPage},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newEnv(t)) })
	}
}

func testCardPayment(t *testing.T, e *env) {
	cus := e.customer()
	pm := e.card("4242424242424242")
	if !strings.HasPrefix(str(pm["id"]), "pm_fake") {
		t.Fatalf("payment method id %q", pm["id"])
	}
	want(t, "pm.object", pm["object"], "payment_method")
	want(t, "pm.type", pm["type"], "card")
	want(t, "pm.card.brand", sub(pm, "card")["brand"], "visa")
	want(t, "pm.card.last4", sub(pm, "card")["last4"], "4242")
	want(t, "pm.card.exp_month", num(sub(pm, "card")["exp_month"]), 12)
	want(t, "pm.customer", pm["customer"], nil)

	status, pi := e.post("/v1/payment_intents", form(
		"amount", "2500", "currency", "usd", "customer", cus, "payment_method", str(pm["id"]),
		"confirm", "true", "setup_future_usage", "off_session", "payment_method_types[0]", "card",
		"description", "Tokamak credits", "metadata[tokamak_deposit_id]", "dep_1", "expand[]", "latest_charge"))
	want(t, "create+confirm status", status, 200)
	want(t, "pi.object", pi["object"], "payment_intent")
	want(t, "pi.status", pi["status"], "succeeded")
	want(t, "pi.amount", num(pi["amount"]), 2500)
	want(t, "pi.amount_received", num(pi["amount_received"]), 2500)
	want(t, "pi.currency", pi["currency"], "usd")
	want(t, "pi.customer", pi["customer"], cus)
	want(t, "pi.payment_method", pi["payment_method"], pm["id"])
	want(t, "pi.livemode", pi["livemode"], false)
	want(t, "pi.metadata", sub(pi, "metadata")["tokamak_deposit_id"], "dep_1")
	if !strings.HasPrefix(str(pi["client_secret"]), str(pi["id"])+"_secret_") {
		t.Fatalf("client_secret %q", pi["client_secret"])
	}
	ch := sub(pi, "latest_charge")
	if ch == nil {
		t.Fatalf("latest_charge not expanded: %v", pi["latest_charge"])
	}
	want(t, "charge.object", ch["object"], "charge")
	want(t, "charge.status", ch["status"], "succeeded")
	want(t, "charge.receipt_url", ch["receipt_url"], e.base+"/receipts/"+str(ch["id"]))
	want(t, "charge.card.brand", sub(sub(ch, "payment_method_details"), "card")["brand"], "visa")
	want(t, "charge.card.last4", sub(sub(ch, "payment_method_details"), "card")["last4"], "4242")
	want(t, "charge.card.exp_year", num(sub(sub(ch, "payment_method_details"), "card")["exp_year"]), 2031)
	if !strings.HasPrefix(str(sub(ch, "balance_transaction")["id"]), "txn_fake") {
		t.Fatalf("balance_transaction %v", ch["balance_transaction"])
	}

	// The webhook: signed, unexpanded, and carrying the metadata the receiver
	// anchors on.
	ev := e.event("payment_intent.succeeded")
	want(t, "event.object.id", ev["id"], pi["id"])
	want(t, "event.object.status", ev["status"], "succeeded")
	want(t, "event.object.latest_charge is a bare id", ev["latest_charge"], ch["id"])
	want(t, "event.object.metadata", sub(ev, "metadata")["tokamak_deposit_id"], "dep_1")

	// Retrieve with the expansions ReadPayment asks for.
	status, got := e.get("/v1/payment_intents/" + str(pi["id"]) +
		"?expand[]=latest_charge.balance_transaction&expand[]=payment_method")
	want(t, "retrieve status", status, 200)
	want(t, "retrieved latest_charge expanded", sub(got, "latest_charge")["id"], ch["id"])
	want(t, "retrieved payment_method expanded", sub(got, "payment_method")["id"], pm["id"])

	// The receipt page exists and shows the card.
	status, _, _, raw := e.do(http.MethodGet, "/receipts/"+str(ch["id"]), nil, nil)
	want(t, "receipt status", status, 200)
	if !strings.Contains(string(raw), "4242") || !strings.Contains(string(raw), "25.00 USD") {
		t.Fatalf("receipt page missing card or amount: %s", raw)
	}

	// setup_future_usage attached the card to the customer.
	_, pms := e.get("/v1/payment_methods?customer=" + cus + "&type=card")
	want(t, "list.object", pms["object"], "list")
	want(t, "list.has_more", pms["has_more"], false)
	want(t, "saved cards", len(list(pms)), 1)

	// Confirming a succeeded intent again is refused, as Stripe does.
	status, errOut := e.post("/v1/payment_intents/"+str(pi["id"])+"/confirm", form())
	want(t, "re-confirm status", status, 400)
	want(t, "re-confirm code", sub(errOut, "error")["code"], "payment_intent_unexpected_state")
}

func testDecline(t *testing.T, e *env) {
	cus := e.customer()
	pm := e.card("4000000000000002")
	status, out := e.post("/v1/payment_intents", form(
		"amount", "1000", "currency", "usd", "customer", cus, "payment_method", str(pm["id"]),
		"confirm", "true", "payment_method_types[0]", "card"))
	want(t, "decline status", status, 402)
	errOut := sub(out, "error")
	want(t, "error.type", errOut["type"], "card_error")
	want(t, "error.code", errOut["code"], "card_declined")
	want(t, "error.decline_code", errOut["decline_code"], "generic_decline")
	pi := sub(errOut, "payment_intent")
	want(t, "error.payment_intent.status", pi["status"], "requires_payment_method")
	want(t, "error.payment_intent.last_payment_error.code", sub(pi, "last_payment_error")["code"], "card_declined")

	ev := e.event("payment_intent.payment_failed")
	want(t, "event id", ev["id"], pi["id"])
	want(t, "event last_payment_error", sub(ev, "last_payment_error")["code"], "card_declined")

	// The attempt left a FAILED charge behind as latest_charge.
	status, ch := e.get("/v1/charges/" + str(pi["latest_charge"]))
	want(t, "charge status code", status, 200)
	want(t, "charge.status", ch["status"], "failed")
	want(t, "charge.paid", ch["paid"], false)
	want(t, "charge.failure_code", ch["failure_code"], "card_declined")
	want(t, "charge.receipt_url", ch["receipt_url"], nil)

	// The insufficient-funds card declines through the /confirm path too.
	pm2 := e.card("4000000000009995")
	want(t, "pm2 brand", sub(pm2, "card")["brand"], "visa")
	_, pi2 := e.post("/v1/payment_intents", form("amount", "500", "currency", "usd", "customer", cus))
	want(t, "unconfirmed status", pi2["status"], "requires_payment_method")
	status, out = e.post("/v1/payment_intents/"+str(pi2["id"])+"/confirm", form("payment_method", str(pm2["id"])))
	want(t, "confirm decline status", status, 402)
	want(t, "confirm decline code", sub(out, "error")["code"], "card_declined")
	e.event("payment_intent.payment_failed")

	// A payment_method without confirm sits in requires_confirmation.
	_, pi3 := e.post("/v1/payment_intents", form("amount", "500", "currency", "usd", "payment_method", str(pm2["id"])))
	want(t, "requires_confirmation", pi3["status"], "requires_confirmation")
}

func testSetupIntent(t *testing.T, e *env) {
	cus := e.customer()
	status, si := e.post("/v1/setup_intents", form(
		"customer", cus, "usage", "off_session", "payment_method_types[0]", "card", "metadata[wallet]", "w_1"))
	want(t, "create status", status, 200)
	if !strings.HasPrefix(str(si["id"]), "seti_fake") {
		t.Fatalf("setup intent id %q", si["id"])
	}
	want(t, "si.object", si["object"], "setup_intent")
	want(t, "si.status", si["status"], "requires_payment_method")
	want(t, "si.customer", si["customer"], cus)
	want(t, "si.usage", si["usage"], "off_session")
	want(t, "si.livemode", si["livemode"], false)
	want(t, "si.payment_method", si["payment_method"], nil)
	want(t, "si.metadata", sub(si, "metadata")["wallet"], "w_1")
	if !strings.HasPrefix(str(si["client_secret"]), str(si["id"])+"_secret_") {
		t.Fatalf("client_secret %q", si["client_secret"])
	}

	pm := e.card("5555555555554444")
	want(t, "mastercard brand", sub(pm, "card")["brand"], "mastercard")
	status, res := e.post("/_control/confirm?intent="+str(si["id"])+"&payment_method="+str(pm["id"]), nil)
	want(t, "control confirm status", status, 200)
	want(t, "control delivered", res["delivered"], true)
	want(t, "control event_type", res["event_type"], "setup_intent.succeeded")
	want(t, "control webhook_status", num(res["webhook_status"]), 200)
	ev := e.event("setup_intent.succeeded")
	want(t, "event payment_method is a bare id", ev["payment_method"], pm["id"])

	status, got := e.get("/v1/setup_intents/" + str(si["id"]) + "?expand[]=payment_method")
	want(t, "retrieve status", status, 200)
	want(t, "si.status after", got["status"], "succeeded")
	want(t, "expanded pm id", sub(got, "payment_method")["id"], pm["id"])
	want(t, "expanded pm attached", sub(got, "payment_method")["customer"], cus)

	_, pms := e.get("/v1/payment_methods?customer=" + cus + "&type=card")
	want(t, "listed cards", len(list(pms)), 1)

	// Default card, refused until attached — here it is attached.
	status, c := e.post("/v1/customers/"+cus, form("invoice_settings[default_payment_method]", str(pm["id"])))
	want(t, "set default status", status, 200)
	want(t, "default pm", sub(c, "invoice_settings")["default_payment_method"], pm["id"])
	_, c = e.get("/v1/customers/" + cus)
	want(t, "default pm read back", sub(c, "invoice_settings")["default_payment_method"], pm["id"])

	// A foreign card cannot become the default.
	other := e.card("4242424242424242")
	status, _ = e.post("/v1/customers/"+cus, form("invoice_settings[default_payment_method]", str(other["id"])))
	want(t, "foreign default refused", status, 400)

	// Detach: gone from the list, default cleared, event delivered, still readable.
	status, det := e.post("/v1/payment_methods/"+str(pm["id"])+"/detach", form())
	want(t, "detach status", status, 200)
	want(t, "detached customer", det["customer"], nil)
	ev = e.event("payment_method.detached")
	want(t, "detached event id", ev["id"], pm["id"])
	_, pms = e.get("/v1/payment_methods?customer=" + cus + "&type=card")
	want(t, "listed cards after detach", len(list(pms)), 0)
	_, c = e.get("/v1/customers/" + cus)
	want(t, "default cleared", sub(c, "invoice_settings")["default_payment_method"], nil)
	status, _ = e.get("/v1/payment_methods/" + str(pm["id"]))
	want(t, "detached still retrievable", status, 200)
	status, _ = e.post("/v1/payment_methods/"+str(pm["id"])+"/attach", form("customer", cus))
	want(t, "re-attach refused", status, 400)

	// Explicit attach of the other card, then it lists.
	status, att := e.post("/v1/payment_methods/"+str(other["id"])+"/attach", form("customer", cus))
	want(t, "attach status", status, 200)
	want(t, "attached customer", att["customer"], cus)
	_, pms = e.get("/v1/payment_methods?customer=" + cus + "&type=card")
	want(t, "listed after attach", len(list(pms)), 1)
}

func testIdempotency(t *testing.T, e *env) {
	body := form("type", "card", "card[number]", "4242424242424242", "card[exp_month]", "1", "card[exp_year]", "2030")
	hdr := map[string]string{"Idempotency-Key": "k-1"}
	status, _, first, raw1 := e.do(http.MethodPost, "/v1/payment_methods", body, hdr)
	want(t, "first status", status, 200)
	status, h, second, raw2 := e.do(http.MethodPost, "/v1/payment_methods", body, hdr)
	want(t, "replay status", status, 200)
	want(t, "replay id", second["id"], first["id"])
	want(t, "replay bytes", string(raw2), string(raw1))
	want(t, "Idempotent-Replayed", h.Get("Idempotent-Replayed"), "true")

	body.Set("card[number]", "5555555555554444")
	status, _, out, _ := e.do(http.MethodPost, "/v1/payment_methods", body, hdr)
	want(t, "mismatch status", status, 400)
	want(t, "mismatch type", sub(out, "error")["type"], "idempotency_error")

	// Keys are scoped per endpoint: the same key elsewhere is a fresh request.
	status, _, _, _ = e.do(http.MethodPost, "/v1/setup_intents", form("usage", "off_session"), hdr)
	want(t, "same key other endpoint", status, 200)

	// A declined confirm is remembered too, 402 and all, and its webhook is
	// not sent twice.
	bad := e.card("4000000000000002")
	piBody := form("amount", "700", "currency", "usd", "payment_method", str(bad["id"]), "confirm", "true")
	piHdr := map[string]string{"Idempotency-Key": "k-2"}
	status, _, _, rawA := e.do(http.MethodPost, "/v1/payment_intents", piBody, piHdr)
	want(t, "decline status", status, 402)
	e.event("payment_intent.payment_failed")
	status, _, _, rawB := e.do(http.MethodPost, "/v1/payment_intents", piBody, piHdr)
	want(t, "decline replay status", status, 402)
	want(t, "decline replay bytes", string(rawB), string(rawA))
	e.noEvent()

	// A successful confirm replays without minting a second charge.
	good := e.card("4242424242424242")
	okBody := form("amount", "800", "currency", "usd", "payment_method", str(good["id"]), "confirm", "true")
	okHdr := map[string]string{"Idempotency-Key": "k-3"}
	_, _, a, _ := e.do(http.MethodPost, "/v1/payment_intents", okBody, okHdr)
	e.event("payment_intent.succeeded")
	_, _, b, _ := e.do(http.MethodPost, "/v1/payment_intents", okBody, okHdr)
	want(t, "success replay id", b["id"], a["id"])
	want(t, "success replay charge", b["latest_charge"], a["latest_charge"])
	e.noEvent()
	_, state := e.get("/_control/state")
	want(t, "charges minted", len(state["charges"].([]any)), 2)
}

func testRequiresAction(t *testing.T, e *env) {
	cus := e.customer()
	pm := e.card("4000002500003155")
	status, pi := e.post("/v1/payment_intents", form(
		"amount", "3000", "currency", "usd", "customer", cus, "payment_method", str(pm["id"]), "confirm", "true"))
	want(t, "status code", status, 200)
	want(t, "pi.status", pi["status"], "requires_action")
	want(t, "next_action.type", sub(pi, "next_action")["type"], "use_stripe_sdk")
	want(t, "no charge yet", pi["latest_charge"], nil)
	e.event("payment_intent.requires_action")

	// A retrieve keeps it parked; the card stays scripted for every intent.
	_, again := e.get("/v1/payment_intents/" + str(pi["id"]))
	want(t, "still parked", again["status"], "requires_action")

	// The customer completes 3DS.
	status, res := e.post("/_control/confirm?intent="+str(pi["id"]), nil)
	want(t, "control status", status, 200)
	want(t, "control event", res["event_type"], "payment_intent.succeeded")
	want(t, "control webhook", num(res["webhook_status"]), 200)
	ev := e.event("payment_intent.succeeded")
	if str(ev["latest_charge"]) == "" {
		t.Fatalf("succeeded event without latest_charge: %v", ev)
	}
	_, done := e.get("/v1/payment_intents/" + str(pi["id"]))
	want(t, "done status", done["status"], "succeeded")
	want(t, "next_action cleared", done["next_action"], nil)

	// Off-session with the same card: Stripe refuses with
	// authentication_required and leaves the intent in requires_action.
	status, out := e.post("/v1/payment_intents", form(
		"amount", "3000", "currency", "usd", "customer", cus, "payment_method", str(pm["id"]),
		"confirm", "true", "off_session", "true"))
	want(t, "off_session status", status, 402)
	want(t, "off_session code", sub(out, "error")["code"], "authentication_required")
	want(t, "off_session pi status", sub(sub(out, "error"), "payment_intent")["status"], "requires_action")
	e.event("payment_intent.requires_action")

	// _control/require-action parks any live intent; _control/decline fails it.
	_, fresh := e.post("/v1/payment_intents", form("amount", "100", "currency", "usd", "payment_method", str(e.card("4242424242424242")["id"])))
	status, res = e.post("/_control/require-action?intent="+str(fresh["id"]), nil)
	want(t, "require-action status", status, 200)
	want(t, "require-action event", res["event_type"], "payment_intent.requires_action")
	e.event("payment_intent.requires_action")
	status, res = e.post("/_control/decline?intent="+str(fresh["id"]), nil)
	want(t, "decline status", status, 200)
	want(t, "decline event", res["event_type"], "payment_intent.payment_failed")
	ev = e.event("payment_intent.payment_failed")
	want(t, "declined code", sub(ev, "last_payment_error")["code"], "card_declined")
	_, failed := e.get("/v1/payment_intents/" + str(fresh["id"]))
	want(t, "declined status", failed["status"], "requires_payment_method")
}

func testScriptedCard(t *testing.T, e *env) {
	cus := e.customer()
	pm := e.card("4242424242424242")
	e.post("/v1/payment_methods/"+str(pm["id"])+"/attach", form("customer", cus))

	status, res := e.post("/_control/decline?pm="+str(pm["id"]), nil)
	want(t, "script status", status, 200)
	want(t, "script", res["script"], "decline")

	// The auto top-up job's confirm, made long after the card was scripted.
	status, out := e.post("/v1/payment_intents", form(
		"amount", "2000", "currency", "usd", "customer", cus, "payment_method", str(pm["id"]),
		"confirm", "true", "off_session", "true"))
	want(t, "scripted decline", status, 402)
	want(t, "scripted code", sub(out, "error")["code"], "card_declined")
	e.event("payment_intent.payment_failed")

	// Clearing the script: the next confirm goes through.
	status, _ = e.post("/_control/confirm?pm="+str(pm["id"]), nil)
	want(t, "clear status", status, 200)
	pi := sub(sub(out, "error"), "payment_intent")
	status, ok := e.post("/v1/payment_intents/"+str(pi["id"])+"/confirm", form())
	want(t, "retry status", status, 200)
	want(t, "retry succeeded", ok["status"], "succeeded")
	e.event("payment_intent.succeeded")

	_, state := e.get("/_control/state")
	for _, k := range []string{"sessions", "charges", "customers", "payment_methods", "setup_intents", "payment_intents"} {
		if _, ok := state[k]; !ok {
			t.Fatalf("_control/state lacks %s: %v", k, state)
		}
	}
	want(t, "state payment_intents", len(state["payment_intents"].([]any)), 1)
	want(t, "state payment_methods", len(state["payment_methods"].([]any)), 1)
}

func testCheckoutEmitsBoth(t *testing.T, e *env) {
	cus := e.customer()
	status, sess := e.post("/v1/checkout/sessions", form(
		"line_items[0][price_data][unit_amount]", "1000", "line_items[0][price_data][currency]", "usd",
		"customer", cus, "success_url", "http://app.test/done?session_id={CHECKOUT_SESSION_ID}",
		"metadata[tokamak_deposit_id]", "dep_9", "payment_intent_data[metadata][tokamak_deposit_id]", "dep_9"))
	want(t, "session status", status, 200)
	piID := str(sub(sess, "payment_intent")["id"])

	status, res := e.post("/_control/pay?session="+str(sess["id"]), nil)
	want(t, "pay status", status, 200)
	want(t, "primary event", res["event_type"], "checkout.session.completed")
	want(t, "primary webhook", num(res["webhook_status"]), 200)
	also, _ := res["also"].([]any)
	want(t, "also count", len(also), 1)
	want(t, "also event", also[0].(map[string]any)["event_type"], "payment_intent.succeeded")

	first, second := e.next(), e.next()
	want(t, "first type", first.Type, "payment_intent.succeeded")
	want(t, "second type", second.Type, "checkout.session.completed")
	pi := sub(first.Event["data"], "object")
	want(t, "pi id", pi["id"], piID)
	want(t, "pi metadata from payment_intent_data", sub(pi, "metadata")["tokamak_deposit_id"], "dep_9")
	want(t, "pi amount", num(pi["amount"]), 1000)
	chID := str(pi["latest_charge"])
	if chID == "" {
		t.Fatalf("checkout pi event without latest_charge: %v", pi)
	}

	// The checkout charge wears the default card and has a receipt.
	_, ch := e.get("/v1/charges/" + chID)
	want(t, "receipt_url", ch["receipt_url"], e.base+"/receipts/"+chID)
	want(t, "default card", sub(sub(ch, "payment_method_details"), "card")["last4"], "4242")

	// Paying again re-announces the same charge (the receiver's dedupe case).
	e.post("/_control/pay?session="+str(sess["id"]), nil)
	again := e.event("payment_intent.succeeded")
	want(t, "same charge", again["latest_charge"], chID)
	_, state := e.get("/_control/state")
	want(t, "one charge", len(state["charges"].([]any)), 1)
}

func testSetupPage(t *testing.T, e *env) {
	cus := e.customer()
	_, si := e.post("/v1/setup_intents", form("customer", cus, "usage", "off_session"))
	ret := url.QueryEscape("http://app.test/cards?from=fake")
	status, _, _, raw := e.do(http.MethodGet, "/setup/"+str(si["id"])+"?return_url="+ret, nil, nil)
	want(t, "page status", status, 200)
	if !strings.Contains(string(raw), "fakestripe-save-card") {
		t.Fatalf("setup page lacks the button: %s", raw)
	}

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Post(e.base+"/setup/"+str(si["id"])+"/confirm?return_url="+ret, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want(t, "redirect status", resp.StatusCode, 303)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	want(t, "redirect host", loc.Host, "app.test")
	want(t, "redirect keeps query", loc.Query().Get("from"), "fake")
	want(t, "redirect setup_intent", loc.Query().Get("setup_intent"), si["id"])
	want(t, "redirect status param", loc.Query().Get("redirect_status"), "succeeded")
	ev := e.event("setup_intent.succeeded")
	want(t, "event id", ev["id"], si["id"])
	_, pms := e.get("/v1/payment_methods?customer=" + cus + "&type=card")
	want(t, "saved card", len(list(pms)), 1)
	want(t, "saved last4", sub(list(pms)[0], "card")["last4"], "4242")
}

func testCORS(t *testing.T, e *env) {
	for _, p := range []string{"/v1/payment_methods", "/v1/payment_methods/pm_x/attach",
		"/v1/setup_intents/seti_x", "/v1/payment_intents/pi_x/confirm", "/_control/confirm"} {
		status, h, _, _ := e.do(http.MethodOptions, p, nil, map[string]string{"Origin": "http://localhost:5173"})
		want(t, "preflight "+p, status, 204)
		want(t, "allow-origin "+p, h.Get("Access-Control-Allow-Origin"), "*")
		if !strings.Contains(h.Get("Access-Control-Allow-Headers"), "Idempotency-Key") {
			t.Fatalf("allow-headers on %s: %q", p, h.Get("Access-Control-Allow-Headers"))
		}
	}
	// An actual (non-preflight) browser request carries the header too.
	_, h, _, _ := e.do(http.MethodGet, "/v1/payment_methods/pm_missing", nil, nil)
	want(t, "actual request allow-origin", h.Get("Access-Control-Allow-Origin"), "*")
	// Creating a payment intent, and reading charges, stay server-only. So does
	// every control endpoint except confirm: nothing in a browser needs them, and
	// with the compose override listening on every container interface a page a
	// developer happens to visit should not be able to read the fake's state.
	for _, p := range []string{"/v1/payment_intents", "/v1/payment_intents/pi_x", "/v1/charges/ch_x", "/v1/customers",
		"/_control/pay", "/_control/state", "/_control/decline", "/_control/dispute", "/_control/external-refund", "/_control/require-action"} {
		_, h, _, _ := e.do(http.MethodOptions, p, nil, nil)
		want(t, "no cors on "+p, h.Get("Access-Control-Allow-Origin"), "")
	}
}

// TestExpandAcceptsEveryClientParameterShape pins the fidelity property that
// matters most about this fake: Stripe's own clients disagree about how to
// serialise `expand`. curl and the JS SDK send `expand[]=x`; the GO SDK — the
// one the billing service uses — sends indexed keys, `expand[0]=x`. Reading
// only the bracket form made every retrieve from the service come back with
// `latest_charge` as a bare id, so the receipt url and the card brand were
// simply absent and the deposit settled without them. Nothing failed anywhere:
// the fake invented an integration bug production does not have.
func TestExpandAcceptsEveryClientParameterShape(t *testing.T) {
	e := newEnv(t)
	pm := e.card("4242424242424242")
	code, pi := e.post("/v1/payment_intents", form(
		"amount", "1200", "currency", "usd", "customer", e.customer(),
		"payment_method", str(pm["id"]), "confirm", "true"))
	want(t, "payment intent created", code, 200)
	id := str(pi["id"])
	if str(pi["status"]) != "succeeded" {
		t.Fatalf("intent did not succeed: %v", pi)
	}
	e.next() // drain payment_intent.succeeded

	for _, q := range []string{
		"expand[]=latest_charge",
		"expand[0]=latest_charge",
		"expand[0]=latest_charge&expand[1]=latest_charge.balance_transaction",
		"expand=latest_charge",
	} {
		code, got := e.get("/v1/payment_intents/" + id + "?" + q)
		want(t, "retrieve "+q, code, 200)
		ch, ok := got["latest_charge"].(map[string]any)
		if !ok {
			t.Fatalf("%s: latest_charge came back unexpanded (%T); the Go SDK's shape must expand too",
				q, got["latest_charge"])
		}
		if str(ch["receipt_url"]) == "" {
			t.Errorf("%s: the expanded charge carries no receipt_url", q)
		}
	}

	// With NO expansion asked for it stays a bare id, as Stripe does.
	code, got := e.get("/v1/payment_intents/" + id)
	want(t, "retrieve without expand", code, 200)
	if _, expanded := got["latest_charge"].(map[string]any); expanded {
		t.Error("latest_charge must stay a bare id when no expansion was asked for")
	}
}

// TestNewNonceSurvivesAFastRestart pins the nonce's shape and the property the
// crash-loop fix bought: two processes started within the same second must not
// mint the same ids. The first cut used whole seconds, so a restart inside one
// second replayed the ids of the run it replaced.
func TestNewNonceSurvivesAFastRestart(t *testing.T) {
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		n := newNonce()
		if len(n) != 12 {
			t.Fatalf("nonce %q is %d characters, want 12", n, len(n))
		}
		for _, r := range n {
			if !strings.ContainsRune("0123456789abcdef", r) {
				t.Fatalf("nonce %q is not lowercase hex", n)
			}
		}
		if _, dup := seen[n]; dup {
			t.Fatalf("nonce %q was minted twice within one second", n)
		}
		seen[n] = struct{}{}
	}
}

// TestReturnURLMustBeAnAbsoluteHTTPURL — the setup page's return_url and the pay
// page's success_url/cancel_url are browser redirects, so only an absolute
// http(s) URL with a host is followed.
func TestReturnURLMustBeAnAbsoluteHTTPURL(t *testing.T) {
	for _, ok := range []string{"http://localhost:3001/settings", "https://app.example/billing?x=1"} {
		if _, good := safeReturnURL(ok); !good {
			t.Errorf("%q must be accepted", ok)
		}
	}
	for _, bad := range []string{"javascript:alert(1)", "/settings", "settings", "", "ftp://x/y", "http:///nohost"} {
		if _, good := safeReturnURL(bad); good {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func testPayPage(t *testing.T, e *env) {
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string) *http.Response {
		t.Helper()
		resp, err := noFollow.Post(e.base+path, "application/x-www-form-urlencoded", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	session := func(successURL, cancelURL string) string {
		t.Helper()
		status, sess := e.post("/v1/checkout/sessions", form(
			"line_items[0][price_data][unit_amount]", "1000", "line_items[0][price_data][currency]", "usd",
			"customer", e.customer(), "success_url", successURL, "cancel_url", cancelURL))
		want(t, "session status", status, 200)
		return str(sess["id"])
	}

	// The happy path: the page renders, Pay delivers both webhooks and lands on
	// success_url with the session id substituted for {CHECKOUT_SESSION_ID}.
	id := session("http://app.test/done?session_id={CHECKOUT_SESSION_ID}", "http://app.test/cancelled")
	status, _, _, raw := e.do(http.MethodGet, "/pay/"+id, nil, nil)
	want(t, "page status", status, 200)
	if !strings.Contains(string(raw), "fakestripe-pay") {
		t.Fatalf("pay page lacks the button: %s", raw)
	}
	resp := post("/pay/" + id + "/confirm")
	want(t, "confirm redirect status", resp.StatusCode, 303)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	want(t, "confirm redirect host", loc.Host, "app.test")
	want(t, "confirm redirect substitutes the session id", loc.Query().Get("session_id"), id)
	first, second := e.next(), e.next()
	want(t, "first type", first.Type, "payment_intent.succeeded")
	want(t, "second type", second.Type, "checkout.session.completed")

	// Cancel expires an open session and follows cancel_url.
	id = session("http://app.test/done", "http://app.test/cancelled?from=fake")
	resp = post("/pay/" + id + "/cancel")
	want(t, "cancel redirect status", resp.StatusCode, 303)
	loc, _ = url.Parse(resp.Header.Get("Location"))
	want(t, "cancel redirect host", loc.Host, "app.test")
	want(t, "cancel redirect keeps query", loc.Query().Get("from"), "fake")
	_, sess := e.get("/v1/checkout/sessions/" + id)
	want(t, "cancelled session status", sess["status"], "expired")

	// The return URLs are whatever the session's creator sent. A scheme a
	// browser would execute, or a bare path, is refused at the redirect — the
	// same rule the setup page applies to return_url — instead of being issued.
	for _, bad := range []struct{ success, cancel, action, label string }{
		{"javascript:alert(1)", "http://app.test/c", "confirm", "javascript success_url"},
		{"/done", "http://app.test/c", "confirm", "relative success_url"},
		{"http://app.test/done", "javascript:alert(1)", "cancel", "javascript cancel_url"},
		{"http://app.test/done", "cancelled", "cancel", "relative cancel_url"},
	} {
		id := session(bad.success, bad.cancel)
		resp := post("/pay/" + id + "/" + bad.action)
		want(t, bad.label+" status", resp.StatusCode, 400)
		want(t, bad.label+" issues no Location", resp.Header.Get("Location"), "")
		if bad.action == "confirm" {
			// The payment itself still happened — the webhooks went out before the
			// redirect was refused — so drain them to keep the receiver in step.
			e.next()
			e.next()
		}
	}

	// A session that is not there is a 404 on every leg, including the one
	// markPaid answers for after the outer lookup released the lock.
	want(t, "missing session confirm", post("/pay/cs_missing/confirm").StatusCode, 404)
	if events, ok := e.s.markPaid("cs_missing"); ok || events != nil {
		t.Fatalf("markPaid on a missing session: events=%v ok=%v", events, ok)
	}
}

// testClientSecretOnConfirm pins the check Stripe applies to /confirm and this
// stub used to skip: a browser (publishable key) must present the intent's
// client_secret, any caller that presents one must present the right one, and
// the secret-key path — stripe-go, which never sends it — is not asked.
func testClientSecretOnConfirm(t *testing.T, e *env) {
	cus := e.customer()
	pm := e.card("4242424242424242")
	status, pi := e.post("/v1/payment_intents", form(
		"amount", "1000", "currency", "usd", "customer", cus, "payment_method_types[0]", "card"))
	want(t, "create status", status, 200)
	secret := str(pi["client_secret"])
	if secret == "" {
		t.Fatal("the intent carries no client_secret")
	}
	path := "/v1/payment_intents/" + str(pi["id"]) + "/confirm"

	// A wrong secret is refused whoever presents it.
	status, out := e.post(path, form("payment_method", str(pm["id"]), "client_secret", secret+"x"))
	want(t, "wrong secret status", status, 401)
	want(t, "wrong secret code", sub(out, "error")["code"], "PaymentIntent_authentication_failure")

	// A publishable-key caller with no secret at all is refused.
	status, _, out, _ = e.do(http.MethodPost, path, form("payment_method", str(pm["id"])),
		map[string]string{"Authorization": "Bearer pk_test_fake"})
	want(t, "publishable without secret status", status, 401)
	want(t, "publishable without secret code", sub(out, "error")["code"], "PaymentIntent_authentication_failure")

	// The right secret confirms.
	status, out = e.post(path, form("payment_method", str(pm["id"]), "client_secret", secret))
	want(t, "right secret status", status, 200)
	want(t, "right secret confirmed", out["status"], "succeeded")
}
