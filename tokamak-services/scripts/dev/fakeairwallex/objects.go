package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The Airwallex-shaped surface: JSON in, JSON out, decimal amounts, request_id
// idempotency, cursor and page_num paging where the adapter uses each.

// ── money ───────────────────────────────────────────────────────────────────

func scaleOf(currency string) int {
	switch strings.ToUpper(currency) {
	case "JPY", "KRW", "VND":
		return 0
	}
	return 2
}

// decimal renders minor units as the decimal string Airwallex uses.
func decimal(minor int64, currency string) json.Number {
	scale := scaleOf(currency)
	neg := minor < 0
	if neg {
		minor = -minor
	}
	s := strconv.FormatInt(minor, 10)
	if scale > 0 {
		for len(s) <= scale {
			s = "0" + s
		}
		s = s[:len(s)-scale] + "." + s[len(s)-scale:]
	}
	if neg {
		s = "-" + s
	}
	return json.Number(s)
}

// minor parses a decimal amount exactly; a fraction of a minor unit is refused
// the way the real API refuses it.
func minor(n json.Number, currency string) (int64, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(n.String()))
	if !ok {
		return 0, fmt.Errorf("amount %q is not a decimal", n)
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scaleOf(currency))), nil)))
	if !r.IsInt() {
		return 0, fmt.Errorf("amount %q is not a whole number of minor units", n)
	}
	if !r.Num().IsInt64() {
		return 0, fmt.Errorf("amount %q is outside the int64 minor-unit range", n)
	}
	return r.Num().Int64(), nil
}

func awxTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05-0700") }

// ── request plumbing ────────────────────────────────────────────────────────

// body decodes the JSON request body (numbers kept as json.Number) and stashes
// the raw bytes for the idempotency comparison.
func (s *server) body(w http.ResponseWriter, r *http.Request, into any) (raw []byte, ok bool) {
	raw, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(into); err != nil {
		s.fail(w, http.StatusBadRequest, "invalid_argument", "the request body is not valid JSON: "+err.Error())
		return raw, false
	}
	return raw, true
}

type idemEntry struct {
	body   string
	status int
	answer []byte
}

