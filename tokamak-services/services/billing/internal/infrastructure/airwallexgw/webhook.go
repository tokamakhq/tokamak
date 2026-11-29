package airwallexgw

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"tokamak/billing/internal/domain/billing"
)

// The webhook and event classification (plan §5.3, MP-6, MP-8, MP-16).

// MaxTimestampSkew bounds how far an event's `x-timestamp` may be from our
// clock. The signature covers the timestamp, so a replayed request outside the
// window is refused without anything about the body being examined.
const MaxTimestampSkew = 5 * time.Minute

// event is Airwallex's envelope: `{id, name, account_id, data:{object},
// created_at, version}` [doc].
type event struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AccountID string `json:"account_id"`
	Data      struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
	CreatedAt string `json:"created_at"`
	Version   string `json:"version"`
}

// VerifyWebhook authenticates an envelope: HMAC-SHA256(secret, x-timestamp ‖ raw
// body), hex, compared constant-time against `x-signature`, with a timestamp
// tolerance window — FIRST, before anything branches on the body.
//
// Airwallex events carry NO livemode (MP-8). The event's band is the configured
// environment's, asserted here; and because the adapter writes `tokamak_livemode`
// into every intent's metadata at creation, a payment or refund event whose
// `data.object.metadata` disagrees with the environment is refused with the same
// 400 the signature failure gets, BEFORE it is stored (plan §5.3). Dispute events
// carry no metadata of ours and rely on the per-subscription secret, own-id
// attribution and the live-credential re-read.
func (g *Gateway) VerifyWebhook(env billing.WebhookEnvelope) (billing.ProviderEvent, error) {
	secret := strings.TrimSpace(g.cfg.WebhookSecret)
	if secret == "" {
		return billing.ProviderEvent{}, errors.New("airwallexgw: refusing to verify a webhook with an empty signing secret")
	}
	ts := strings.TrimSpace(env.Header("x-timestamp"))
	sig := strings.TrimSpace(env.Header("x-signature"))
	if ts == "" || sig == "" {
		return billing.ProviderEvent{}, errors.New("airwallexgw: missing x-timestamp or x-signature")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write(env.Body)
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(want)) {
		return billing.ProviderEvent{}, errors.New("airwallexgw: signature mismatch")
	}
	// The timestamp is milliseconds since the epoch [doc]; seconds are accepted
	// too, because the difference is unambiguous by magnitude.
	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return billing.ProviderEvent{}, errors.New("airwallexgw: x-timestamp is not an integer")
	}
	var sent time.Time
	if tsInt > 1e12 {
		sent = time.UnixMilli(tsInt)
	} else {
		sent = time.Unix(tsInt, 0)
	}
	now := env.ReceivedAt
	if now.IsZero() {
		now = g.now()
	}
	if d := now.Sub(sent); d > MaxTimestampSkew || d < -MaxTimestampSkew {
		return billing.ProviderEvent{}, errors.New("airwallexgw: x-timestamp is outside the tolerance window")
	}

	var ev event
	if err := json.Unmarshal(env.Body, &ev); err != nil {
		return billing.ProviderEvent{}, errors.New("airwallexgw: event body does not parse")
	}
	if strings.TrimSpace(ev.ID) == "" || strings.TrimSpace(ev.Name) == "" {
		return billing.ProviderEvent{}, errors.New("airwallexgw: event carries no id or name")
	}
	// The band guard on OUR metadata (plan §5.3). A tag that is present but is
	// neither "true" nor "false" is refused too: it is not a value this adapter
	// ever writes.
	if liv, present := metadataLivemode(ev.Data.Object); present && liv != g.Livemode() {
		return billing.ProviderEvent{}, errors.New("airwallexgw: the object's tokamak_livemode disagrees with the configured environment")
	}
	if malformed := metadataLivemodeMalformed(ev.Data.Object); malformed {
		return billing.ProviderEvent{}, errors.New("airwallexgw: the object's tokamak_livemode is neither true nor false")
	}
	return billing.ProviderEvent{
		Provider:   billing.ProviderAirwallex,
		ID:         ev.ID,
		Type:       ev.Name,
		Livemode:   g.Livemode(),
		APIVersion: ev.Version,
		Payload:    append(json.RawMessage(nil), env.Body...),
		ReceivedAt: env.ReceivedAt,
	}, nil
}

