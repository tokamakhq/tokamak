package stripegw

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	stripe "github.com/stripe/stripe-go/v84"
	"github.com/stripe/stripe-go/v84/webhook"

	"tokamak/billing/internal/domain/billing"
)

// MaxWebhookBody bounds a webhook request body at 1 MiB — the donor's
// `maxWebhookBody`, and the reason is the same: the signature is computed over
// the RAW bytes, so the body must be read whole before anything can be trusted,
// and an unbounded read on an unauthenticated route is a memory-exhaustion
// primitive.
const MaxWebhookBody = 1 << 20

// ignoreAPIVersionMismatch is passed to every ConstructEvent call, and it is a
// decision rather than a convenience.
//
// The SDK's DEFAULT is to reject any event whose `api_version` differs from the
// version the SDK pins (today `2026-02-25.clover`). A Stripe account's API
// version moves independently of our dependency graph, so that default turns
// routine skew into a 400 on EVERY delivery — Stripe then retries for days and
// the money never lands.
//
// It is safe here for a specific reason: the SIGNATURE is still fully verified
// (this flag only relaxes the version comparison that happens afterwards), and
// this package reads a deliberately small, long-stable set of fields off each
// payload — ids, `payment_status`, `amount_total`, `currency`, `livemode` and
// our own metadata. None of those has changed shape across a Stripe API version.
// The upgrade policy in the package doc is what keeps that claim true.
const ignoreAPIVersionMismatch = true

// VerifyEvent verifies a webhook signature and returns the parsed event.
//
// The order is not negotiable: signature FIRST, everything else after. In
// particular the livemode/band guard runs on the result of this call, never
// before it — otherwise an unauthenticated caller could probe which band the
// deployment is in by watching which payloads get a different status.
func VerifyEvent(rawBody []byte, signatureHeader, signingSecret string) (stripe.Event, error) {
	if strings.TrimSpace(signingSecret) == "" {
		// Unreachable in production: the route is not mounted without a secret
		// (presence-gates-mounting). Asserted anyway, because "verify with an
		// empty secret" is a function call away from accepting anything.
		return stripe.Event{}, errors.New("stripegw: refusing to verify a webhook with an empty signing secret")
	}
	ev, err := webhook.ConstructEventWithOptions(rawBody, signatureHeader, signingSecret,
		webhook.ConstructEventOptions{IgnoreAPIVersionMismatch: ignoreAPIVersionMismatch})
	if err != nil {
		return stripe.Event{}, err
	}
	return ev, nil
}

// VerifyWebhook is the port's inbound verb (MP-6): signature FIRST over the raw
// body, then the band asserted from the event's own `livemode`, which Stripe
// carries on every event (Capabilities().LivemodeOnEvents). The envelope's
// `Stripe-Signature` header is the credential.
func (g *Gateway) VerifyWebhook(env billing.WebhookEnvelope) (billing.ProviderEvent, error) {
	if g.webhookSecret == "" {
		return billing.ProviderEvent{}, errors.New("stripegw: no webhook signing secret is configured")
	}
	ev, err := VerifyEvent(env.Body, env.Header("Stripe-Signature"), g.webhookSecret)
	if err != nil {
		return billing.ProviderEvent{}, err
	}
	// The band, asserted on the way in (MP-8): a validly signed event from the
	// other mode is a mis-paired endpoint secret, refused before storage rather
	// than admitted for the drain to notice.
	if ev.Livemode != g.Livemode() {
		return billing.ProviderEvent{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusBadRequest,
			Message: "stripegw: event " + ev.ID + " is livemode=" + strconv.FormatBool(ev.Livemode) +
				" but this credential is livemode=" + strconv.FormatBool(g.Livemode()),
			Rule: "B3-band", Terminal: true,
		}
	}
	return billing.ProviderEvent{
		Provider:   billing.ProviderStripe,
		ID:         ev.ID,
		Type:       string(ev.Type),
		Livemode:   ev.Livemode,
		APIVersion: ev.APIVersion,
		Payload:    append(json.RawMessage(nil), env.Body...),
		ReceivedAt: env.ReceivedAt,
	}, nil
}