// replayed answers a repeat of a create under the same (path, request_id):
// identical bytes replay the remembered answer, different bytes are refused —
// the behaviour the service's persisted-request machinery relies on.
func (s *server) replayed(w http.ResponseWriter, r *http.Request, requestID string, raw []byte) bool {
	if requestID == "" {
		return false
	}
	entry, ok := s.idem[r.URL.Path+"|"+requestID]
	if !ok {
		return false
	}
	if entry.body != string(raw) {
		s.fail(w, http.StatusBadRequest, "request_id_reused",
			"request_id "+requestID+" was already used with a different request body")
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Fake-Replayed", "true")
	w.WriteHeader(entry.status)
	_, _ = w.Write(entry.answer)
	return true
}

func (s *server) remember(r *http.Request, requestID string, raw []byte, status int, out any) {
	if requestID == "" {
		return
	}
	answer, _ := json.Marshal(out)
	answer = append(answer, '\n')
	s.idem[r.URL.Path+"|"+requestID] = idemEntry{body: string(raw), status: status, answer: answer}
}

func (s *server) fail(w http.ResponseWriter, status int, code, msg string) {
	writeStatusJSON(w, status, apiError{Code: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, v any) { writeStatusJSON(w, http.StatusOK, v) }

func writeStatusJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_control/") || strings.HasPrefix(r.URL.Path, "/pay/") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func pageParams(r *http.Request, sizeKey string) (size, num int) {
	size, _ = strconv.Atoi(r.URL.Query().Get(sizeKey))
	if size <= 0 || size > 200 {
		size = 100
	}
	num, _ = strconv.Atoi(r.URL.Query().Get("page_num"))
	return size, num
}

// ── webhooks ────────────────────────────────────────────────────────────────

// eventJSON is Airwallex's envelope: {id, name, account_id, data:{object},
// created_at, version}.
func (s *server) eventJSON(name string, object map[string]any) map[string]any {
	return map[string]any{
		"id":         s.id("evt"),
		"name":       name,
		"account_id": "acct_fake",
		"data":       map[string]any{"object": object},
		"created_at": awxTime(time.Now()),
		"version":    "2024-09-27",
	}
}

// deliver signs and POSTs one event: x-timestamp (unix ms) and x-signature =
// hex HMAC-SHA256(secret, timestamp ‖ body). Returns what the receiver said, so
// a control caller can assert the verification happened.
func (s *server) deliver(event map[string]any) map[string]any {
	body, _ := json.Marshal(event)
	res := map[string]any{"event": event}
	if s.webhookURL == "" {
		res["delivered"] = false
		return res
	}
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	req, err := http.NewRequest(http.MethodPost, s.webhookURL, bytes.NewReader(body))
	if err != nil {
		res["error"] = err.Error()
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-timestamp", ts)
	req.Header.Set("x-signature", sign(s.webhookSecret, ts, body))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		log.Printf("webhook %s: %v", event["name"], err)
		res["error"] = err.Error()
		return res
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	res["delivered"] = true
	res["webhook_status"] = resp.StatusCode
	res["webhook_body"] = string(rb)
	log.Printf("webhook %s -> %d", event["name"], resp.StatusCode)
	return res
}

func (s *server) deliverAll(events []map[string]any) map[string]any {
	out := map[string]any{"events": []any{}}
	var results []any
	for _, ev := range events {
		results = append(results, s.deliver(ev))
	}
	if len(results) > 0 {
		out["events"] = results
		last := results[len(results)-1].(map[string]any)
		out["webhook_status"], out["webhook_body"] = last["webhook_status"], last["webhook_body"]
	}
	return out
}

func sign(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// ── shapes ──────────────────────────────────────────────────────────────────

func (s *server) customerJSON(c *customer) map[string]any {
	return map[string]any{
		"id": c.ID, "merchant_customer_id": c.MerchantCustomerID, "email": c.Email,
		"metadata": nonNil(c.Metadata), "created_at": awxTime(c.Created),
	}
}

func cardJSON(c card) map[string]any {
	return map[string]any{"brand": c.Brand, "last4": c.Last4, "expiry_month": c.ExpMonth, "expiry_year": c.ExpYear}
}

func (s *server) attemptJSON(a *attempt) map[string]any {
	out := map[string]any{
		"id": a.ID, "payment_intent_id": a.IntentID, "status": a.Status,
		"amount": decimal(a.AmountMinor, a.Currency), "captured_amount": decimal(a.CapturedMinor, a.Currency),
		"refunded_amount": decimal(a.RefundedMinor, a.Currency), "currency": a.Currency,
		"payment_consent_id": a.ConsentID, "created_at": awxTime(a.Created),
		"payment_method": map[string]any{"type": "card", "card": cardJSON(a.Card)},
	}
	if a.FailureCode != "" {
		out["failure_code"], out["failure_reason"] = a.FailureCode, a.FailureReason
	}
	return out
}

func (s *server) intentJSON(pi *intent) map[string]any {
	out := map[string]any{
		"id": pi.ID, "request_id": pi.RequestID, "amount": decimal(pi.AmountMinor, pi.Currency),
		"captured_amount": decimal(pi.CapturedMinor, pi.Currency), "currency": pi.Currency,
		"merchant_order_id": pi.MerchantOrderID, "customer_id": pi.CustomerID, "status": pi.Status,
		"client_secret": pi.ClientSecret, "metadata": nonNil(pi.Metadata),
		"created_at": awxTime(pi.Created), "updated_at": awxTime(pi.Updated),
	}
	if n := len(pi.Attempts); n > 0 {
		if a := s.attempts[pi.Attempts[n-1]]; a != nil {
			out["latest_payment_attempt"] = s.attemptJSON(a)
		}
	}
	if pi.LastError != nil {
		out["last_error"] = pi.LastError
	}
	if pi.Status == "REQUIRES_CUSTOMER_ACTION" {
		out["next_action"] = map[string]any{"type": "redirect", "url": s.publicURL + "/pay/" + pi.ID}
	}
	if pi.CancelledAt != nil {
		out["cancelled_at"], out["cancellation_reason"] = awxTime(*pi.CancelledAt), "abandoned"
	}
	return out
}

func (s *server) consentJSON(c *consent) map[string]any {
	out := map[string]any{
		"id": c.ID, "customer_id": c.CustomerID, "status": c.Status, "next_triggered_by": "merchant",
		"merchant_trigger_reason": "unscheduled", "metadata": nonNil(c.Metadata), "created_at": awxTime(c.Created),
	}
	if c.Status == "VERIFIED" || c.Status == "PAUSED" {
		out["payment_method"] = map[string]any{"id": c.PaymentMethodID, "type": "card", "card": cardJSON(c.Card)}
	}
	return out
}

func (s *server) refundJSON(r *refund) map[string]any {
	return map[string]any{
		"id": r.ID, "request_id": r.RequestID, "payment_intent_id": r.IntentID, "payment_attempt_id": r.AttemptID,
		"amount": decimal(r.AmountMinor, r.Currency), "currency": r.Currency, "status": r.Status,
		"reason": r.Reason, "metadata": nonNil(r.Metadata), "created_at": awxTime(r.Created),
	}
}

func (s *server) disputeJSON(d *dispute) map[string]any {
	return map[string]any{
		"id": d.ID, "payment_intent_id": d.IntentID, "payment_attempt_id": d.AttemptID,
		"stage": d.Stage, "status": d.Status, "reason": map[string]string{"type": d.Reason},
		"amount": decimal(d.AmountMinor, d.Currency), "currency": d.Currency,
		"due_at": awxTime(d.DueAt), "created_at": awxTime(d.Created), "updated_at": awxTime(d.Updated),
	}
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// ── customers ───────────────────────────────────────────────────────────────

func (s *server) createCustomer(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID          string            `json:"request_id"`
		MerchantCustomerID string            `json:"merchant_customer_id"`
		Email              string            `json:"email"`
		Metadata           map[string]string `json:"metadata"`
	}
	raw, ok := s.body(w, r, &in)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r, in.RequestID, raw) {
		return
	}
	if in.RequestID == "" || in.MerchantCustomerID == "" {
		s.fail(w, http.StatusBadRequest, "invalid_argument", "request_id and merchant_customer_id are required")
		return
	}
	c := &customer{ID: s.id("cus"), MerchantCustomerID: in.MerchantCustomerID, Email: in.Email, Metadata: in.Metadata, Created: time.Now()}
	s.customers[c.ID] = c
	out := s.customerJSON(c)
	s.remember(r, in.RequestID, raw, http.StatusCreated, out)
	writeStatusJSON(w, http.StatusCreated, out)
}

func (s *server) listCustomers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := r.URL.Query().Get("merchant_customer_id")
	items := []any{}
	for _, c := range s.customers {
		if want == "" || c.MerchantCustomerID == want {
			items = append(items, s.customerJSON(c))
		}
	}
	writeJSON(w, map[string]any{"items": items, "has_more": false})
}

func (s *server) retrieveCustomer(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.customers[r.PathValue("id")]
	if c == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such customer")
		return
	}
	writeJSON(w, s.customerJSON(c))
}

func (s *server) customerClientSecret(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.customers[r.PathValue("id")]
	if c == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such customer")
		return
	}
	writeJSON(w, map[string]any{"client_secret": "csec_" + s.id("sec"), "expired_time": awxTime(time.Now().Add(time.Hour))})
}

