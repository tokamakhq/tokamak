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
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// deliver POSTs a signed event and reports what the receiver said, so a driver
// script can assert on the webhook's own outcome rather than guessing.
//
// It MUST be called with s.mu released: the receiver answers a webhook by
// reading the object back (GET /v1/payment_intents/:id with expansions), and a
// delivery made under the lock would wait on itself.
func (s *server) deliver(event map[string]any) map[string]any {
	payload, _ := json.Marshal(event)
	if s.webhookURL == "" {
		return map[string]any{"delivered": false, "event": event}
	}
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte(s.webhookSecret))
	fmt.Fprintf(mac, "%d.%s", ts, payload)
	sig := fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))

	req, err := http.NewRequest(http.MethodPost, s.webhookURL, bytes.NewReader(payload))
	if err != nil {
		return map[string]any{"delivered": false, "error": err.Error(), "event_id": event["id"]}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Stripe-Signature", sig)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return map[string]any{"delivered": false, "error": err.Error(), "event_id": event["id"]}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	return map[string]any{
		"delivered": true, "event_id": event["id"], "event_type": event["type"],
		"webhook_status": resp.StatusCode, "webhook_body": string(body),
	}
}

// deliverAsync is what the Stripe API paths use: Stripe answers the API call
// and sends the webhook from another process, so the two race — the receiver
// may see payment_intent.succeeded before its own confirm call has returned.
// The _control endpoints and browser pages stay synchronous, because their
// callers want the delivery result.
func (s *server) deliverAsync(events []map[string]any) {
	for _, ev := range events {
		go func(ev map[string]any) {
			res := s.deliver(ev)
			log.Printf("fakestripe: %v -> %v", ev["type"], res["webhook_status"])
		}(ev)
	}
}

// ── JSON shapes ────────────────────────────────────────────────────────────

func (s *server) sessionJSON(sess *session, expand []string) map[string]any {
	out := map[string]any{
		"id": sess.ID, "object": "checkout.session", "url": sess.URL,
		"status": sess.Status, "payment_status": sess.PaymentStatus,
		"amount_total": sess.AmountMinor, "currency": strings.ToLower(sess.Currency),
		"livemode": s.livemode, "expires_at": sess.ExpiresAt,
		"metadata": sess.Metadata,
	}
	if sess.CustomerID != "" {
		out["customer"] = map[string]any{"id": sess.CustomerID, "object": "customer"}
	}
	wantIntent := sess.IntentID != ""
	if !wantIntent {
		return out
	}
	pi := map[string]any{"id": sess.IntentID, "object": "payment_intent"}
	if ch := s.charges[sess.ChargeID]; ch != nil && expandedAny(expand, "payment_intent.latest_charge") {
		pi["latest_charge"] = s.chargeJSON(ch, expand)
	}
	out["payment_intent"] = pi
	return out
}

func (s *server) chargeJSON(ch *charge, expand []string) map[string]any {
	status := firstNonEmpty(ch.Status, "succeeded")
	created := ch.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	out := map[string]any{
		"id": ch.ID, "object": "charge", "amount": ch.AmountMinor,
		"amount_refunded": ch.RefundedMinor, "currency": strings.ToLower(ch.Currency),
		"disputed": ch.Disputed, "livemode": s.livemode,
		"created":        created,
		"status":         status,
		"paid":           status == "succeeded",
		"description":    orNil(ch.Description),
		"customer":       orNil(ch.CustomerID),
		"payment_method": orNil(ch.PaymentMethodID),
		"payment_intent": map[string]any{"id": ch.IntentID, "object": "payment_intent"},
		"payment_method_details": map[string]any{
			"type": "card", "card": cardJSON(chargeCard(ch)),
		},
		"receipt_url": nil,
	}
	if status == "succeeded" {
		out["receipt_url"] = s.publicURL + "/receipts/" + ch.ID
	} else {
		out["failure_code"] = ch.FailureCode
		out["failure_message"] = ch.FailureMessage
	}
	if ch.BalanceTxnID != "" {
		out["balance_transaction"] = map[string]any{
			"id": ch.BalanceTxnID, "object": "balance_transaction",
		}
	}
	if expandedAny(expand, "refunds") {
		data := []any{}
		for _, ref := range s.refunds {
			if ref.ChargeID == ch.ID {
				data = append(data, s.refundJSON(ref, false))
			}
		}
		out["refunds"] = map[string]any{"object": "list", "has_more": false, "data": data}
	}
	return out
}

