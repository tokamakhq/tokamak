package main

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file is the Elements-shaped half of the fake: what stripe-go calls when
// the billing service saves a card (setup intents), charges one in-app or
// off-session (payment intents), and manages the saved cards themselves. As
// with the checkout half, only the fields this codebase reads are modelled.
//
// Outcomes follow Stripe's test cards. A payment method made from
// 4000000000000002 or 4000000000009995 declines every confirm; one made from
// 4000002500003155 parks every confirm in requires_action until
// /_control/confirm completes it. Anything else succeeds.

// ── customers ──────────────────────────────────────────────────────────────

func (s *server) retrieveCustomer(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.customerRef(r.PathValue("id"))
	if c == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such customer: '"+r.PathValue("id")+"'")
		return
	}
	writeJSON(w, s.customerJSON(c))
}

func (s *server) updateCustomer(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	c := s.customerRef(r.PathValue("id"))
	if c == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such customer: '"+r.PathValue("id")+"'")
		return
	}
	if v, ok := form["email"]; ok {
		c.Email = v[0]
	}
	if v, ok := form["name"]; ok {
		c.Name = v[0]
	}
	if v, ok := form["invoice_settings[default_payment_method]"]; ok {
		pmID := v[0]
		if pmID != "" {
			pm := s.paymentMethods[pmID]
			if pm == nil {
				s.fail(w, 400, "invalid_request_error", "resource_missing", "No such PaymentMethod: '"+pmID+"'")
				return
			}
			if pm.CustomerID != c.ID {
				// Stripe refuses a default that is not attached to the customer,
				// which is what keeps "set default" behind "setup intent succeeded".
				s.fail(w, 400, "invalid_request_error", "",
					"The payment method must be attached to the customer before it can be its default.")
				return
			}
		}
		c.DefaultPaymentMethodID = pmID
	}
	for k, v := range metadataFromForm(form) {
		if c.Metadata == nil {
			c.Metadata = map[string]string{}
		}
		c.Metadata[k] = v
	}
	out := s.customerJSON(c)
	s.remember(r, out)
	writeJSON(w, out)
}

// customerRef resolves a customer id, materialising a cus_ id the fake has never
// seen. A billing database that outlives a fake restart still holds the previous
// run's customer ids; refusing them, as Stripe would, would make every saved-card
// flow fail until the schema is reset too. Anything not shaped like a customer
// id is refused.
func (s *server) customerRef(id string) *customer {
	if c := s.customers[id]; c != nil {
		return c
	}
	if !strings.HasPrefix(id, "cus_") {
		return nil
	}
	c := &customer{ID: id, Metadata: map[string]string{}, Created: time.Now().Unix()}
	s.customers[id] = c
	return c
}

// ── payment methods ────────────────────────────────────────────────────────

func (s *server) createPaymentMethod(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	if t := form.Get("type"); t != "" && t != "card" {
		s.fail(w, 400, "invalid_request_error", "parameter_invalid", "the fake only knows type=card, not "+t)
		return
	}
	pm := &paymentMethod{Created: time.Now().Unix()}
	switch number := digitsOnly(form.Get("card[number]")); {
	case number != "":
		month, _ := strconv.ParseInt(form.Get("card[exp_month]"), 10, 64)
		year, _ := strconv.ParseInt(form.Get("card[exp_year]"), 10, 64)
		if month < 1 || month > 12 {
			s.fail(w, 402, "card_error", "invalid_expiry_month", "Your card's expiration month is invalid.")
			return
		}
		if year < 100 {
			year += 2000
		}
		if year < int64(time.Now().Year()) {
			s.fail(w, 402, "card_error", "invalid_expiry_year", "Your card's expiration year is invalid.")
			return
		}
		pm.Card = cardFromNumber(number, month, year)
		pm.Script = scriptForNumber(number)
	case form.Get("card[token]") != "":
		pm.Card, pm.Script = cardFromToken(form.Get("card[token]"))
	default:
		s.fail(w, 400, "invalid_request_error", "parameter_missing", "a card needs card[number] or card[token]")
		return
	}
	s.seq++
	pm.ID = fmt.Sprintf("pm_fake%s%04d", s.nonce, s.seq)
	s.paymentMethods[pm.ID] = pm
	out := s.paymentMethodJSON(pm)
	s.remember(r, out)
	writeJSON(w, out)
}