// ── payment intents ─────────────────────────────────────────────────────────

func (s *server) createIntent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID       string            `json:"request_id"`
		Amount          json.Number       `json:"amount"`
		Currency        string            `json:"currency"`
		MerchantOrderID string            `json:"merchant_order_id"`
		CustomerID      string            `json:"customer_id"`
		ReturnURL       string            `json:"return_url"`
		Metadata        map[string]string `json:"metadata"`
	}
	raw, ok := s.body(w, r, &in)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r, in.RequestID, raw) {
		return
	}
	if in.RequestID == "" || in.Currency == "" || in.MerchantOrderID == "" {
		s.fail(w, http.StatusBadRequest, "invalid_argument", "request_id, amount, currency and merchant_order_id are required")
		return
	}
	amount, err := minor(in.Amount, in.Currency)
	if err != nil || amount <= 0 {
		s.fail(w, http.StatusBadRequest, "invalid_argument", "amount: "+fmt.Sprint(err))
		return
	}
	if in.CustomerID != "" && s.customers[in.CustomerID] == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such customer: "+in.CustomerID)
		return
	}
	now := time.Now()
	pi := &intent{
		ID: s.id("int"), RequestID: in.RequestID, AmountMinor: amount, Currency: strings.ToUpper(in.Currency),
		MerchantOrderID: in.MerchantOrderID, CustomerID: in.CustomerID, Status: "REQUIRES_PAYMENT_METHOD",
		ClientSecret: "isec_" + s.id("sec"), ReturnURL: in.ReturnURL, Metadata: in.Metadata, Created: now, Updated: now,
	}
	s.intents[pi.ID] = pi
	out := s.intentJSON(pi)
	s.remember(r, in.RequestID, raw, http.StatusCreated, out)
	writeStatusJSON(w, http.StatusCreated, out)
}