// chargeCard is the card a charge was made with, or the default one for a
// hosted-checkout charge the fake never saw a card for.
func chargeCard(ch *charge) card {
	if ch.Card.Last4 == "" {
		return defaultCard
	}
	return ch.Card
}

func (s *server) refundJSON(ref *refund, withCharge bool) map[string]any {
	out := map[string]any{
		"id": ref.ID, "object": "refund", "amount": ref.AmountMinor,
		"currency": strings.ToLower(ref.Currency), "status": ref.Status,
		"created": ref.Created, "metadata": ref.Metadata,
	}
	if withCharge {
		if ch := s.charges[ref.ChargeID]; ch != nil {
			out["charge"] = map[string]any{
				"id": ch.ID, "object": "charge", "created": ch.AmountMinor,
				"livemode": s.livemode,
			}
			out["payment_intent"] = map[string]any{"id": ch.IntentID, "object": "payment_intent"}
		}
	} else {
		out["charge"] = ref.ChargeID
	}
	return out
}

func (s *server) disputeJSON(d *dispute) map[string]any {
	return map[string]any{
		"id": d.ID, "object": "dispute", "charge": d.ChargeID,
		"amount": d.AmountMinor, "currency": strings.ToLower(d.Currency),
		"status": d.Status, "reason": d.Reason, "created": d.Created,
		"livemode": s.livemode,
	}
}

func (s *server) customerJSON(c *customer) map[string]any {
	return map[string]any{
		"id": c.ID, "object": "customer", "livemode": s.livemode,
		"email": c.Email, "name": c.Name, "metadata": nonNil(c.Metadata),
		"created": c.Created, "default_source": nil,
		"invoice_settings": map[string]any{
			"default_payment_method": orNil(c.DefaultPaymentMethodID),
		},
	}
}

func (s *server) paymentMethodJSON(pm *paymentMethod) map[string]any {
	return map[string]any{
		"id": pm.ID, "object": "payment_method", "type": "card",
		"livemode": s.livemode, "created": pm.Created,
		"customer": orNil(pm.CustomerID), "card": cardJSON(pm.Card),
		"metadata": map[string]string{},
	}
}

func cardJSON(c card) map[string]any {
	return map[string]any{
		"brand": c.Brand, "last4": c.Last4, "exp_month": c.ExpMonth, "exp_year": c.ExpYear,
		"funding": "credit", "country": "US",
	}
}

// setupIntentJSON and paymentIntentJSON expand STRICTLY — nil means nothing
// expanded — unlike the checkout-era shapes above. The events these objects
// ride in are built with nil, and Stripe never expands a webhook payload; the
// receiver's expandable-id decoding is exercised on the bare-string form.
func (s *server) setupIntentJSON(si *setupIntent, expand []string) map[string]any {
	out := map[string]any{
		"id": si.ID, "object": "setup_intent", "client_secret": si.ClientSecret,
		"status": si.Status, "customer": orNil(si.CustomerID), "usage": si.Usage,
		"livemode": s.livemode, "metadata": nonNil(si.Metadata), "created": si.Created,
		"payment_method_types": si.PaymentMethodTypes,
		"payment_method":       nil,
		"last_setup_error":     mapOrNil(si.LastSetupError),
		"next_action":          mapOrNil(si.NextAction),
	}
	if si.PaymentMethodID != "" {
		out["payment_method"] = si.PaymentMethodID
		if pm := s.paymentMethods[si.PaymentMethodID]; pm != nil && wantsExpand(expand, "payment_method") {
			out["payment_method"] = s.paymentMethodJSON(pm)
		}
	}
	return out
}