func (s *server) retrievePaymentMethod(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.paymentMethods[r.PathValue("id")]
	if pm == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such PaymentMethod: '"+r.PathValue("id")+"'")
		return
	}
	writeJSON(w, s.paymentMethodJSON(pm))
}

// listPaymentMethods lists a customer's ATTACHED methods, newest first; a
// detached one is still retrievable by id but is no longer anybody's card.
func (s *server) listPaymentMethods(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cust := q.Get("customer")
	if cust == "" {
		s.fail(w, 400, "invalid_request_error", "parameter_missing", "Missing required param: customer.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pms := []*paymentMethod{}
	if t := q.Get("type"); t == "" || t == "card" {
		for _, pm := range s.paymentMethods {
			if !pm.Detached && pm.CustomerID == cust {
				pms = append(pms, pm)
			}
		}
	}
	sort.Slice(pms, func(i, j int) bool { return pms[i].ID > pms[j].ID })
	data := []any{}
	for _, pm := range pms {
		data = append(data, s.paymentMethodJSON(pm))
	}
	writeJSON(w, map[string]any{
		"object": "list", "url": "/v1/payment_methods", "has_more": false, "data": data,
	})
}

func (s *server) attachPaymentMethod(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replayed(w, r) {
		return
	}
	pm := s.paymentMethods[r.PathValue("id")]
	if pm == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such PaymentMethod: '"+r.PathValue("id")+"'")
		return
	}
	custID := form.Get("customer")
	if custID == "" {
		s.fail(w, 400, "invalid_request_error", "parameter_missing", "Missing required param: customer.")
		return
	}
	if s.customerRef(custID) == nil {
		s.fail(w, 400, "invalid_request_error", "resource_missing", "No such customer: '"+custID+"'")
		return
	}
	if pm.Detached {
		s.fail(w, 400, "invalid_request_error", "",
			"The payment method you provided has already been detached from a customer and cannot be attached again.")
		return
	}
	if pm.CustomerID != "" && pm.CustomerID != custID {
		s.fail(w, 400, "invalid_request_error", "",
			"The payment method you provided has already been attached to a customer.")
		return
	}
	pm.CustomerID = custID
	out := s.paymentMethodJSON(pm)
	s.remember(r, out)
	writeJSON(w, out)
}

func (s *server) detachPaymentMethod(w http.ResponseWriter, r *http.Request) {
	s.form(r)
	s.mu.Lock()
	if s.replayed(w, r) {
		s.mu.Unlock()
		return
	}
	pm := s.paymentMethods[r.PathValue("id")]
	if pm == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such PaymentMethod: '"+r.PathValue("id")+"'")
		return
	}
	if pm.CustomerID == "" {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "",
			"The payment method you provided is not attached to a customer so detachment is impossible.")
		return
	}
	// Stripe clears invoice_settings.default_payment_method when that method
	// leaves the customer; a default pointing at a detached card is a shape
	// the billing service would otherwise have to defend against.
	if c := s.customers[pm.CustomerID]; c != nil && c.DefaultPaymentMethodID == pm.ID {
		c.DefaultPaymentMethodID = ""
	}
	pm.CustomerID = ""
	pm.Detached = true
	out := s.paymentMethodJSON(pm)
	event := s.eventJSON("payment_method.detached", out)
	s.remember(r, out)
	s.mu.Unlock()
	s.deliverAsync([]map[string]any{event})
	writeJSON(w, out)
}