// Classify is the port's classification verb (MP-6): it re-parses the stored
// verified payload into the SDK event and maps it onto the domain's vocabulary.
//
// The stored payload is the RAW verified body, so this cannot fail on a row this
// service wrote — but it is parsed rather than trusted structurally, because the
// alternative is storing a decoded struct and losing the ability to re-derive a
// decision from what the provider actually said.
func (g *Gateway) Classify(ev billing.ProviderEvent) (billing.EventClassification, error) {
	parsed, err := parseStoredEvent(ev)
	if err != nil {
		return billing.EventClassification{}, err
	}
	return classifyEvent(parsed)
}

// parseStoredEvent re-parses a stored payload into an SDK event.
func parseStoredEvent(ev billing.ProviderEvent) (stripe.Event, error) {
	var out stripe.Event
	if err := json.Unmarshal(ev.Payload, &out); err != nil {
		return stripe.Event{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: 409,
			Message: "inbox event " + ev.ID + " payload no longer parses: " + err.Error(),
			// Terminal: the bytes will not change, so retrying re-reads the same
			// unparseable payload forever.
			Terminal: true,
		}
	}
	if out.ID == "" {
		out.ID = ev.ID
	}
	if out.Type == "" {
		out.Type = stripe.EventType(ev.Type)
	}
	return out, nil
}

// Event types this service acts on.
//
// The set is small and every member maps to ONE economic effect. Anything else
// is still stored in the inbox — a claimed-and-ignored event is a record that
// the provider told us something, which is worth having — but it produces no
// command.
const (
	EventCheckoutCompleted       = "checkout.session.completed"
	EventCheckoutAsyncSucceeded  = "checkout.session.async_payment_succeeded"
	EventCheckoutAsyncFailed     = "checkout.session.async_payment_failed"
	EventCheckoutExpired         = "checkout.session.expired"
	EventPaymentIntentSucceeded  = "payment_intent.succeeded"
	EventPaymentIntentFailed     = "payment_intent.payment_failed"
	EventPaymentIntentCanceled   = "payment_intent.canceled"
	EventPaymentIntentProcessing = "payment_intent.processing"
	EventPaymentIntentAction     = "payment_intent.requires_action"

	// The B4a set. Five dispute notifications and one refund notification, and
	// they collapse onto two economic effects: the dispute's debit and the
	// reversal of that debit (plus the external refund's own reversal).
	//
	// `funds_withdrawn` and `funds_reinstated` are handled beside
	// created/updated/closed rather than instead of them, because Stripe does not
	// promise which of them arrives first and either can be the only one that
	// arrives. They all mean "go and look at this dispute", and the dispute's
	// current status — re-read — is what decides what happens.
	EventDisputeCreated         = "charge.dispute.created"
	EventDisputeUpdated         = "charge.dispute.updated"
	EventDisputeClosed          = "charge.dispute.closed"
	EventDisputeFundsWithdrawn  = "charge.dispute.funds_withdrawn"
	EventDisputeFundsReinstated = "charge.dispute.funds_reinstated"
	EventChargeRefunded         = "charge.refunded"
	EventChargeRefundUpdated    = "charge.refund.updated"

	// The P2 set: saved cards. Neither moves money; both are store-and-drain like
	// the rest so a redelivery is a no-op and a lost delivery is repaired by the
	// list reconciliation on the next read.
	EventSetupIntentSucceeded  = "setup_intent.succeeded"
	EventPaymentMethodDetached = "payment_method.detached"
)

// eventSession and eventPaymentIntent are the minimal projections this package
// decodes out of an event payload.
//
// Decoding a narrow struct rather than the SDK's full `stripe.CheckoutSession`
// is deliberate: the fields below are the ones the settlement decision rests on,
// and keeping the projection small is what makes
// [ignoreAPIVersionMismatch] defensible — a version bump that reshapes a field
// we do not read cannot change a money decision.
type eventSession struct {
	ID            string            `json:"id"`
	Object        string            `json:"object"`
	Status        string            `json:"status"`
	PaymentStatus string            `json:"payment_status"`
	AmountTotal   int64             `json:"amount_total"`
	Currency      string            `json:"currency"`
	Livemode      bool              `json:"livemode"`
	Metadata      map[string]string `json:"metadata"`
	// Expandable fields arrive as either a bare id string or an object, so they
	// are decoded through json.RawMessage and resolved by [expandableID].
	Customer      json.RawMessage `json:"customer"`
	PaymentIntent json.RawMessage `json:"payment_intent"`
}

