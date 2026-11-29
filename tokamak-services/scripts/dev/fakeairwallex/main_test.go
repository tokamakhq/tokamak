package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The fake's own contract: what airwallexgw reads, signed the way airwallexgw
// verifies. A receiver stands in for billing and checks the HMAC.

const testSecret = "awx_whsec_test"

type hook struct {
	Name string
	Body map[string]any
}

type env struct {
	t     *testing.T
	s     *server
	base  string
	token string
	hooks chan hook
}

func newEnv(t *testing.T) *env {
	t.Helper()
	hooks := make(chan hook, 64)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts, sig := r.Header.Get("x-timestamp"), r.Header.Get("x-signature")
		mac := hmac.New(sha256.New, []byte(testSecret))
		mac.Write([]byte(ts))
		mac.Write(body)
		if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(sig)) {
			t.Errorf("webhook signature does not verify (ts=%q)", ts)
			w.WriteHeader(400)
			return
		}
		var ev map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		_ = dec.Decode(&ev)
		name, _ := ev["name"].(string)
		hooks <- hook{Name: name, Body: ev}
		w.WriteHeader(200)
	}))
	t.Cleanup(receiver.Close)
	s := newServer("cid", "key", receiver.URL, testSecret, "", 0)
	fake := httptest.NewServer(s.routes())
	t.Cleanup(fake.Close)
	s.publicURL = fake.URL
	e := &env{t: t, s: s, base: fake.URL, hooks: hooks}
	status, out := e.call(http.MethodPost, "/api/v1/authentication/login", nil, map[string]string{"x-client-id": "cid", "x-api-key": "key"})
	if status != 200 || out["token"] == "" {
		t.Fatalf("login: %d %v", status, out)
	}
	e.token, _ = out["token"].(string)
	return e
}

func (e *env) call(method, path string, body any, headers map[string]string) (int, map[string]any) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, e.base+path, r)
	req.Header.Set("Content-Type", "application/json")
	if e.token != "" {
		req.Header.Set("Authorization", "Bearer "+e.token)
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
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&out)
	return resp.StatusCode, out
}

func (e *env) api(method, path string, body any) map[string]any {
	e.t.Helper()
	status, out := e.call(method, path, body, nil)
	if status/100 != 2 {
		e.t.Fatalf("%s %s: %d %v", method, path, status, out)
	}
	return out
}

func (e *env) control(path string) map[string]any {
	e.t.Helper()
	status, out := e.call(http.MethodPost, path, nil, nil)
	if status != 200 {
		e.t.Fatalf("control %s: %d %v", path, status, out)
	}
	return out
}

func (e *env) next(name string) hook {
	e.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case h := <-e.hooks:
			if h.Name == name {
				return h
			}
		case <-deadline:
			e.t.Fatalf("no %s webhook arrived", name)
		}
	}
}

func str(v any) string { s, _ := v.(string); return s }

func object(h hook) map[string]any {
	data, _ := h.Body["data"].(map[string]any)
	obj, _ := data["object"].(map[string]any)
	return obj
}

func (e *env) customer() string {
	return str(e.api(http.MethodPost, "/api/v1/pa/customers/create", map[string]any{
		"request_id": "cus-" + e.s.nonce, "merchant_customer_id": "wal_1", "metadata": map[string]string{"tokamak_wallet_id": "wal_1"},
	})["id"])
}

func (e *env) intent(cus, reqID string) map[string]any {
	return e.api(http.MethodPost, "/api/v1/pa/payment_intents/create", map[string]any{
		"request_id": reqID, "amount": json.Number("10.50"), "currency": "USD", "merchant_order_id": "dep_1",
		"customer_id": cus, "metadata": map[string]string{"tokamak_deposit_id": "dep_1", "tokamak_livemode": "false"},
	})
}

func TestLoginDistinguishesRejectionFromOutageAndGatesTheAPI(t *testing.T) {
	e := newEnv(t)
	if status, _ := e.call(http.MethodPost, "/api/v1/authentication/login", nil, map[string]string{"x-client-id": "cid", "x-api-key": "wrong"}); status != 401 {
		t.Fatalf("a wrong key must be 401, got %d", status)
	}
	e.control("/_control/outage?login=503")
	if status, _ := e.call(http.MethodPost, "/api/v1/authentication/login", nil, map[string]string{"x-client-id": "cid", "x-api-key": "key"}); status != 503 {
		t.Fatalf("a scripted outage must be 503, got %d", status)
	}
	e.control("/_control/outage?login=0")
	tok := e.token
	e.token = ""
	if status, _ := e.call(http.MethodGet, "/api/v1/pa/customers", nil, nil); status != 401 {
		t.Fatalf("the API without a bearer must be 401, got %d", status)
	}
	e.token = tok
}