func (s *server) paymentIntentJSON(pi *paymentIntent, expand []string) map[string]any {
	var received int64
	if pi.Status == "succeeded" {
		received = pi.AmountMinor
	}
	out := map[string]any{
		"id": pi.ID, "object": "payment_intent", "client_secret": pi.ClientSecret,
		"amount": pi.AmountMinor, "amount_received": received, "amount_capturable": int64(0),
		"currency": strings.ToLower(pi.Currency), "customer": orNil(pi.CustomerID),
		"status": pi.Status, "description": orNil(pi.Description),
		"livemode": s.livemode, "metadata": nonNil(pi.Metadata), "created": pi.Created,
		"payment_method_types": pi.PaymentMethodTypes,
		"setup_future_usage":   orNil(pi.SetupFutureUsage),
		"capture_method":       "automatic",
		"confirmation_method":  "automatic",
		"payment_method":       nil,
		"latest_charge":        nil,
		"last_payment_error":   mapOrNil(pi.LastPaymentError),
		"next_action":          mapOrNil(pi.NextAction),
	}
	if pi.PaymentMethodID != "" {
		out["payment_method"] = pi.PaymentMethodID
		if pm := s.paymentMethods[pi.PaymentMethodID]; pm != nil && wantsExpand(expand, "payment_method") {
			out["payment_method"] = s.paymentMethodJSON(pm)
		}
	}
	if pi.ChargeID != "" {
		out["latest_charge"] = pi.ChargeID
		if ch := s.charges[pi.ChargeID]; ch != nil && wantsExpand(expand, "latest_charge") {
			out["latest_charge"] = s.chargeJSON(ch, subExpand(expand, "latest_charge."))
		}
	}
	return out
}

func (s *server) eventJSON(kind string, object map[string]any) map[string]any {
	s.seq++
	return map[string]any{
		"id": fmt.Sprintf("evt_fake%s%04d", s.nonce, s.seq), "object": "event",
		"type": kind, "created": time.Now().Unix(), "livemode": s.livemode,
		"api_version": "2025-01-01",
		"data":        map[string]any{"object": object},
	}
}

// cardError is the body Stripe returns (HTTP 402) when a confirm is refused by
// the card network, and the same map lands on the intent's last_payment_error.
func cardError(code, declineCode, msg string) map[string]any {
	out := map[string]any{
		"type": "card_error", "code": code, "message": msg,
		"doc_url": "https://stripe.com/docs/error-codes/" + strings.ReplaceAll(code, "_", "-"),
	}
	if declineCode != "" {
		out["decline_code"] = declineCode
	}
	return out
}

// ── plumbing ───────────────────────────────────────────────────────────────

func (s *server) form(r *http.Request) url.Values {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	vals, _ := url.ParseQuery(string(body))
	r.Body = io.NopCloser(bytes.NewReader(body))
	// Stashed so replayed/remember can compare the bytes, which is what makes
	// same-key-different-body an idempotency error rather than a silent replay.
	r.Header.Set("X-Fake-Body", string(body))
	return vals
}

// replayed answers a repeat of a create, writing the remembered answer — status
// and all, a declined confirm replays as the same 402 — and reporting true when
// the caller has nothing left to do.
//
// THE KEY IS THE KEY, and the stored BODY is compared separately. Keying the
// entry on `key+body` — which this fake did at first — makes a reused
// Idempotency-Key with DIFFERENT bytes miss the entry and create a second
// customer, session or refund. Stripe refuses that outright, and the difference
// matters: the persisted-request machinery in B3/B4b exists precisely so a
// re-drive presents byte-identical bytes, and a fake that quietly creates a
// second object would let a broken re-drive pass locally while doubling money
// against the real provider.
func (s *server) replayed(w http.ResponseWriter, r *http.Request) bool {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return false
	}
	entry, ok := s.idem[s.idemKey(r, key)]
	if !ok {
		return false
	}
	if entry.body != r.Header.Get("X-Fake-Body") {
		s.idempotencyError(w, key)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Idempotent-Replayed", "true")
	if entry.status != 0 {
		w.WriteHeader(entry.status)
	}
	_, _ = w.Write(entry.answer)
	return true
}