type eventPaymentIntent struct {
	ID             string            `json:"id"`
	Object         string            `json:"object"`
	Status         string            `json:"status"`
	Amount         int64             `json:"amount"`
	AmountReceived int64             `json:"amount_received"`
	Currency       string            `json:"currency"`
	Livemode       bool              `json:"livemode"`
	Metadata       map[string]string `json:"metadata"`
	Customer       json.RawMessage   `json:"customer"`
	LatestCharge   json.RawMessage   `json:"latest_charge"`
	LastPaymentErr *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_payment_error"`
	CancellationReason string `json:"cancellation_reason"`
}

// Classify decides what one verified event means.
//
// The mapping is many-to-one BY DESIGN (plan §5 B3: "converge on ONE settlement
// command per provider economic effect"). `checkout.session.completed`,
// `checkout.session.async_payment_succeeded` and `payment_intent.succeeded` are
// three notifications of one fact — this deposit was paid — and all three
// produce `deposit:<id>:credit`. Giving each its own command would credit three
// times and rely on the ledger to reject two of them, which works but hides the
// real invariant behind a constraint violation.
func classifyEvent(ev stripe.Event) (billing.EventClassification, error) {
	if ev.Data == nil || len(ev.Data.Raw) == 0 {
		return billing.EventClassification{}, errors.New("stripegw: event carries no data object")
	}
	switch string(ev.Type) {
	case EventCheckoutCompleted, EventCheckoutAsyncSucceeded, EventCheckoutAsyncFailed, EventCheckoutExpired:
		return classifySession(ev)
	case EventPaymentIntentSucceeded, EventPaymentIntentFailed, EventPaymentIntentCanceled,
		EventPaymentIntentProcessing, EventPaymentIntentAction:
		return classifyPaymentIntent(ev)
	case EventDisputeCreated, EventDisputeUpdated, EventDisputeClosed,
		EventDisputeFundsWithdrawn, EventDisputeFundsReinstated:
		return classifyDispute(ev)
	case EventChargeRefunded:
		return classifyChargeRefunded(ev)
	case EventChargeRefundUpdated:
		return classifyRefundUpdated(ev)
	case EventSetupIntentSucceeded:
		return classifySetupIntent(ev)
	case EventPaymentMethodDetached:
		return classifyPaymentMethodDetached(ev)
	}
	return billing.EventClassification{Actionable: false}, nil
}

// eventSetupIntent and eventPaymentMethod are the P2 projections, narrow for the
// same reason the others are.
type eventSetupIntent struct {
	ID            string          `json:"id"`
	Status        string          `json:"status"`
	Customer      json.RawMessage `json:"customer"`
	PaymentMethod json.RawMessage `json:"payment_method"`
}

type eventPaymentMethod struct {
	ID       string          `json:"id"`
	Customer json.RawMessage `json:"customer"`
}

// classifySetupIntent reads the ids and nothing else: the drain re-reads the
// intent, because the payload's payment method may be absent on an expansion the
// dashboard did not configure.
func classifySetupIntent(ev stripe.Event) (billing.EventClassification, error) {
	var si eventSetupIntent
	if err := json.Unmarshal(ev.Data.Raw, &si); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode setup intent from event " + ev.ID)
	}
	if si.ID == "" {
		return billing.EventClassification{}, errors.New("stripegw: setup intent event " + ev.ID + " carries no id")
	}
	return billing.EventClassification{
		Actionable:          true,
		Kind:                billing.EventKindPaymentMethod,
		PaymentMethodAction: billing.PaymentMethodAttach,
		SetupIntentID:       si.ID,
		PaymentMethodID:     expandableID(si.PaymentMethod),
		CustomerID:          expandableID(si.Customer),
	}, nil
}

// classifyPaymentMethodDetached names the card. Its `customer` is already null
// by the time the event fires, which is why the store marks by provider id.
func classifyPaymentMethodDetached(ev stripe.Event) (billing.EventClassification, error) {
	var pm eventPaymentMethod
	if err := json.Unmarshal(ev.Data.Raw, &pm); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode payment method from event " + ev.ID)
	}
	if pm.ID == "" {
		return billing.EventClassification{}, errors.New("stripegw: payment method event " + ev.ID + " carries no id")
	}
	return billing.EventClassification{
		Actionable:          true,
		Kind:                billing.EventKindPaymentMethod,
		PaymentMethodAction: billing.PaymentMethodDetach,
		PaymentMethodID:     pm.ID,
		CustomerID:          expandableID(pm.Customer),
	}, nil
}