func TestRequestIDReplaysTheSameBodyAndRefusesAnotherOne(t *testing.T) {
	e := newEnv(t)
	first := e.customer()
	again := e.api(http.MethodPost, "/api/v1/pa/customers/create", map[string]any{
		"request_id": "cus-" + e.s.nonce, "merchant_customer_id": "wal_1", "metadata": map[string]string{"tokamak_wallet_id": "wal_1"},
	})
	if str(again["id"]) != first {
		t.Fatalf("same request_id and body must replay %s, got %s", first, str(again["id"]))
	}
	status, out := e.call(http.MethodPost, "/api/v1/pa/customers/create", map[string]any{
		"request_id": "cus-" + e.s.nonce, "merchant_customer_id": "wal_OTHER",
	}, nil)
	if status != 400 || str(out["code"]) != "request_id_reused" {
		t.Fatalf("same request_id with another body must be refused, got %d %v", status, out)
	}
	list := e.api(http.MethodGet, "/api/v1/pa/customers?merchant_customer_id=wal_1", nil)
	if items, _ := list["items"].([]any); len(items) != 1 {
		t.Fatalf("lookup by merchant_customer_id = %v", list)
	}
	secret := e.api(http.MethodGet, "/api/v1/pa/customers/"+first+"/generate_client_secret", nil)
	if str(secret["client_secret"]) == "" {
		t.Fatal("no customer client secret")
	}
}

func TestPayDeclineAndCancelFollowTheIntentLifecycle(t *testing.T) {
	e := newEnv(t)
	cus := e.customer()
	pi := e.intent(cus, "int-1")
	if str(pi["status"]) != "REQUIRES_PAYMENT_METHOD" || str(pi["client_secret"]) == "" || fmt.Sprint(pi["amount"]) != "10.50" {
		t.Fatalf("created intent = %v", pi)
	}
	id := str(pi["id"])
	// A decline leaves the intent PAYABLE with last_error (MP-16's premise).
	res := e.control("/_control/decline?intent=" + id)
	if fmt.Sprint(res["webhook_status"]) != "200" {
		t.Fatalf("decline delivery = %v", res)
	}
	e.next("payment_attempt.failed_to_process")
	failed := object(e.next("payment_intent.payment_failed"))
	if str(failed["status"]) != "REQUIRES_PAYMENT_METHOD" || failed["last_error"] == nil {
		t.Fatalf("payment_failed object = %v", failed)
	}
	// Then the customer pays: SUCCEEDED with captured_amount == amount.
	e.control("/_control/pay?intent=" + id + "&card=5555555555554444")
	e.next("payment_attempt.settled")
	paid := object(e.next("payment_intent.succeeded"))
	if str(paid["status"]) != "SUCCEEDED" || fmt.Sprint(paid["captured_amount"]) != "10.50" {
		t.Fatalf("succeeded object = %v", paid)
	}
	attempt, _ := paid["latest_payment_attempt"].(map[string]any)
	pm, _ := attempt["payment_method"].(map[string]any)
	card, _ := pm["card"].(map[string]any)
	if str(card["brand"]) != "MASTERCARD" || str(card["last4"]) != "4444" {
		t.Fatalf("card = %v", card)
	}
	read := e.api(http.MethodGet, "/api/v1/pa/payment_intents/"+id, nil)
	if str(read["status"]) != "SUCCEEDED" || read["last_error"] != nil {
		t.Fatalf("re-read = %v", read)
	}
	// Paying again re-announces; cancelling a paid intent is refused.
	e.control("/_control/pay?intent=" + id)
	e.next("payment_intent.succeeded")
	if status, _ := e.call(http.MethodPost, "/api/v1/pa/payment_intents/"+id+"/cancel", map[string]any{"request_id": "c"}, nil); status != 400 {
		t.Fatalf("cancelling a paid intent = %d", status)
	}
	other := str(e.intent(cus, "int-2")["id"])
	cancelled := e.api(http.MethodPost, "/api/v1/pa/payment_intents/"+other+"/cancel", map[string]any{"request_id": "c2"})
	if str(cancelled["status"]) != "CANCELLED" {
		t.Fatalf("cancel = %v", cancelled)
	}
	e.next("payment_intent.cancelled")
}