func digitsOnly(v string) string {
	var b strings.Builder
	for _, r := range v {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func cardFromNumber(number string, month, year int64) card {
	c := card{Brand: "visa", Last4: number, ExpMonth: month, ExpYear: year}
	if len(number) > 4 {
		c.Last4 = number[len(number)-4:]
	}
	switch number[0] {
	case '5':
		c.Brand = "mastercard"
	case '3':
		c.Brand = "amex"
	}
	return c
}

// scriptForNumber is the fake's reading of Stripe's test cards: the generic
// decline, the insufficient-funds decline, and the always-authenticate card.
func scriptForNumber(number string) string {
	switch number {
	case "4000000000000002", "4000000000009995":
		return scriptDecline
	case "4000002500003155":
		return scriptRequireAction
	}
	return ""
}

// cardFromToken maps Stripe's test tokens onto the same cards.
func cardFromToken(tok string) (card, string) {
	year := int64(time.Now().Year() + 5)
	switch tok {
	case "tok_mastercard":
		return card{Brand: "mastercard", Last4: "4444", ExpMonth: 12, ExpYear: year}, ""
	case "tok_amex":
		return card{Brand: "amex", Last4: "0005", ExpMonth: 12, ExpYear: year}, ""
	case "tok_chargeDeclined":
		return card{Brand: "visa", Last4: "0002", ExpMonth: 12, ExpYear: year}, scriptDecline
	case "tok_chargeDeclinedInsufficientFunds":
		return card{Brand: "visa", Last4: "9995", ExpMonth: 12, ExpYear: year}, scriptDecline
	case "tok_threeDSecure2Required":
		return card{Brand: "visa", Last4: "3155", ExpMonth: 12, ExpYear: year}, scriptRequireAction
	}
	return card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: year}, ""
}

// ── setup intents ──────────────────────────────────────────────────────────

func (s *server) createSetupIntent(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	if s.replayed(w, r) {
		s.mu.Unlock()
		return
	}
	custID := form.Get("customer")
	if custID != "" && s.customerRef(custID) == nil {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "resource_missing", "No such customer: '"+custID+"'")
		return
	}
	s.seq++
	si := &setupIntent{
		ID:                 fmt.Sprintf("seti_fake%s%04d", s.nonce, s.seq),
		Status:             "requires_payment_method",
		CustomerID:         custID,
		Usage:              firstNonEmpty(form.Get("usage"), "off_session"),
		PaymentMethodID:    form.Get("payment_method"),
		PaymentMethodTypes: typesFromForm(form),
		Metadata:           metadataFromForm(form),
		Created:            time.Now().Unix(),
	}
	si.ClientSecret = fmt.Sprintf("%s_secret_%s%04d", si.ID, s.nonce, s.seq)
	if si.PaymentMethodID != "" {
		si.Status = "requires_confirmation"
	}
	s.setupIntents[si.ID] = si
	status, body, events := http.StatusOK, s.setupIntentJSON(si, expandOf(r, form)), []map[string]any(nil)
	if form.Get("confirm") == "true" {
		if st, errBody, evs := s.confirmSI(si, "", false); errBody != nil {
			status, body, events = st, errBody, evs
		} else {
			body, events = s.setupIntentJSON(si, expandOf(r, form)), evs
		}
	}
	s.rememberWith(r, status, body)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeStatusJSON(w, status, body)
}

func (s *server) retrieveSetupIntent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	si := s.setupIntents[r.PathValue("id")]
	if si == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such setupintent: '"+r.PathValue("id")+"'")
		return
	}
	writeJSON(w, s.setupIntentJSON(si, expandOf(r, nil)))
}

func (s *server) confirmSetupIntent(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	if s.replayed(w, r) {
		s.mu.Unlock()
		return
	}
	si := s.setupIntents[r.PathValue("id")]
	if si == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such setupintent: '"+r.PathValue("id")+"'")
		return
	}
	if !s.requireClientSecret(w, r, form, si.ClientSecret, "SetupIntent") {
		return
	}
	if si.Status == "succeeded" {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "setup_intent_unexpected_state",
			"This SetupIntent's status is succeeded and it cannot be confirmed again.")
		return
	}
	status, body, events := s.confirmSI(si, form.Get("payment_method"), false)
	if body == nil {
		status, body = http.StatusOK, s.setupIntentJSON(si, expandOf(r, form))
	}
	s.rememberWith(r, status, body)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeStatusJSON(w, status, body)
}