func (s *server) retrieveIntent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pi := s.intents[r.PathValue("id")]
	if pi == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment intent")
		return
	}
	writeJSON(w, s.intentJSON(pi))
}

// confirmIntent is the merchant-triggered (or customer-triggered) confirm with a
// consent. The consent's script decides the outcome; the webhooks go out
// asynchronously, as the real ones do.
func (s *server) confirmIntent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID        string `json:"request_id"`
		PaymentConsentID string `json:"payment_consent_id"`
		Options          struct {
			Card struct {
				TriggeredBy string `json:"triggered_by"`
			} `json:"card"`
		} `json:"payment_method_options"`
	}
	raw, ok := s.body(w, r, &in)
	if !ok {
		return
	}
	s.mu.Lock()
	pi := s.intents[r.PathValue("id")]
	if pi == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment intent")
		return
	}
	if s.replayed(w, r, in.RequestID, raw) {
		s.mu.Unlock()
		return
	}
	if pi.Status == "SUCCEEDED" || pi.Status == "CANCELLED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the payment intent is "+pi.Status)
		return
	}
	c := s.consents[in.PaymentConsentID]
	if c == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment consent: "+in.PaymentConsentID)
		return
	}
	if c.Status != "VERIFIED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "payment_consent_not_verified", "the payment consent is "+c.Status)
		return
	}
	if c.CustomerID != pi.CustomerID {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_argument", "the consent belongs to another customer")
		return
	}
	var events []map[string]any
	switch c.Script {
	case "decline":
		events = s.failAttempt(pi, c, "card_declined", "The card was declined by the issuer")
	case "require_action":
		events = s.requireAction(pi, c)
	default:
		events = s.succeed(pi, c, c.Card)
	}
	out := s.intentJSON(pi)
	s.remember(r, in.RequestID, raw, http.StatusOK, out)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeJSON(w, out)
}

func (s *server) cancelIntent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	pi := s.intents[r.PathValue("id")]
	if pi == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment intent")
		return
	}
	if pi.Status == "SUCCEEDED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "a succeeded payment intent cannot be cancelled")
		return
	}
	var events []map[string]any
	if pi.Status != "CANCELLED" {
		now := time.Now()
		pi.Status, pi.CancelledAt, pi.Updated = "CANCELLED", &now, now
		events = []map[string]any{s.eventJSON("payment_intent.cancelled", s.intentJSON(pi))}
	}
	out := s.intentJSON(pi)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeJSON(w, out)
}

// succeed settles an intent on a fresh attempt: attempt SETTLED, intent
// SUCCEEDED with captured_amount == amount.
func (s *server) succeed(pi *intent, c *consent, cd card) []map[string]any {
	now := time.Now()
	a := &attempt{
		ID: s.id("att"), IntentID: pi.ID, Status: "SETTLED", AmountMinor: pi.AmountMinor, CapturedMinor: pi.AmountMinor,
		Currency: pi.Currency, Card: cd, Created: now,
	}
	if c != nil {
		a.ConsentID = c.ID
	}
	s.attempts[a.ID] = a
	pi.Attempts = append(pi.Attempts, a.ID)
	pi.Status, pi.CapturedMinor, pi.LastError, pi.Updated = "SUCCEEDED", pi.AmountMinor, nil, now
	return []map[string]any{
		s.eventJSON("payment_attempt.settled", s.attemptJSON(a)),
		s.eventJSON("payment_intent.succeeded", s.intentJSON(pi)),
	}
}

// failAttempt records a failed attempt; the INTENT survives it and goes back to
// REQUIRES_PAYMENT_METHOD with last_error — the shape MP-16 exists for.
func (s *server) failAttempt(pi *intent, c *consent, code, reason string) []map[string]any {
	now := time.Now()
	a := &attempt{
		ID: s.id("att"), IntentID: pi.ID, Status: "FAILED", AmountMinor: pi.AmountMinor, Currency: pi.Currency,
		FailureCode: code, FailureReason: reason, Created: now,
	}
	if c != nil {
		a.ConsentID, a.Card = c.ID, c.Card
	}
	s.attempts[a.ID] = a
	pi.Attempts = append(pi.Attempts, a.ID)
	pi.Status, pi.LastError, pi.Updated = "REQUIRES_PAYMENT_METHOD", &apiError{Code: code, Message: reason}, now
	return []map[string]any{
		s.eventJSON("payment_attempt.failed_to_process", s.attemptJSON(a)),
		s.eventJSON("payment_intent.payment_failed", s.intentJSON(pi)),
	}
}