func TestConsentsVerifyChargeAndFollowTheirScripts(t *testing.T) {
	e := newEnv(t)
	cus := e.customer()
	c := e.api(http.MethodPost, "/api/v1/pa/payment_consents/create", map[string]any{
		"request_id": "cst-1", "customer_id": cus, "next_triggered_by": "merchant",
		"metadata": map[string]string{"tokamak_setup_operation": "setup-1"},
	})
	cid := str(c["id"])
	if str(c["status"]) != "PENDING" || str(c["client_secret"]) == "" {
		t.Fatalf("consent = %v", c)
	}
	// Unverified: a confirm is refused.
	pi := str(e.intent(cus, "int-c1")["id"])
	if status, out := e.call(http.MethodPost, "/api/v1/pa/payment_intents/"+pi+"/confirm",
		map[string]any{"request_id": "cf-0", "payment_consent_id": cid}, nil); status != 400 || str(out["code"]) != "payment_consent_not_verified" {
		t.Fatalf("confirm with a pending consent = %d %v", status, out)
	}
	e.control("/_control/verify?consent=" + cid + "&card=4242424242424242")
	verified := object(e.next("payment_consent.verified"))
	if str(verified["status"]) != "VERIFIED" {
		t.Fatalf("verified = %v", verified)
	}
	// A merchant-triggered confirm succeeds and settles.
	out := e.api(http.MethodPost, "/api/v1/pa/payment_intents/"+pi+"/confirm", map[string]any{
		"request_id": "cf-1", "payment_consent_id": cid,
		"payment_method_options": map[string]any{"card": map[string]any{"triggered_by": "merchant"}},
	})
	if str(out["status"]) != "SUCCEEDED" {
		t.Fatalf("confirm = %v", out)
	}
	e.next("payment_intent.succeeded")
	// Scripted decline: the intent stays payable with last_error; scripted 3DS:
	// REQUIRES_CUSTOMER_ACTION.
	e.control("/_control/decline?consent=" + cid)
	pi2 := str(e.intent(cus, "int-c2")["id"])
	out = e.api(http.MethodPost, "/api/v1/pa/payment_intents/"+pi2+"/confirm", map[string]any{"request_id": "cf-2", "payment_consent_id": cid})
	if str(out["status"]) != "REQUIRES_PAYMENT_METHOD" || out["last_error"] == nil {
		t.Fatalf("declined confirm = %v", out)
	}
	e.next("payment_intent.payment_failed")
	e.control("/_control/require-action?consent=" + cid)
	pi3 := str(e.intent(cus, "int-c3")["id"])
	out = e.api(http.MethodPost, "/api/v1/pa/payment_intents/"+pi3+"/confirm", map[string]any{"request_id": "cf-3", "payment_consent_id": cid})
	if str(out["status"]) != "REQUIRES_CUSTOMER_ACTION" {
		t.Fatalf("3DS confirm = %v", out)
	}
	e.next("payment_intent.requires_customer_action")
	// Paused is present and unchargeable; disabled is gone from the list.
	e.control("/_control/pause?consent=" + cid)
	list := e.api(http.MethodGet, "/api/v1/pa/payment_consents?customer_id="+cus+"&page_size=100&page_num=0", nil)
	items, _ := list["items"].([]any)
	if len(items) != 1 || str(items[0].(map[string]any)["status"]) != "PAUSED" {
		t.Fatalf("paused list = %v", list)
	}
	e.api(http.MethodPost, "/api/v1/pa/payment_consents/"+cid+"/disable", map[string]any{"request_id": "d1"})
	e.next("payment_consent.disabled")
	read := e.api(http.MethodGet, "/api/v1/pa/payment_consents/"+cid, nil)
	if str(read["status"]) != "DISABLED" {
		t.Fatalf("disabled = %v", read)
	}
}