// eventDispute and eventRefund are the narrow projections of a dispute and a
// refund payload, for the same reason [eventSession] is narrow: the fields below
// are the only ones a decision rests on, and a version bump that reshapes a field
// we do not read cannot change a money decision.
//
// Note what is ABSENT: the amount. A dispute's amount is read from the provider,
// never from the payload, so carrying it here would only offer a second, staler
// source of truth for the figure that decides how much a customer is debited.
type eventDispute struct {
	ID            string          `json:"id"`
	Object        string          `json:"object"`
	Status        string          `json:"status"`
	Charge        json.RawMessage `json:"charge"`
	PaymentIntent json.RawMessage `json:"payment_intent"`
}

type eventCharge struct {
	ID            string            `json:"id"`
	Object        string            `json:"object"`
	Metadata      map[string]string `json:"metadata"`
	PaymentIntent json.RawMessage   `json:"payment_intent"`
}

type eventRefund struct {
	ID            string          `json:"id"`
	Object        string          `json:"object"`
	Status        string          `json:"status"`
	Charge        json.RawMessage `json:"charge"`
	PaymentIntent json.RawMessage `json:"payment_intent"`
}

// classifyDispute reads the ids a dispute event names and nothing else.
//
// Every one of the five dispute event types produces the SAME classification,
// which is the point: they are five notifications about one object, and the
// drain's job is to go and ask what that object says now. Giving each its own
// command would mean five chances to decide differently about one chargeback.
func classifyDispute(ev stripe.Event) (billing.EventClassification, error) {
	var d eventDispute
	if err := json.Unmarshal(ev.Data.Raw, &d); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode dispute from event " + ev.ID)
	}
	if d.ID == "" {
		// A dispute event with no dispute id names nothing re-readable, and the
		// re-read is the only thing that may decide a money effect.
		return billing.EventClassification{}, errors.New("stripegw: dispute event " + ev.ID + " carries no dispute id")
	}
	return billing.EventClassification{
		Actionable:        true,
		Kind:              billing.EventKindDispute,
		DisputeID:         d.ID,
		DisputeStatusHint: d.Status,
		ChargeID:          expandableID(d.Charge),
		PaymentIntentID:   expandableID(d.PaymentIntent),
	}, nil
}

// classifyChargeRefunded reads the charge a refund event names.
//
// `charge.refunded`'s data object is the CHARGE, not the refund — so the refund
// objects themselves come from the authoritative re-read, which is also the only
// way to see a second refund that landed after this event was queued.
func classifyChargeRefunded(ev stripe.Event) (billing.EventClassification, error) {
	var ch eventCharge
	if err := json.Unmarshal(ev.Data.Raw, &ch); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode charge from event " + ev.ID)
	}
	if ch.ID == "" {
		return billing.EventClassification{}, errors.New("stripegw: charge event " + ev.ID + " carries no charge id")
	}
	return billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindRefund,
		ChargeID:        ch.ID,
		PaymentIntentID: expandableID(ch.PaymentIntent),
		DepositID:       ch.Metadata["tokamak_deposit_id"],
		SubjectID:       ch.Metadata["tokamak_billing_subject_id"],
		Binding:         ch.Metadata[billing.BindingMetadataKey],
	}, nil
}

// classifyRefundUpdated is the same economic effect from the other direction: a
// refund object that changed state.
//
// It matters because a refund can be created `pending` and only later succeed —
// an ACH refund, a bank that takes days — and `charge.refunded` fires at
// creation. Acting only on the creation event would take credit back for a
// refund that may still fail; acting only on this one would miss the ordinary
// instant case. Both converge on the same command and the same authoritative
// read, which is what makes handling both safe.
func classifyRefundUpdated(ev stripe.Event) (billing.EventClassification, error) {
	var r eventRefund
	if err := json.Unmarshal(ev.Data.Raw, &r); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode refund from event " + ev.ID)
	}
	// ACTIONABLE even with no charge id.
	//
	// The first version filed that shape as `ignored`, which is the wrong
	// disposition for a withdrawal notification: if this is the only event that
	// arrives — no aggregate `charge.refunded` — then filing it means the credit
	// stays spendable for money that has gone back to the customer. A refund's
	// payment intent is enough to find the deposit, and the deposit owns the charge
	// to re-read; a refund carrying NEITHER resolves to nothing and is refused and
	// recorded rather than quietly accepted.
	return billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindRefund,
		RefundID:        r.ID,
		ChargeID:        expandableID(r.Charge),
		PaymentIntentID: expandableID(r.PaymentIntent),
	}, nil
}