func (s *server) requireAction(pi *intent, c *consent) []map[string]any {
	now := time.Now()
	a := &attempt{ID: s.id("att"), IntentID: pi.ID, Status: "PENDING_AUTHENTICATION", AmountMinor: pi.AmountMinor, Currency: pi.Currency, Created: now}
	if c != nil {
		a.ConsentID, a.Card = c.ID, c.Card
	}
	s.attempts[a.ID] = a
	pi.Attempts = append(pi.Attempts, a.ID)
	pi.Status, pi.LastError, pi.Updated = "REQUIRES_CUSTOMER_ACTION", nil, now
	return []map[string]any{s.eventJSON("payment_intent.requires_customer_action", s.intentJSON(pi))}
}

func (s *server) retrieveAttempt(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.attempts[r.PathValue("id")]
	if a == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment attempt")
		return
	}
	writeJSON(w, s.attemptJSON(a))
}

// ── payment consents ────────────────────────────────────────────────────────

func (s *server) createConsent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID  string            `json:"request_id"`
		CustomerID string            `json:"customer_id"`
		Metadata   map[string]string `json:"metadata"`
	}
	raw, ok := s.body(w, r, &in)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r, in.RequestID, raw) {
		return
	}
	if in.RequestID == "" || s.customers[in.CustomerID] == nil {
		s.fail(w, http.StatusBadRequest, "invalid_argument", "request_id and an existing customer_id are required")
		return
	}
	c := &consent{ID: s.id("cst"), CustomerID: in.CustomerID, Status: "PENDING", Metadata: in.Metadata, Created: time.Now()}
	s.consents[c.ID] = c
	out := s.consentJSON(c)
	out["client_secret"] = "csec_" + s.id("sec")
	s.remember(r, in.RequestID, raw, http.StatusCreated, out)
	writeStatusJSON(w, http.StatusCreated, out)
}

func (s *server) listConsents(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	size, num := pageParams(r, "page_size")
	var all []any
	for _, c := range s.consents {
		if v := q.Get("customer_id"); v != "" && c.CustomerID != v {
			continue
		}
		if v := q.Get("payment_method_id"); v != "" && c.PaymentMethodID != v {
			continue
		}
		all = append(all, s.consentJSON(c))
	}
	items, hasMore := page(all, size, num)
	writeJSON(w, map[string]any{"items": items, "has_more": hasMore})
}

func page(all []any, size, num int) ([]any, bool) {
	start := num * size
	if start >= len(all) {
		return []any{}, false
	}
	end := start + size
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], end < len(all)
}

func (s *server) retrieveConsent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.consents[r.PathValue("id")]
	if c == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment consent")
		return
	}
	writeJSON(w, s.consentJSON(c))
}

func (s *server) disableConsent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	c := s.consents[r.PathValue("id")]
	if c == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment consent")
		return
	}
	var events []map[string]any
	if c.Status != "DISABLED" {
		c.Status = "DISABLED"
		events = []map[string]any{s.eventJSON("payment_consent.disabled", s.consentJSON(c))}
	}
	out := s.consentJSON(c)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeJSON(w, out)
}

// ── refunds ─────────────────────────────────────────────────────────────────