// confirmSI attempts a setup intent with its (or the given) payment method.
// It returns a non-nil body only for an ERROR; on 200 the caller renders the
// intent with the expansions it was asked for. force skips the card's script,
// which is what completing 3DS through /_control/confirm means.
func (s *server) confirmSI(si *setupIntent, pmID string, force bool) (int, map[string]any, []map[string]any) {
	if pmID != "" {
		si.PaymentMethodID = pmID
	}
	pm, status, errBody := s.intentMethod(si.PaymentMethodID, si.CustomerID, "SetupIntent")
	if errBody != nil {
		return status, errBody, nil
	}
	script := pm.Script
	if force {
		script = ""
	}
	switch script {
	case scriptDecline:
		si.Status = "requires_payment_method"
		si.NextAction = nil
		si.LastSetupError = cardError("card_declined", "generic_decline", "Your card was declined.")
		si.LastSetupError["payment_method"] = s.paymentMethodJSON(pm)
		errBody := cloneMap(si.LastSetupError)
		errBody["setup_intent"] = s.setupIntentJSON(si, nil)
		return http.StatusPaymentRequired, map[string]any{"error": errBody},
			[]map[string]any{s.eventJSON("setup_intent.setup_failed", s.setupIntentJSON(si, nil))}
	case scriptRequireAction:
		si.Status = "requires_action"
		si.LastSetupError = nil
		si.NextAction = useStripeSDK()
		return http.StatusOK, nil,
			[]map[string]any{s.eventJSON("setup_intent.requires_action", s.setupIntentJSON(si, nil))}
	}
	si.Status = "succeeded"
	si.LastSetupError, si.NextAction = nil, nil
	if si.CustomerID != "" && pm.CustomerID == "" {
		// Stripe attaches the method to the intent's customer on success; that
		// is the whole point of a setup intent.
		pm.CustomerID = si.CustomerID
	}
	return http.StatusOK, nil,
		[]map[string]any{s.eventJSON("setup_intent.succeeded", s.setupIntentJSON(si, nil))}
}

// intentMethod resolves the payment method an intent is being confirmed with,
// with Stripe's refusals for a missing, unknown, detached or foreign one.
func (s *server) intentMethod(pmID, custID, kind string) (*paymentMethod, int, map[string]any) {
	refuse := func(code, msg string) (*paymentMethod, int, map[string]any) {
		body := map[string]any{"type": "invalid_request_error", "message": msg}
		if code != "" {
			body["code"] = code
		}
		return nil, http.StatusBadRequest, map[string]any{"error": body}
	}
	if pmID == "" {
		return refuse("", "You cannot confirm this "+kind+" because it's missing a payment method. "+
			"Pass payment_method on confirm or attach one to the intent first.")
	}
	pm := s.paymentMethods[pmID]
	if pm == nil {
		return refuse("resource_missing", "No such PaymentMethod: '"+pmID+"'")
	}
	if pm.Detached {
		return refuse("", "The provided PaymentMethod was previously detached and cannot be reused.")
	}
	if pm.CustomerID != "" && custID != "" && pm.CustomerID != custID {
		return refuse("", "The provided PaymentMethod belongs to a different customer than the "+kind+".")
	}
	return pm, 0, nil
}

func useStripeSDK() map[string]any {
	return map[string]any{
		"type":           "use_stripe_sdk",
		"use_stripe_sdk": map[string]any{"type": "three_d_secure_redirect"},
	}
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ── payment intents ────────────────────────────────────────────────────────

func (s *server) createPaymentIntent(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	if s.replayed(w, r) {
		s.mu.Unlock()
		return
	}
	amount, err := strconv.ParseInt(form.Get("amount"), 10, 64)
	if err != nil || amount <= 0 {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "parameter_invalid_integer", "Invalid positive integer: amount")
		return
	}
	custID := form.Get("customer")
	if custID != "" && s.customerRef(custID) == nil {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "resource_missing", "No such customer: '"+custID+"'")
		return
	}
	s.seq++
	pi := &paymentIntent{
		ID:                 fmt.Sprintf("pi_fake%s%04d", s.nonce, s.seq),
		Status:             "requires_payment_method",
		AmountMinor:        amount,
		Currency:           strings.ToLower(firstNonEmpty(form.Get("currency"), "usd")),
		CustomerID:         custID,
		PaymentMethodID:    form.Get("payment_method"),
		Description:        form.Get("description"),
		SetupFutureUsage:   form.Get("setup_future_usage"),
		OffSession:         form.Get("off_session") == "true",
		PaymentMethodTypes: typesFromForm(form),
		Metadata:           metadataFromForm(form),
		Created:            time.Now().Unix(),
	}
	pi.ClientSecret = fmt.Sprintf("%s_secret_%s%04d", pi.ID, s.nonce, s.seq)
	if pi.PaymentMethodID != "" {
		pi.Status = "requires_confirmation"
	}
	s.paymentIntents[pi.ID] = pi
	status, body, events := http.StatusOK, s.paymentIntentJSON(pi, expandOf(r, form)), []map[string]any(nil)
	if form.Get("confirm") == "true" {
		if st, errBody, evs := s.confirmPI(pi, "", false); errBody != nil {
			status, body, events = st, errBody, evs
		} else {
			body, events = s.paymentIntentJSON(pi, expandOf(r, form)), evs
		}
	}
	s.rememberWith(r, status, body)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeStatusJSON(w, status, body)
}