func classifySession(ev stripe.Event) (billing.EventClassification, error) {
	var s eventSession
	if err := json.Unmarshal(ev.Data.Raw, &s); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode checkout session from event " + ev.ID)
	}
	out := billing.EventClassification{
		Actionable:      true,
		Kind:            billing.EventKindPayment,
		DepositID:       s.Metadata["tokamak_deposit_id"],
		SubjectID:       s.Metadata["tokamak_billing_subject_id"],
		Binding:         s.Metadata[billing.BindingMetadataKey],
		SessionID:       s.ID,
		PaymentIntentID: expandableID(s.PaymentIntent),
		StatusHint:      SessionStatusToPayment(s.Status, s.PaymentStatus),
	}
	paid := s.PaymentStatus == "paid" || s.PaymentStatus == "no_payment_required"

	switch string(ev.Type) {
	case EventCheckoutExpired:
		// An expired session with `payment_status = paid` is not a contradiction
		// worth resolving here: SessionStatusToPayment already put
		// `payment_status` first, so the hint is SUCCEEDED and the credit path
		// below still runs. Expiry only becomes CANCELLED when nothing was paid.
		out.StatusHint = SessionStatusToPayment(s.Status, s.PaymentStatus)
	case EventCheckoutAsyncFailed:
		out.StatusHint = billing.PaymentFailed
		out.FailureCode = "async_payment_failed"
		out.FailureMsg = "the customer's asynchronous payment did not settle"
	}

	if paid {
		out.PaidClaim = true
		out.SettlementCommand = billing.DepositCreditCommand(out.DepositID)
	}
	return out, nil
}

func classifyPaymentIntent(ev stripe.Event) (billing.EventClassification, error) {
	var pi eventPaymentIntent
	if err := json.Unmarshal(ev.Data.Raw, &pi); err != nil {
		return billing.EventClassification{}, errors.New("stripegw: cannot decode payment intent from event " + ev.ID)
	}
	out := billing.EventClassification{
		Actionable: true,
		Kind:       billing.EventKindPayment,
		DepositID:  pi.Metadata["tokamak_deposit_id"],
		SubjectID:  pi.Metadata["tokamak_billing_subject_id"],
		// Inherited from `payment_intent_data.metadata` at session creation, which
		// is why that map is written in BOTH places: a payment-intent event is
		// exactly the case that has no session id of ours to resolve through, so it
		// is the case that needs the binding most.
		Binding:         pi.Metadata[billing.BindingMetadataKey],
		PaymentIntentID: pi.ID,
		ChargeID:        expandableID(pi.LatestCharge),
	}
	switch string(ev.Type) {
	case EventPaymentIntentSucceeded:
		out.StatusHint = billing.PaymentSucceeded
		out.PaidClaim = true
		out.SettlementCommand = billing.DepositCreditCommand(out.DepositID)
	case EventPaymentIntentFailed:
		out.StatusHint = billing.PaymentFailed
		if pi.LastPaymentErr != nil {
			out.FailureCode, out.FailureMsg = pi.LastPaymentErr.Code, pi.LastPaymentErr.Message
		} else {
			out.FailureCode = "payment_failed"
		}
	case EventPaymentIntentCanceled:
		out.StatusHint = billing.PaymentCancelled
		out.FailureCode = "canceled"
		out.FailureMsg = pi.CancellationReason
	case EventPaymentIntentProcessing:
		out.StatusHint = billing.PaymentProcessing
	case EventPaymentIntentAction:
		out.StatusHint = billing.PaymentRequiresAction
	}
	return out, nil
}

// expandableID resolves a Stripe expandable reference to its id.
//
// Stripe renders these as either a bare JSON string (`"cus_123"`) or a whole
// object (`{"id":"cus_123",...}`) depending on the expand parameters of the
// request that produced the payload — and a WEBHOOK payload's expansion is
// configured in the dashboard, not by us. So both shapes have to be handled;
// assuming either one is how a field silently becomes empty in production.
func expandableID(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.ID
	}
	return ""
}