func (s *server) createRefund(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RequestID        string            `json:"request_id"`
		PaymentAttemptID string            `json:"payment_attempt_id"`
		Amount           json.Number       `json:"amount"`
		Reason           string            `json:"reason"`
		Metadata         map[string]string `json:"metadata"`
	}
	raw, ok := s.body(w, r, &in)
	if !ok {
		return
	}
	s.mu.Lock()
	if s.replayed(w, r, in.RequestID, raw) {
		s.mu.Unlock()
		return
	}
	a := s.attempts[in.PaymentAttemptID]
	if in.RequestID == "" || a == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_argument", "request_id and an existing payment_attempt_id are required")
		return
	}
	amount, err := minor(in.Amount, a.Currency)
	if err != nil || amount <= 0 {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_argument", "amount: "+fmt.Sprint(err))
		return
	}
	if a.Status != "SETTLED" || a.CapturedMinor-a.RefundedMinor < amount {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "amount_above_limit", "the attempt has less than that left to refund")
		return
	}
	ref := &refund{
		ID: s.id("rfd"), RequestID: in.RequestID, IntentID: a.IntentID, AttemptID: a.ID, AmountMinor: amount,
		Currency: a.Currency, Status: "RECEIVED", Reason: in.Reason, Metadata: in.Metadata, Created: time.Now(),
	}
	// Reserved at creation, so a second refund cannot exceed what is left even
	// while the first is still RECEIVED.
	a.RefundedMinor += amount
	s.refunds[ref.ID] = ref
	out := s.refundJSON(ref)
	s.remember(r, in.RequestID, raw, http.StatusCreated, out)
	events := []map[string]any{s.eventJSON("refund.received", out)}
	delay := s.settleDelay
	s.mu.Unlock()
	if delay <= 0 {
		// Settled inline: RECEIVED then SUCCEEDED, delivered in that order on one
		// goroutine so a receiver never sees the settlement before the receipt.
		events = append(events, s.settleRefund(ref.ID)...)
		s.deliverAsync(events)
	} else {
		s.deliverAsync(events)
		time.AfterFunc(delay, func() { s.deliverAsync(s.settleRefund(ref.ID)) })
	}
	writeStatusJSON(w, http.StatusCreated, out)
}

// settleRefund moves a RECEIVED refund to SUCCEEDED and returns its event.
func (s *server) settleRefund(id string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.refunds[id]
	if ref == nil || ref.Status != "RECEIVED" {
		return nil
	}
	ref.Status = "SUCCEEDED"
	return []map[string]any{s.eventJSON("refund.succeeded", s.refundJSON(ref))}
}

func (s *server) listRefunds(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	size, num := pageParams(r, "page_size")
	want := r.URL.Query().Get("payment_attempt_id")
	var all []any
	for _, ref := range s.refunds {
		if want == "" || ref.AttemptID == want {
			all = append(all, s.refundJSON(ref))
		}
	}
	items, hasMore := page(all, size, num)
	writeJSON(w, map[string]any{"items": items, "has_more": hasMore})
}

func (s *server) retrieveRefund(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.refunds[r.PathValue("id")]
	if ref == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such refund")
		return
	}
	writeJSON(w, s.refundJSON(ref))
}

// ── disputes ────────────────────────────────────────────────────────────────

// listDisputes serves both listings the adapter uses: by payment_intent_id
// (the complete per-payment listing) and by from_updated_at/to_updated_at (the
// discovery window). The response's `page_after` cursor is sent as `page`.
func (s *server) listDisputes(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("size"))
	if size <= 0 || size > 200 {
		size = 100
	}
	var from, to time.Time
	if v := q.Get("from_updated_at"); v != "" {
		from, _ = time.Parse(time.RFC3339, v)
	}
	if v := q.Get("to_updated_at"); v != "" {
		to, _ = time.Parse(time.RFC3339, v)
	}
	var all []*dispute
	for _, d := range s.disputes {
		if v := q.Get("payment_intent_id"); v != "" && d.IntentID != v {
			continue
		}
		if !from.IsZero() && d.Updated.Before(from) {
			continue
		}
		if !to.IsZero() && d.Updated.After(to) {
			continue
		}
		all = append(all, d)
	}
	sortDisputes(all)
	start := 0
	if after := q.Get("page"); after != "" {
		for i, d := range all {
			if d.ID == after {
				start = i + 1
			}
		}
	}
	items := []any{}
	pageAfter := ""
	for i := start; i < len(all) && len(items) < size; i++ {
		items = append(items, s.disputeJSON(all[i]))
		pageAfter = all[i].ID
	}
	hasMore := start+len(items) < len(all)
	out := map[string]any{"items": items, "page_after": nil}
	if hasMore {
		out["page_after"] = pageAfter
	}
	writeJSON(w, out)
}

func sortDisputes(ds []*dispute) {
	for i := 1; i < len(ds); i++ {
		for j := i; j > 0 && ds[j].Created.Before(ds[j-1].Created); j-- {
			ds[j], ds[j-1] = ds[j-1], ds[j]
		}
	}
}

func (s *server) retrieveDispute(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.disputes[r.PathValue("id")]
	if d == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such dispute")
		return
	}
	writeJSON(w, s.disputeJSON(d))
}

// deliverAsync posts events in the background, after the API answer — the order
// the real provider produces, and the one that exercises the receiver's
// "webhook before the create's response" race.
func (s *server) deliverAsync(events []map[string]any) {
	if len(events) == 0 {
		return
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		for _, ev := range events {
			s.deliver(ev)
		}
	}()
}