// metadataLivemode reads `metadata.tokamak_livemode` off an object, when present.
func metadataLivemode(object json.RawMessage) (bool, bool) {
	if len(object) == 0 {
		return false, false
	}
	var o struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(object, &o); err != nil {
		return false, false
	}
	v, ok := o.Metadata[metaLivemode]
	if !ok {
		return false, false
	}
	switch v {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	// Present but neither value: not ours, or corrupted. Reported as PRESENT with
	// the band that cannot match (the caller refuses it), never silently as demo.
	return false, false
}

// Metadata keys the adapter writes. The three `tokamak_*` keys are the same
// ones the Stripe adapter writes, so every downstream reader sees one shape.
const (
	metaDepositID      = "tokamak_deposit_id"
	metaSubjectID      = "tokamak_billing_subject_id"
	metaLivemode       = "tokamak_livemode"
	metaPrincipalMinor = "principal_minor"
	metaFeeMinor       = "fee_minor"
	metaWalletID       = "tokamak_wallet_id"
	metaSetupOperation = "tokamak_setup_operation"
	metaRefundOrderID  = billing.RefundOrderMetadataKey
)

// Classify maps an event `name` onto the domain's classification (plan §5.3).
//
// The rule for Airwallex is MP-16: the intent survives a failed attempt, so no
// attempt-level event and no `payment_failed` event may terminalise a deposit;
// they request a re-read, and the re-read maps `REQUIRES_PAYMENT_METHOD` back to
// CHECKOUT_CREATED (still payable) and `CANCELLED` to CANCELLED.
func (g *Gateway) Classify(ev billing.ProviderEvent) (billing.EventClassification, error) {
	var parsed event
	if err := json.Unmarshal(ev.Payload, &parsed); err != nil {
		return billing.EventClassification{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: 409,
			Message:  "inbox event " + ev.ID + " payload no longer parses: " + err.Error(),
			Terminal: true,
		}
	}
	name := parsed.Name
	if name == "" {
		name = ev.Type
	}
	obj := parsed.Data.Object
	switch {
	case name == "payment_intent.succeeded":
		c := g.classifyIntent(obj)
		c.PaidClaim = true
		c.StatusHint = billing.PaymentSucceeded
		c.SettlementCommand = billing.DepositCreditCommand(c.DepositID)
		return c, nil
	case name == "payment_intent.requires_customer_action":
		c := g.classifyIntent(obj)
		c.StatusHint = billing.PaymentRequiresAction
		return c, nil
	case name == "payment_intent.pending", name == "payment_intent.pending_review":
		c := g.classifyIntent(obj)
		c.StatusHint = billing.PaymentProcessing
		return c, nil
	case name == "payment_intent.cancelled", name == "payment_intent.canceled":
		c := g.classifyIntent(obj)
		c.ReReadRequested = true
		c.FailureCode = "cancelled"
		return c, nil
	case name == "payment_intent.payment_failed":
		c := g.classifyIntent(obj)
		c.ReReadRequested = true
		c.FailureCode = firstNonEmpty(intentFailureCode(obj), "payment_failed")
		return c, nil
	case strings.HasPrefix(name, "payment_attempt."):
		suffix := strings.TrimPrefix(name, "payment_attempt.")
		switch suffix {
		case "authorization_failed", "authentication_failed", "risk_declined", "failed_to_process",
			"expired", "cancelled", "canceled":
			c := g.classifyAttempt(obj)
			c.ReReadRequested = true
			c.FailureCode = firstNonEmpty(attemptFailureCode(obj), suffix)
			return c, nil
		}
		// received, authorized, capture_requested, settled, paid,
		// pending_authorization, authentication_redirected: stored, no effect —
		// the intent event carries the fact.
		return billing.EventClassification{Actionable: false}, nil
	case strings.HasPrefix(name, "refund."):
		return g.classifyRefund(obj)
	case strings.HasPrefix(name, "payment_dispute."):
		return g.classifyDispute(obj)
	case name == "payment_consent.verified":
		return g.classifyConsent(obj, billing.PaymentMethodAttach)
	case name == "payment_consent.disabled":
		return g.classifyConsent(obj, billing.PaymentMethodDetach)
	case name == "payment_method.detached", name == "payment_method.disabled":
		return g.classifyPaymentMethod(obj)
	}
	return billing.EventClassification{Actionable: false}, nil
}

// eventIntent is the narrow projection of a payment intent payload: the ids the
// drain resolves through and our metadata. Amounts are deliberately absent — a
// stored payload is history and every credit rests on a re-read.
type eventIntent struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	CustomerID string            `json:"customer_id"`
	Metadata   map[string]string `json:"metadata"`
	Latest     *struct {
		ID string `json:"id"`
	} `json:"latest_payment_attempt"`
	LastError *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_error"`
}