func (s *server) remember(r *http.Request, out map[string]any) {
	s.rememberWith(r, http.StatusOK, out)
}

// rememberWith stores an answer with its status. Stripe saves the FIRST
// outcome of a key whatever it was, including a card_error, and a re-driven
// confirm gets that same refusal back rather than a second attempt.
func (s *server) rememberWith(r *http.Request, status int, out map[string]any) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		return
	}
	raw, _ := json.Marshal(out)
	// The first answer went out through json.Encoder, newline included; the
	// replay must be the same bytes.
	raw = append(raw, '\n')
	s.idem[s.idemKey(r, key)] = idemEntry{body: r.Header.Get("X-Fake-Body"), status: status, answer: raw}
}

// idemKey scopes the key by endpoint, as Stripe does: the same key on
// /v1/refunds and /v1/customers is two different requests.
func (s *server) idemKey(r *http.Request, key string) string {
	return r.URL.Path + "|" + key
}

// idemEntry is one remembered create: the bytes it was made with, and the answer
// it produced.
type idemEntry struct {
	body   string
	status int
	answer json.RawMessage
}

// idempotencyError is Stripe's answer to a reused key with a different body.
func (s *server) idempotencyError(w http.ResponseWriter, key string) {
	s.fail(w, http.StatusBadRequest, "idempotency_error", "",
		"Keys for idempotent requests can only be used with the same parameters they "+
			"were first used with. Try using a key other than "+key)
}

func (s *server) fail(w http.ResponseWriter, status int, typ, code, msg string) {
	body := map[string]any{"type": typ, "message": msg}
	if code != "" {
		body["code"] = code
	}
	writeStatusJSON(w, status, map[string]any{"error": body})
}

func writeJSON(w http.ResponseWriter, v any) {
	writeStatusJSON(w, http.StatusOK, v)
}

func writeStatusJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// withCORS lets a browser talk to the Elements-shaped surface directly, which
// is what the web app's stub adapter does in place of js.stripe.com. Only the
// paths a browser legitimately touches are opened: creating a payment method,
// confirming an intent it holds the client_secret for, and the ONE control
// endpoint the stub adapter calls to complete 3DS (stripe-adapter-stub.tsx
// posts /_control/confirm). Creating a payment intent — where the amount lives
// — stays server-only, and so does the rest of /_control/: pay, decline,
// dispute, external-refund, require-action and state are driven by tests and
// curl, never by a page, and the fake's own /pay and /setup pages post
// same-origin forms that need no CORS. CORS is not what stops a hostile page
// from POSTing to them — a form post needs no preflight, and the loopback bind
// is that boundary — but the wildcard did let such a page READ the state and
// the webhook results back, which nothing in a browser has any business doing.
func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corsPath(r.URL.Path) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", "*")
			h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, Stripe-Version, Stripe-Account")
			h.Set("Access-Control-Max-Age", "600")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func corsPath(p string) bool {
	return strings.HasPrefix(p, "/v1/payment_methods") ||
		strings.HasPrefix(p, "/v1/setup_intents") ||
		p == "/_control/confirm" ||
		(strings.HasPrefix(p, "/v1/payment_intents/") && strings.HasSuffix(p, "/confirm"))
}

func metadataFromForm(vals url.Values) map[string]string {
	return metadataFromFormPrefix(vals, "metadata[")
}