func (s *server) retrievePaymentIntent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pi := s.paymentIntents[r.PathValue("id")]
	if pi == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such payment_intent: '"+r.PathValue("id")+"'")
		return
	}
	writeJSON(w, s.paymentIntentJSON(pi, expandOf(r, nil)))
}

func (s *server) confirmPaymentIntent(w http.ResponseWriter, r *http.Request) {
	form := s.form(r)
	s.mu.Lock()
	if s.replayed(w, r) {
		s.mu.Unlock()
		return
	}
	pi := s.paymentIntents[r.PathValue("id")]
	if pi == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "No such payment_intent: '"+r.PathValue("id")+"'")
		return
	}
	if !s.requireClientSecret(w, r, form, pi.ClientSecret, "PaymentIntent") {
		return
	}
	if pi.Status == "succeeded" {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "payment_intent_unexpected_state",
			"This PaymentIntent's status is succeeded and it cannot be confirmed again.")
		return
	}
	if v, ok := form["off_session"]; ok {
		pi.OffSession = v[0] == "true"
	}
	if v, ok := form["setup_future_usage"]; ok {
		pi.SetupFutureUsage = v[0]
	}
	status, body, events := s.confirmPI(pi, form.Get("payment_method"), false)
	if body == nil {
		status, body = http.StatusOK, s.paymentIntentJSON(pi, expandOf(r, form))
	}
	s.rememberWith(r, status, body)
	s.mu.Unlock()
	s.deliverAsync(events)
	writeStatusJSON(w, status, body)
}

// confirmPI attempts a payment intent. Same contract as confirmSI: a non-nil
// body is an error response; on success the caller renders the intent.
func (s *server) confirmPI(pi *paymentIntent, pmID string, force bool) (int, map[string]any, []map[string]any) {
	if pmID != "" {
		pi.PaymentMethodID = pmID
	}
	pm, status, errBody := s.intentMethod(pi.PaymentMethodID, pi.CustomerID, "PaymentIntent")
	if errBody != nil {
		return status, errBody, nil
	}
	script := pm.Script
	if force {
		script = ""
	}
	switch script {
	case scriptDecline:
		errBody, events := s.declinePI(pi, pm)
		return http.StatusPaymentRequired, errBody, events
	case scriptRequireAction:
		events := s.requireActionPI(pi)
		if pi.OffSession {
			// A saved card that needs 3DS cannot be charged behind the customer's
			// back: Stripe refuses the off-session confirm with
			// authentication_required and leaves the intent in requires_action
			// for the customer to complete on-session.
			pi.LastPaymentError = cardError("authentication_required", "authentication_required",
				"Your card was declined. This transaction requires authentication.")
			pi.LastPaymentError["payment_method"] = s.paymentMethodJSON(pm)
			errBody := cloneMap(pi.LastPaymentError)
			errBody["payment_intent"] = s.paymentIntentJSON(pi, nil)
			return http.StatusPaymentRequired, map[string]any{"error": errBody}, events
		}
		return http.StatusOK, nil, events
	}
	return http.StatusOK, nil, s.succeedPI(pi, pm)
}

