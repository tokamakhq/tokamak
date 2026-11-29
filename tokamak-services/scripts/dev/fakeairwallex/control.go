package main

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"
)

// The control surface and the browser page. Everything here is what a human
// (or the drop-in) would have done at the provider; each verb records the fact
// and delivers the webhook SYNCHRONOUSLY, so a caller can assert the receiver's
// verification from the answer.

func cardFromNumber(number string) card {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, number)
	if len(digits) < 4 {
		digits = "4242424242424242"
	}
	brand := "VISA"
	switch digits[0] {
	case '5':
		brand = "MASTERCARD"
	case '3':
		brand = "AMEX"
	}
	return card{Brand: brand, Last4: digits[len(digits)-4:], ExpMonth: "12", ExpYear: "2034"}
}

func (s *server) intentOr404(w http.ResponseWriter, id string) *intent {
	pi := s.intents[id]
	if pi == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment intent: "+id)
	}
	return pi
}

func (s *server) consentOr404(w http.ResponseWriter, id string) *consent {
	c := s.consents[id]
	if c == nil {
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment consent: "+id)
	}
	return c
}

// controlPay is "the customer paid in the drop-in": a fresh card (or the named
// consent) settles the intent. An already-succeeded intent re-announces the
// same event, the redelivery the receiver must dedupe.
func (s *server) controlPay(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	pi := s.intentOr404(w, q.Get("intent"))
	if pi == nil {
		s.mu.Unlock()
		return
	}
	var events []map[string]any
	switch {
	case pi.Status == "SUCCEEDED":
		events = []map[string]any{s.eventJSON("payment_intent.succeeded", s.intentJSON(pi))}
	case pi.Status == "CANCELLED":
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the payment intent is cancelled")
		return
	default:
		var c *consent
		cd := cardFromNumber(q.Get("card"))
		if id := q.Get("consent"); id != "" {
			if c = s.consentOr404(w, id); c == nil {
				s.mu.Unlock()
				return
			}
			if c.Status == "PENDING" {
				// Paying with a consent in the drop-in verifies it too.
				s.verifyConsent(c, cd)
				events = append(events, s.eventJSON("payment_consent.verified", s.consentJSON(c)))
			}
			cd = c.Card
		}
		events = append(events, s.succeed(pi, c, cd)...)
	}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlDecline fails the intent's attempt (intent=), or scripts a consent to
// decline every later confirm (consent=).
func (s *server) controlDecline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	if id := q.Get("consent"); id != "" {
		c := s.consentOr404(w, id)
		if c == nil {
			s.mu.Unlock()
			return
		}
		c.Script = "decline"
		out := s.consentJSON(c)
		s.mu.Unlock()
		writeJSON(w, out)
		return
	}
	pi := s.intentOr404(w, q.Get("intent"))
	if pi == nil {
		s.mu.Unlock()
		return
	}
	if pi.Status == "SUCCEEDED" || pi.Status == "CANCELLED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the payment intent is "+pi.Status)
		return
	}
	events := s.failAttempt(pi, nil, "card_declined", "The card was declined by the issuer")
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlRequireAction parks an intent in REQUIRES_CUSTOMER_ACTION (intent=), or
// scripts a consent to need 3DS on every merchant-triggered confirm (consent=).
func (s *server) controlRequireAction(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	if id := q.Get("consent"); id != "" {
		c := s.consentOr404(w, id)
		if c == nil {
			s.mu.Unlock()
			return
		}
		c.Script = "require_action"
		out := s.consentJSON(c)
		s.mu.Unlock()
		writeJSON(w, out)
		return
	}
	pi := s.intentOr404(w, q.Get("intent"))
	if pi == nil {
		s.mu.Unlock()
		return
	}
	if pi.Status == "SUCCEEDED" || pi.Status == "CANCELLED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the payment intent is "+pi.Status)
		return
	}
	events := s.requireAction(pi, nil)
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

func (s *server) verifyConsent(c *consent, cd card) {
	c.Status, c.Card, c.Script = "VERIFIED", cd, ""
	if c.PaymentMethodID == "" {
		c.PaymentMethodID = s.id("mtd")
	}
}