// metadataFromFormPrefix reads a bracketed map out of a form: `prefix` is the
// opening up to and including the last "[", so "metadata[" reads metadata[k]
// and "payment_intent_data[metadata][" reads the nested one.
func metadataFromFormPrefix(vals url.Values, prefix string) map[string]string {
	out := map[string]string{}
	for k := range vals {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, "]") {
			out[strings.TrimSuffix(strings.TrimPrefix(k, prefix), "]")] = vals.Get(k)
		}
	}
	return out
}

// typesFromForm reads payment_method_types[N] in index order; a request that
// names none (automatic_payment_methods) gets card, the only type the fake has.
func typesFromForm(vals url.Values) []string {
	idx := []int{}
	byIdx := map[int]string{}
	for k := range vals {
		if strings.HasPrefix(k, "payment_method_types[") && strings.HasSuffix(k, "]") {
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(k, "payment_method_types["), "]"))
			if err == nil {
				idx = append(idx, n)
				byIdx[n] = vals.Get(k)
			}
		}
	}
	if len(idx) == 0 {
		return []string{"card"}
	}
	sort.Ints(idx)
	out := make([]string, 0, len(idx))
	for _, n := range idx {
		out = append(out, byIdx[n])
	}
	return out
}

// expandOf gathers expand[] from wherever stripe-go put it: the query on a GET,
// the form body on a POST.
// expandOf collects the requested expansions from the query string and the form
// body.
//
// STRIPE'S CLIENTS DO NOT AGREE ON THE PARAMETER SHAPE, and reading only one of
// them is a silent under-expansion rather than an error. curl and the JS SDK
// send `expand[]=latest_charge`; the GO SDK sends INDEXED keys,
// `expand[0]=latest_charge&expand[1]=…`; some senders use a bare `expand`.
// Reading only `expand[]` meant every retrieve from the Go service came back
// with `latest_charge` as a bare id — so the receipt url and the card brand
// were absent, the deposit settled without them, and nothing anywhere failed.
// A fake that under-expands invents an integration bug that production does not
// have, which is worse than not having the fake.
func expandOf(r *http.Request, form url.Values) []string {
	out := []string{}
	for _, vals := range []url.Values{r.URL.Query(), form} {
		for key, v := range vals {
			if key == "expand" || key == "expand[]" || strings.HasPrefix(key, "expand[") {
				out = append(out, v...)
			}
		}
	}
	return out
}

// expandedAny reports whether any requested expansion reaches the given path.
// Stripe expands a prefix implicitly, so "payment_intent.latest_charge.x"
// implies "payment_intent.latest_charge" — and this fake is generous on
// purpose: over-expanding cannot make a caller wrong, while under-expanding
// makes a guarded dereference look like an absent field.
func expandedAny(expand []string, path string) bool {
	if len(expand) == 0 {
		return true
	}
	for _, e := range expand {
		if strings.HasPrefix(e, path) || strings.HasPrefix(path, e) {
			return true
		}
	}
	return false
}

// wantsExpand is the strict form: only an explicit request (or a deeper path
// under it) expands, and nil expands nothing.
func wantsExpand(expand []string, path string) bool {
	for _, e := range expand {
		if e == path || strings.HasPrefix(e, path+".") {
			return true
		}
	}
	return false
}

// subExpand rebases expansions under a prefix, so latest_charge.refunds becomes
// refunds for the charge shape. An empty result stays non-nil so the generous
// checkout-era shape does not read it as "expand everything".
func subExpand(expand []string, prefix string) []string {
	out := []string{"-"}
	for _, e := range expand {
		if strings.HasPrefix(e, prefix) {
			out = append(out, strings.TrimPrefix(e, prefix))
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// orNil renders an optional Stripe string field: null when unset, as Stripe
// does, rather than an empty string a decoder might mistake for a value.
func orNil(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func mapOrNil(m map[string]any) any {
	if m == nil {
		return nil
	}
	return m
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