func (g *Gateway) classifyIntent(obj json.RawMessage) billing.EventClassification {
	var pi eventIntent
	_ = json.Unmarshal(obj, &pi)
	c := billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindPayment,
		PaymentIntentID: pi.ID,
		DepositID:       pi.Metadata[metaDepositID],
		SubjectID:       pi.Metadata[metaSubjectID],
		Binding:         pi.Metadata[billing.BindingMetadataKey],
		CustomerID:      pi.CustomerID,
	}
	if pi.Latest != nil {
		c.ChargeID = pi.Latest.ID
	}
	return c
}

func intentFailureCode(obj json.RawMessage) string {
	var pi eventIntent
	_ = json.Unmarshal(obj, &pi)
	if pi.LastError != nil {
		return pi.LastError.Code
	}
	return ""
}

type eventAttempt struct {
	ID              string `json:"id"`
	PaymentIntentID string `json:"payment_intent_id"`
	Status          string `json:"status"`
	FailureCode     string `json:"failure_code"`
	FailureReason   string `json:"failure_reason"`
}

func (g *Gateway) classifyAttempt(obj json.RawMessage) billing.EventClassification {
	var at eventAttempt
	_ = json.Unmarshal(obj, &at)
	return billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindPayment,
		PaymentIntentID: at.PaymentIntentID,
		ChargeID:        at.ID,
		FailureMsg:      at.FailureReason,
	}
}

func attemptFailureCode(obj json.RawMessage) string {
	var at eventAttempt
	_ = json.Unmarshal(obj, &at)
	return at.FailureCode
}

type eventRefund struct {
	ID               string            `json:"id"`
	PaymentIntentID  string            `json:"payment_intent_id"`
	PaymentAttemptID string            `json:"payment_attempt_id"`
	Status           string            `json:"status"`
	Metadata         map[string]string `json:"metadata"`
}

// classifyRefund: `refund:<attempt>:external` with the refund id; the settlement
// enumerates the ATTEMPT's refunds (plan §5.6). A refund carries both ids [doc],
// so the thin-event problem Stripe has does not arise; one that carries neither
// is refused and recorded by the drain.
func (g *Gateway) classifyRefund(obj json.RawMessage) (billing.EventClassification, error) {
	var r eventRefund
	if err := json.Unmarshal(obj, &r); err != nil {
		return billing.EventClassification{}, errors.New("airwallexgw: cannot decode refund from event")
	}
	if r.ID == "" {
		return billing.EventClassification{}, errors.New("airwallexgw: refund event carries no refund id")
	}
	return billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindRefund,
		RefundID:        r.ID,
		ChargeID:        r.PaymentAttemptID,
		PaymentIntentID: r.PaymentIntentID,
	}, nil
}