// controlVerify is "the customer verified the consent in the drop-in".
func (s *server) controlVerify(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	c := s.consentOr404(w, q.Get("consent"))
	if c == nil {
		s.mu.Unlock()
		return
	}
	if c.Status == "DISABLED" {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the consent is disabled")
		return
	}
	s.verifyConsent(c, cardFromNumber(q.Get("card")))
	events := []map[string]any{s.eventJSON("payment_consent.verified", s.consentJSON(c))}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlPause is a consent the provider still holds but will not charge.
func (s *server) controlPause(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	c := s.consentOr404(w, r.URL.Query().Get("consent"))
	if c == nil {
		s.mu.Unlock()
		return
	}
	c.Status = "PAUSED"
	out := s.consentJSON(c)
	s.mu.Unlock()
	writeJSON(w, out)
}

func disputeEventName(status string) string {
	return "payment_dispute." + strings.ToLower(status)
}

// controlDispute opens a dispute against the intent's settled attempt.
func (s *server) controlDispute(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	pi := s.intentOr404(w, q.Get("intent"))
	if pi == nil {
		s.mu.Unlock()
		return
	}
	var settled *attempt
	for _, id := range pi.Attempts {
		if a := s.attempts[id]; a != nil && a.Status == "SETTLED" {
			settled = a
		}
	}
	if settled == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "invalid_status_for_operation", "the payment intent has no settled attempt to dispute")
		return
	}
	stage, status := strings.ToUpper(q.Get("stage")), strings.ToUpper(q.Get("status"))
	if stage == "" {
		stage = "CHARGEBACK"
	}
	if status == "" {
		status = "REQUIRES_RESPONSE"
	}
	now := time.Now()
	d := &dispute{
		ID: s.id("dsp"), IntentID: pi.ID, AttemptID: settled.ID, Stage: stage, Status: status, Reason: "FRAUD",
		AmountMinor: settled.CapturedMinor, Currency: settled.Currency, Created: now, Updated: now, DueAt: now.Add(14 * 24 * time.Hour),
	}
	s.disputes[d.ID] = d
	events := []map[string]any{s.eventJSON(disputeEventName(status), s.disputeJSON(d))}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlDisputeMove moves a dispute to another stage/status, the way the
// scheme would, and announces it.
func (s *server) controlDisputeMove(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	d := s.disputes[q.Get("dispute")]
	if d == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such dispute: "+q.Get("dispute"))
		return
	}
	if v := strings.ToUpper(q.Get("stage")); v != "" {
		d.Stage = v
	}
	if v := strings.ToUpper(q.Get("status")); v != "" {
		d.Status = v
	}
	d.Updated = time.Now()
	events := []map[string]any{s.eventJSON(disputeEventName(d.Status), s.disputeJSON(d))}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlExternalRefund is a refund issued from the provider's dashboard: no
