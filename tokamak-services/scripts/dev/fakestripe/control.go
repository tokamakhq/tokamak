package main

import (
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The control surface for intents and the browser pages the Elements flow
// lands on. The Stripe-shaped handlers themselves are in intents.go.

// ── control surface ────────────────────────────────────────────────────────

// controlConfirm is "the customer completed 3DS": it succeeds an intent
// regardless of its card's script and delivers the webhook synchronously. A
// succeeded intent is re-announced with the same charge, the redelivery the
// receiver must dedupe. With only pm=, it clears that card's script.
func (s *server) controlConfirm(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("intent") == "" && q.Get("pm") != "" {
		s.scriptCard(w, q.Get("pm"), "")
		return
	}
	id, pmID := q.Get("intent"), q.Get("payment_method")
	s.mu.Lock()
	var events []map[string]any
	switch {
	case strings.HasPrefix(id, "pi_"):
		pi := s.paymentIntents[id]
		if pi == nil {
			s.mu.Unlock()
			s.fail(w, 404, "invalid_request_error", "resource_missing", "no such payment intent: "+id)
			return
		}
		if pi.Status == "succeeded" {
			events = []map[string]any{s.eventJSON("payment_intent.succeeded", s.paymentIntentJSON(pi, nil))}
			break
		}
		status, errBody, evs := s.confirmPI(pi, pmID, true)
		if errBody != nil {
			s.mu.Unlock()
			writeStatusJSON(w, status, errBody)
			return
		}
		events = evs
	case strings.HasPrefix(id, "seti_"):
		si := s.setupIntents[id]
		if si == nil {
			s.mu.Unlock()
			s.fail(w, 404, "invalid_request_error", "resource_missing", "no such setup intent: "+id)
			return
		}
		if si.Status == "succeeded" {
			events = []map[string]any{s.eventJSON("setup_intent.succeeded", s.setupIntentJSON(si, nil))}
			break
		}
		status, errBody, evs := s.confirmSI(si, pmID, true)
		if errBody != nil {
			s.mu.Unlock()
			writeStatusJSON(w, status, errBody)
			return
		}
		events = evs
	default:
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "", "intent must be a pi_… or seti_… id")
		return
	}
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlDecline fails a payment intent with card_declined now (intent=), or
// scripts a saved card so every LATER confirm declines (pm=) — the auto top-up
// case, where the job creates the intent long after the test set the card up.
func (s *server) controlDecline(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("intent") == "" {
		s.scriptCard(w, q.Get("pm"), scriptDecline)
		return
	}
	s.mu.Lock()
	pi := s.paymentIntents[q.Get("intent")]
	if pi == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such payment intent: "+q.Get("intent"))
		return
	}
	if pi.Status == "succeeded" {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "payment_intent_unexpected_state", "the intent has already succeeded")
		return
	}
	_, events := s.declinePI(pi, s.paymentMethods[pi.PaymentMethodID])
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

// controlRequireAction parks a payment intent in requires_action (intent=), or
// scripts a saved card to need 3DS on every later confirm (pm=).
func (s *server) controlRequireAction(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("intent") == "" {
		s.scriptCard(w, q.Get("pm"), scriptRequireAction)
		return
	}
	s.mu.Lock()
	pi := s.paymentIntents[q.Get("intent")]
	if pi == nil {
		s.mu.Unlock()
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such payment intent: "+q.Get("intent"))
		return
	}
	if pi.Status == "succeeded" {
		s.mu.Unlock()
		s.fail(w, 400, "invalid_request_error", "payment_intent_unexpected_state", "the intent has already succeeded")
		return
	}
	events := s.requireActionPI(pi)
	s.mu.Unlock()
	writeJSON(w, s.deliverAll(events))
}

func (s *server) scriptCard(w http.ResponseWriter, pmID, script string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pm := s.paymentMethods[pmID]
	if pm == nil {
		s.fail(w, 404, "invalid_request_error", "resource_missing", "no such payment method: "+pmID)
		return
	}
	pm.Script = script
	out := s.paymentMethodJSON(pm)
	out["script"] = script
	writeJSON(w, out)
}

// ── browser pages ──────────────────────────────────────────────────────────