type eventDispute struct {
	ID               string `json:"id"`
	PaymentIntentID  string `json:"payment_intent_id"`
	PaymentAttemptID string `json:"payment_attempt_id"`
	Stage            string `json:"stage"`
	Status           string `json:"status"`
}

func (g *Gateway) classifyDispute(obj json.RawMessage) (billing.EventClassification, error) {
	var d eventDispute
	if err := json.Unmarshal(obj, &d); err != nil {
		return billing.EventClassification{}, errors.New("airwallexgw: cannot decode dispute from event")
	}
	if d.ID == "" {
		return billing.EventClassification{}, errors.New("airwallexgw: dispute event carries no dispute id")
	}
	return billing.EventClassification{
		Actionable:        true,
		Kind:              billing.EventKindDispute,
		DisputeID:         d.ID,
		DisputeStatusHint: d.Stage + "/" + d.Status,
		ChargeID:          d.PaymentAttemptID,
		PaymentIntentID:   d.PaymentIntentID,
	}, nil
}

type eventConsent struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer_id"`
	Status     string `json:"status"`
}

// classifyConsent: the consent id IS the chargeable handle `payment_methods`
// stores, so a `verified` attaches through it and a `disabled` detaches it
// directly (plan §5.3).
func (g *Gateway) classifyConsent(obj json.RawMessage, action billing.PaymentMethodAction) (billing.EventClassification, error) {
	var c eventConsent
	if err := json.Unmarshal(obj, &c); err != nil {
		return billing.EventClassification{}, errors.New("airwallexgw: cannot decode consent from event")
	}
	if c.ID == "" {
		return billing.EventClassification{}, errors.New("airwallexgw: consent event carries no consent id")
	}
	out := billing.EventClassification{
		Actionable:          true,
		Kind:                billing.EventKindPaymentMethod,
		PaymentMethodAction: action,
		CustomerID:          c.CustomerID,
	}
	if action == billing.PaymentMethodAttach {
		out.SetupIntentID = c.ID
	} else {
		out.PaymentMethodID = c.ID
	}
	return out, nil
}

type eventPaymentMethod struct {
	ID         string `json:"id"`
	CustomerID string `json:"customer_id"`
}

// classifyPaymentMethod: an `mtd_…` id we do NOT store. The action is `detach`
// with the method id and the customer, and the handler resolves the affected
// consents through the provider after resolving the customer to our wallet
// (plan §5.3).
func (g *Gateway) classifyPaymentMethod(obj json.RawMessage) (billing.EventClassification, error) {
	var pm eventPaymentMethod
	if err := json.Unmarshal(obj, &pm); err != nil {
		return billing.EventClassification{}, errors.New("airwallexgw: cannot decode payment method from event")
	}
	if pm.ID == "" {
		return billing.EventClassification{}, errors.New("airwallexgw: payment method event carries no id")
	}
	return billing.EventClassification{
		Actionable:          true,
		Kind:                billing.EventKindPaymentMethod,
		PaymentMethodAction: billing.PaymentMethodDetach,
		PaymentMethodID:     pm.ID,
		CustomerID:          pm.CustomerID,
	}, nil
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

// SignWebhook builds the `x-signature` value for a body and timestamp, for the
// dev fake and the tests. The production route never signs.
func SignWebhook(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// metadataLivemodeMalformed reports a `tokamak_livemode` tag that is present but
// is not one of the two values this adapter writes.
func metadataLivemodeMalformed(object json.RawMessage) bool {
	if len(object) == 0 {
		return false
	}
	var o struct {
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(object, &o); err != nil {
		return false
	}
	v, ok := o.Metadata[metaLivemode]
	return ok && v != "true" && v != "false"
}