// metadata of ours, SUCCEEDED at once.
func (s *server) controlExternalRefund(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	a := s.attempts[q.Get("attempt")]
	if a == nil {
		s.mu.Unlock()
		s.fail(w, http.StatusNotFound, "resource_not_found", "no such payment attempt: "+q.Get("attempt"))
		return
	}
	amount := a.CapturedMinor - a.RefundedMinor
	if v := q.Get("amount"); v != "" {
		m, err := minor(jsonNumber(v), a.Currency)
		if err != nil {
			s.mu.Unlock()
			s.fail(w, http.StatusBadRequest, "invalid_argument", err.Error())
			return
		}
		amount = m
	}
	if amount <= 0 || amount > a.CapturedMinor-a.RefundedMinor {
		s.mu.Unlock()
		s.fail(w, http.StatusBadRequest, "amount_above_limit", "the attempt has less than that left to refund")
		return
	}
	ref := &refund{
		ID: s.id("rfd"), IntentID: a.IntentID, AttemptID: a.ID, AmountMinor: amount, Currency: a.Currency,
		Status: "SUCCEEDED", Reason: "dashboard", Created: time.Now(),
	}
	a.RefundedMinor += amount
	s.refunds[ref.ID] = ref
	events := []map[string]any{s.eventJSON("refund.succeeded", s.refundJSON(ref))}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlSettleRefunds settles every RECEIVED refund now, for a test that does
// not want to wait for the settle delay.
func (s *server) controlSettleRefunds(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	var ids []string
	for id, ref := range s.refunds {
		if ref.Status == "RECEIVED" {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	var events []map[string]any
	for _, id := range ids {
		events = append(events, s.settleRefund(id)...)
	}
	writeJSON(w, s.deliverAll(events))
}

// controlOutage scripts the login: `login=503` makes every login answer 503
// (an outage: the adapter registers unavailable and retries), `login=0` clears
// it. A 401 is a configuration error and refuses boot; script it with login=401.
func (s *server) controlOutage(w http.ResponseWriter, r *http.Request) {
	var status int
	_, _ = fmt.Sscanf(r.URL.Query().Get("login"), "%d", &status)
	s.mu.Lock()
	s.loginStatus = status
	s.mu.Unlock()
	writeJSON(w, map[string]any{"login_status": status})
}

func (s *server) controlState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	customers, intents, attempts, consents, refunds, disputes := []any{}, []any{}, []any{}, []any{}, []any{}, []any{}
	for _, c := range s.customers {
		customers = append(customers, s.customerJSON(c))
	}
	for _, pi := range s.intents {
		intents = append(intents, s.intentJSON(pi))
	}
	for _, a := range s.attempts {
		attempts = append(attempts, s.attemptJSON(a))
	}
	for _, c := range s.consents {
		j := s.consentJSON(c)
		j["script"] = c.Script
		consents = append(consents, j)
	}
	for _, ref := range s.refunds {
		refunds = append(refunds, s.refundJSON(ref))
	}
	for _, d := range s.disputes {
		disputes = append(disputes, s.disputeJSON(d))
	}
	writeJSON(w, map[string]any{
		"customers": customers, "payment_intents": intents, "payment_attempts": attempts,
		"payment_consents": consents, "refunds": refunds, "payment_disputes": disputes,
		"login_status": s.loginStatus,
	})
}

// payPage is the browser leg: what a web stub adapter lands on in place of the
// Airwallex drop-in. Pay settles the intent and follows return_url; Fail
// declines the attempt and stays.
func (s *server) payPage(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/pay/")
	s.mu.Lock()
	pi := s.intents[id]
	if pi == nil {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		action := r.FormValue("action")
		var events []map[string]any
		switch {
		case action == "fail" && pi.Status != "SUCCEEDED" && pi.Status != "CANCELLED":
			events = s.failAttempt(pi, nil, "card_declined", "The card was declined by the issuer")
		case pi.Status != "SUCCEEDED" && pi.Status != "CANCELLED":
			events = s.succeed(pi, nil, cardFromNumber(r.FormValue("card")))
		}
		ret := pi.ReturnURL
		s.mu.Unlock()
		s.deliverAll(events)
		if action != "fail" && ret != "" {
			http.Redirect(w, r, ret, http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
		return
	}
	status, amount, currency := pi.Status, decimal(pi.AmountMinor, pi.Currency), pi.Currency
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>fakeairwallex — pay</title></head>
<body style="font-family:system-ui;max-width:32rem;margin:4rem auto">
<h1>fakeairwallex</h1>
<p>Payment intent <code>%s</code> — <strong>%s %s</strong> — status <code id="status">%s</code></p>
<p>This page stands in for the Airwallex drop-in. Nothing here is a real payment.</p>
<form method="post">
  <label>Card number <input name="card" value="4242 4242 4242 4242" data-testid="card"></label>
  <p>
    <button type="submit" name="action" value="pay" data-testid="pay">Pay</button>
    <button type="submit" name="action" value="fail" data-testid="fail">Fail the attempt</button>
  </p>
</form></body></html>`, html.EscapeString(id), html.EscapeString(string(amount)), html.EscapeString(currency), html.EscapeString(status))
}