func TestRefundsAndDisputesAgainstASettledAttempt(t *testing.T) {
	e := newEnv(t)
	cus := e.customer()
	id := str(e.intent(cus, "int-r1")["id"])
	e.control("/_control/pay?intent=" + id)
	paid := object(e.next("payment_intent.succeeded"))
	attempt := str(paid["latest_payment_attempt"].(map[string]any)["id"])

	// Our own refund: RECEIVED on create, SUCCEEDED (settle delay 0) with its event.
	ref := e.api(http.MethodPost, "/api/v1/pa/refunds/create", map[string]any{
		"request_id": "rf-1", "payment_attempt_id": attempt, "amount": json.Number("4.00"),
		"metadata": map[string]string{"tokamak_refund_order_id": "ro_1"},
	})
	if str(ref["status"]) != "RECEIVED" || fmt.Sprint(ref["amount"]) != "4.00" {
		t.Fatalf("refund create = %v", ref)
	}
	e.next("refund.received")
	settled := object(e.next("refund.succeeded"))
	if str(settled["status"]) != "SUCCEEDED" || str(settled["payment_attempt_id"]) != attempt {
		t.Fatalf("refund.succeeded = %v", settled)
	}
	// Over-refund refused; the attempt's refunded_amount reflects the total.
	if status, _ := e.call(http.MethodPost, "/api/v1/pa/refunds/create", map[string]any{
		"request_id": "rf-2", "payment_attempt_id": attempt, "amount": json.Number("7.00"),
	}, nil); status != 400 {
		t.Fatalf("over-refund = %d", status)
	}
	e.control("/_control/external-refund?attempt=" + attempt + "&amount=1.50")
	ext := object(e.next("refund.succeeded"))
	if ext["metadata"].(map[string]any)["tokamak_refund_order_id"] != nil {
		t.Fatal("a dashboard refund carries no metadata of ours")
	}
	at := e.api(http.MethodGet, "/api/v1/pa/payment_attempts/"+attempt, nil)
	if fmt.Sprint(at["refunded_amount"]) != "5.50" || fmt.Sprint(at["captured_amount"]) != "10.50" {
		t.Fatalf("attempt after refunds = %v", at)
	}
	list := e.api(http.MethodGet, "/api/v1/pa/refunds?payment_attempt_id="+attempt+"&page_size=100&page_num=0", nil)
	if items, _ := list["items"].([]any); len(items) != 2 || list["has_more"] != false {
		t.Fatalf("refund list = %v", list)
	}

	// A dispute: default CHARGEBACK / REQUIRES_RESPONSE, then WON.
	e.control("/_control/dispute?intent=" + id)
	opened := object(e.next("payment_dispute.requires_response"))
	if str(opened["stage"]) != "CHARGEBACK" || str(opened["payment_attempt_id"]) != attempt || fmt.Sprint(opened["amount"]) != "10.50" {
		t.Fatalf("dispute = %v", opened)
	}
	dsp := str(opened["id"])
	byIntent := e.api(http.MethodGet, "/api/v1/pa/payment_disputes?payment_intent_id="+id+"&size=200", nil)
	if items, _ := byIntent["items"].([]any); len(items) != 1 {
		t.Fatalf("disputes by intent = %v", byIntent)
	}
	e.control("/_control/dispute-move?dispute=" + dsp + "&status=WON")
	won := object(e.next("payment_dispute.won"))
	if str(won["status"]) != "WON" {
		t.Fatalf("won = %v", won)
	}
	// The discovery window lists by updated_at with cursor paging.
	e.control("/_control/dispute?intent=" + id + "&stage=RFI&status=REQUIRES_RESPONSE")
	e.next("payment_dispute.requires_response")
	from := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	to := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	page1 := e.api(http.MethodGet, "/api/v1/pa/payment_disputes?from_updated_at="+from+"&to_updated_at="+to+"&size=1", nil)
	if items, _ := page1["items"].([]any); len(items) != 1 || str(page1["page_after"]) == "" {
		t.Fatalf("window page 1 = %v", page1)
	}
	page2 := e.api(http.MethodGet, "/api/v1/pa/payment_disputes?from_updated_at="+from+"&to_updated_at="+to+"&size=1&page="+str(page1["page_after"]), nil)
	if items, _ := page2["items"].([]any); len(items) != 1 || page2["page_after"] != nil {
		t.Fatalf("window page 2 = %v", page2)
	}
	empty := e.api(http.MethodGet, "/api/v1/pa/payment_disputes?from_updated_at="+to+"&to_updated_at="+to+"&size=200", nil)
	if items, _ := empty["items"].([]any); len(items) != 0 {
		t.Fatalf("a window after every update must be empty: %v", empty)
	}
}

func TestPayPageSettlesAndRedirects(t *testing.T) {
	e := newEnv(t)
	cus := e.customer()
	pi := e.api(http.MethodPost, "/api/v1/pa/payment_intents/create", map[string]any{
		"request_id": "int-p", "amount": json.Number("3.00"), "currency": "USD", "merchant_order_id": "dep_p",
		"customer_id": cus, "return_url": "http://app.example/return",
	})
	id := str(pi["id"])
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(e.base + "/pay/" + id)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("pay page: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
	resp, err = client.PostForm(e.base+"/pay/"+id, map[string][]string{"action": {"pay"}, "card": {"4242424242424242"}})
	if err != nil || resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "http://app.example/return") {
		t.Fatalf("pay POST: %v %d %s", err, resp.StatusCode, resp.Header.Get("Location"))
	}
	resp.Body.Close()
	e.next("payment_intent.succeeded")
	read := e.api(http.MethodGet, "/api/v1/pa/payment_intents/"+id, nil)
	if str(read["status"]) != "SUCCEEDED" || fmt.Sprint(read["captured_amount"]) != "3.00" {
		t.Fatalf("after pay page = %v", read)
	}
}