// setupPage is the hosted leg of saving a card: GET renders a "Save card"
// button; POST .../confirm mints a visa 4242, attaches it, succeeds the intent,
// delivers setup_intent.succeeded FIRST (so the return leg races the inbox, as
// with Stripe) and redirects to return_url — carrying setup_intent,
// setup_intent_client_secret and redirect_status the way Stripe's redirect does.
func (s *server) setupPage(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/setup/")
	id, action, _ := strings.Cut(rest, "/")
	returnURL := r.URL.Query().Get("return_url")
	s.mu.Lock()
	si := s.setupIntents[id]
	s.mu.Unlock()
	if si == nil {
		http.Error(w, "no such setup intent: "+id, http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodGet && action == "":
		confirm := "/setup/" + si.ID + "/confirm"
		if returnURL != "" {
			confirm += "?return_url=" + url.QueryEscape(returnURL)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, setupPageHTML, html.EscapeString(si.ID), html.EscapeString(si.CustomerID), html.EscapeString(confirm))
	case r.Method == http.MethodPost && action == "confirm":
		s.mu.Lock()
		s.seq++
		pm := &paymentMethod{
			ID: fmt.Sprintf("pm_fake%s%04d", s.nonce, s.seq), Created: time.Now().Unix(),
			Card: card{Brand: "visa", Last4: "4242", ExpMonth: 12, ExpYear: int64(time.Now().Year() + 5)},
		}
		s.paymentMethods[pm.ID] = pm
		status, errBody, events := s.confirmSI(si, pm.ID, true)
		s.mu.Unlock()
		if errBody != nil {
			writeStatusJSON(w, status, errBody)
			return
		}
		res := s.deliverAll(events)
		log.Printf("fakestripe: browser saved card on %s -> webhook %v", id, res["webhook_status"])
		if returnURL == "" {
			writeJSON(w, res)
			return
		}
		u, ok := safeReturnURL(returnURL)
		if !ok {
			http.Error(w, "bad return_url: an absolute http(s) URL is required", http.StatusBadRequest)
			return
		}
		q := u.Query()
		q.Set("setup_intent", si.ID)
		q.Set("setup_intent_client_secret", si.ClientSecret)
		q.Set("redirect_status", "succeeded")
		u.RawQuery = q.Encode()
		http.Redirect(w, r, u.String(), http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

const setupPageHTML = `<!doctype html><html><head><meta charset="utf-8"><title>fakestripe setup</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#222}
button{font:inherit;padding:.6rem 1.2rem;border-radius:.4rem;border:1px solid #635bff;background:#635bff;color:#fff;cursor:pointer}</style></head><body>
<h1>fakestripe</h1><p>This is a development stand-in for saving a card with Stripe. No card is involved; a visa ending 4242 will be saved.</p>
<p>Setup intent <code>%s</code><br>Customer <code>%s</code></p>
<form method="post" action="%s"><button id="fakestripe-save-card">Save card</button></form>
</body></html>`

// receiptPage is what a charge's receipt_url points at.
func (s *server) receiptPage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	ch := s.charges[r.PathValue("id")]
	s.mu.Unlock()
	if ch == nil {
		http.Error(w, "no such charge: "+r.PathValue("id"), http.StatusNotFound)
		return
	}
	c := chargeCard(ch)
	created := ch.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, receiptPageHTML,
		html.EscapeString(ch.ID), float64(ch.AmountMinor)/100, html.EscapeString(strings.ToUpper(ch.Currency)),
		html.EscapeString(firstNonEmpty(ch.Status, "succeeded")),
		html.EscapeString(c.Brand), html.EscapeString(c.Last4),
		time.Unix(created, 0).UTC().Format("2 Jan 2006 15:04 UTC"),
		html.EscapeString(ch.Description))
}

const receiptPageHTML = `<!doctype html><html><head><meta charset="utf-8"><title>fakestripe receipt</title>
<style>body{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#222}
dt{color:#666;font-size:.85rem;margin-top:.8rem}dd{margin:0}</style></head><body>
<h1>Receipt</h1><p>Development stand-in for a Stripe receipt. Charge <code>%s</code>.</p>
<dl><dt>Amount</dt><dd><strong>%.2f %s</strong></dd><dt>Status</dt><dd>%s</dd>
<dt>Paid with</dt><dd>%s ending %s</dd><dt>Date</dt><dd>%s</dd><dt>Description</dt><dd>%s</dd></dl>
</body></html>`

// safeReturnURL admits only the shape a browser redirect back to the web app
// takes: an absolute http or https URL with a host. Anything else — a scheme
// like javascript:, a bare path, an empty host — is refused. Stripe's own
// return_url takes the same shape; the fake is dev-only and on loopback, and
// still should not be the one place in the tree that redirects wherever it is
// told.
func safeReturnURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, false
	}
	return u, true
}