// succeedPI mints the charge and moves the intent to succeeded.
func (s *server) succeedPI(pi *paymentIntent, pm *paymentMethod) []map[string]any {
	s.mintCharge(pi, pm, "")
	pi.Status = "succeeded"
	pi.LastPaymentError, pi.NextAction = nil, nil
	if pi.SetupFutureUsage != "" && pi.CustomerID != "" && pm != nil && pm.CustomerID == "" {
		// setup_future_usage is "save this card": Stripe attaches it on success.
		pm.CustomerID = pi.CustomerID
	}
	return []map[string]any{s.eventJSON("payment_intent.succeeded", s.paymentIntentJSON(pi, nil))}
}

// declinePI records a card_declined attempt: a FAILED charge becomes
// latest_charge, the intent drops back to requires_payment_method, and the
// error body that the API answers with is the same map the event carries as
// last_payment_error.
func (s *server) declinePI(pi *paymentIntent, pm *paymentMethod) (map[string]any, []map[string]any) {
	ch := s.mintCharge(pi, pm, "card_declined")
	pi.Status = "requires_payment_method"
	pi.NextAction = nil
	pi.LastPaymentError = cardError("card_declined", "generic_decline", "Your card was declined.")
	pi.LastPaymentError["charge"] = ch.ID
	if pm != nil {
		pi.LastPaymentError["payment_method"] = s.paymentMethodJSON(pm)
	}
	errBody := cloneMap(pi.LastPaymentError)
	errBody["payment_intent"] = s.paymentIntentJSON(pi, nil)
	return map[string]any{"error": errBody},
		[]map[string]any{s.eventJSON("payment_intent.payment_failed", s.paymentIntentJSON(pi, nil))}
}

func (s *server) requireActionPI(pi *paymentIntent) []map[string]any {
	pi.Status = "requires_action"
	pi.LastPaymentError = nil
	pi.NextAction = useStripeSDK()
	return []map[string]any{s.eventJSON("payment_intent.requires_action", s.paymentIntentJSON(pi, nil))}
}

// mintCharge creates the charge a confirm produced and points the intent's
// latest_charge at it. pm is nil for a hosted-checkout payment, which gets the
// default card; failure is the failure_code of a declined attempt.
func (s *server) mintCharge(pi *paymentIntent, pm *paymentMethod, failure string) *charge {
	s.seq++
	ch := &charge{
		ID: fmt.Sprintf("ch_fake%s%04d", s.nonce, s.seq), IntentID: pi.ID, SessionID: pi.SessionID,
		AmountMinor: pi.AmountMinor, Currency: pi.Currency, CustomerID: pi.CustomerID,
		Status: "succeeded", Card: defaultCard, Description: pi.Description, Created: time.Now().Unix(),
	}
	if pm != nil {
		ch.PaymentMethodID, ch.Card = pm.ID, pm.Card
	}
	if failure != "" {
		ch.Status, ch.FailureCode, ch.FailureMessage = "failed", failure, "Your card was declined."
	} else {
		ch.BalanceTxnID = fmt.Sprintf("txn_fake%s%04d", s.nonce, s.seq)
	}
	s.charges[ch.ID] = ch
	pi.ChargeID = ch.ID
	return ch
}

// requireClientSecret is the check Stripe applies to a confirm: a caller acting
// with a PUBLISHABLE key (a browser) must present the intent's client_secret,
// and any caller that presents one must present the right one. A secret-key
// caller (the billing service, through stripe-go) never sends it and is not
// asked to. It answers false after writing the refusal.
func (s *server) requireClientSecret(w http.ResponseWriter, r *http.Request, form url.Values, want, kind string) bool {
	got := form.Get("client_secret")
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	publishable := strings.HasPrefix(auth, "Bearer pk_") || strings.HasPrefix(form.Get("key"), "pk_")
	if got == "" && !publishable {
		return true
	}
	if got != want {
		s.mu.Unlock()
		s.fail(w, 401, "invalid_request_error", kind+"_authentication_failure",
			"The client_secret provided does not match the client_secret associated with the "+kind+".")
		return false
	}
	return true
}
