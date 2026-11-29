package airwallexgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Refunds (plan §5.6): our own (B4b) and external (B4a).

type refundObject struct {
	ID               string            `json:"id"`
	RequestID        string            `json:"request_id"`
	PaymentIntentID  string            `json:"payment_intent_id"`
	PaymentAttemptID string            `json:"payment_attempt_id"`
	Amount           json.Number       `json:"amount"`
	Currency         string            `json:"currency"`
	Status           string            `json:"status"`
	Reason           string            `json:"reason"`
	Metadata         map[string]string `json:"metadata"`
	CreatedAt        string            `json:"created_at"`
}

type refundList struct {
	Items   []refundObject `json:"items"`
	HasMore bool           `json:"has_more"`
}

// RefundStatusToState maps Airwallex's refund status onto the domain state
// (MP-7): SUCCEEDED → succeeded, FAILED → failed, RECEIVED/ACCEPTED → pending;
// anything else is the empty state, in flight.
func RefundStatusToState(status string) billing.RefundState {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SUCCEEDED", "SETTLED": // retain the original adapter's legacy spelling
		return billing.RefundSucceeded
	case "FAILED":
		return billing.RefundFailed
	case "RECEIVED", "ACCEPTED":
		return billing.RefundPending
	case "CANCELLED", "CANCELED":
		return billing.RefundCanceled
	}
	return ""
}

func (g *Gateway) refundToDomain(r refundObject) (billing.ProviderRefund, error) {
	amount, err := g.minorOf("refund.amount", r.Amount, r.Currency)
	if err != nil {
		return billing.ProviderRefund{}, err
	}
	out := billing.ProviderRefund{
		Provider:    billing.ProviderAirwallex,
		RefundID:    r.ID,
		AmountMinor: amount,
		Currency:    strings.ToUpper(r.Currency),
		Status:      r.Status,
		State:       RefundStatusToState(r.Status),
		Reason:      r.Reason,
		Metadata:    copyMap(r.Metadata),
	}
	if t, terr := parseAirwallexTime(r.CreatedAt); terr == nil {
		out.Created = t
	}
	return out, nil
}

// RefundPayment: `POST /api/v1/pa/refunds/create` against the ATTEMPT (never the
// intent, so a sibling attempt can never be refunded by mistake), with the
// amount ALWAYS explicit (omitted means "everything remaining", the same trap as
// Stripe's). A create that fails because nothing refundable remains is
// `AlreadyRefunded` ONLY after a re-read confirms `refunded_amount ==
// captured_amount` on the attempt; every other error is an error.
func (g *Gateway) RefundPayment(ctx context.Context, in billing.RefundPaymentInput) (billing.ProviderRefundResult, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.ProviderRefundResult{}, errors.New("airwallexgw: refusing to refund without an idempotency key")
	}
	if in.AmountMinor <= 0 {
		return billing.ProviderRefundResult{}, errors.New(
			"airwallexgw: a refund amount must be positive and explicit; an implicit refund would return everything remaining")
	}
	attempt := strings.TrimSpace(in.ChargeID)
	if attempt == "" {
		return billing.ProviderRefundResult{}, errors.New(
			"airwallexgw: a refund needs the payment attempt; the intent alone could refund a sibling attempt")
	}
	amount, err := g.decimalOf(in.AmountMinor, in.Currency)
	if err != nil {
		return billing.ProviderRefundResult{}, err
	}
	body := map[string]any{
		"request_id":         DerivedRequestID(in.IdempotencyKey),
		"payment_attempt_id": attempt,
		"amount":             json.Number(amount),
		"metadata": map[string]string{
			metaRefundOrderID: in.RefundOrderID,
			metaDepositID:     in.DepositID,
			metaLivemode:      boolText(g.Livemode()),
		},
	}
	if reason := strings.TrimSpace(in.Reason); reason != "" {
		body["reason"] = truncate(reason, 128)
	}
	var out refundObject
	err = g.call(ctx, "create refund", http.MethodPost, "/api/v1/pa/refunds/create", body, &out)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe != nil && pe.Terminal {
			// ALREADY REFUNDED is reported only after the attempt itself says nothing
			// remains: the provider's refusal alone is not evidence of where the
			// money went.
			at, rerr := g.readAttempt(ctx, attempt)
			if rerr != nil {
				return billing.ProviderRefundResult{}, err
			}
			captured, cerr := g.minorOf("captured_amount", at.CapturedAmount, at.Currency)
			refunded, ferr := g.minorOf("refunded_amount", at.RefundedAmount, at.Currency)
			if cerr == nil && ferr == nil && captured > 0 && refunded >= captured {
				return billing.ProviderRefundResult{
					Refund:          billing.ProviderRefund{Provider: billing.ProviderAirwallex},
					AlreadyRefunded: true,
					ChargeID:        attempt,
					IntentID:        at.PaymentIntentID,
					Livemode:        g.Livemode(),
					Source:          "refund:already_refunded",
				}, nil
			}
		}
		return billing.ProviderRefundResult{}, err
	}
	if out.ID == "" {
		return billing.ProviderRefundResult{}, errors.New("airwallexgw: refund create returned no id")
	}
	refund, err := g.refundToDomain(out)
	if err != nil {
		return billing.ProviderRefundResult{}, err
	}
	return billing.ProviderRefundResult{
		Refund:   refund,
		ChargeID: out.PaymentAttemptID,
		IntentID: out.PaymentIntentID,
		Livemode: g.Livemode(),
		Source:   "refund:create",
	}, nil
}

func (g *Gateway) readAttempt(ctx context.Context, attemptID string) (attemptObject, error) {
	var at attemptObject
	if err := g.call(ctx, "retrieve payment attempt", http.MethodGet, "/api/v1/pa/payment_attempts/"+urlEscape(attemptID), nil, &at); err != nil {
		return attemptObject{}, err
	}
	if at.ID != attemptID {
		return attemptObject{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "a read of payment attempt " + attemptID + " returned attempt " + at.ID,
			Rule:    "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	return at, nil
}

// ReadCharge(attemptID): the attempt for `captured_amount`, `refunded_amount`,
// `payment_intent_id`; then `GET /api/v1/pa/refunds?payment_attempt_id=` paged
// until `has_more` is false. `RefundsComplete` is true only then, and a paging
// failure returns an error rather than a partial list. Every refund is checked
// to name this attempt before it is admitted.
func (g *Gateway) ReadCharge(ctx context.Context, attemptID string) (billing.ProviderChargeFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, providerReadTimeout)
	defer cancel()
	if strings.TrimSpace(attemptID) == "" {
		return billing.ProviderChargeFacts{}, errors.New("airwallexgw: a payment attempt id is required")
	}
	at, err := g.readAttempt(ctx, attemptID)
	if err != nil {
		return billing.ProviderChargeFacts{}, err
	}
	captured, err := g.minorOf("captured_amount", at.CapturedAmount, at.Currency)
	if err != nil {
		return billing.ProviderChargeFacts{}, err
	}
	refunded := int64(0)
	if strings.TrimSpace(at.RefundedAmount.String()) != "" {
		if refunded, err = g.minorOf("refunded_amount", at.RefundedAmount, at.Currency); err != nil {
			return billing.ProviderChargeFacts{}, err
		}
	}
	facts := billing.ProviderChargeFacts{
		Provider:            billing.ProviderAirwallex,
		ChargeID:            at.ID,
		IntentID:            at.PaymentIntentID,
		AmountMinor:         captured,
		AmountRefundedMinor: refunded,
		Refunded:            captured > 0 && refunded >= captured,
		Currency:            strings.ToUpper(at.Currency),
		Livemode:            g.Livemode(),
		Source:              "reconcile:payment_attempt.retrieve",
	}
	// The metadata cross-check fields come from the INTENT, which is where the
	// adapter writes them.
	var pi intentObject
	if at.PaymentIntentID != "" {
		if err := g.call(ctx, "retrieve payment intent", http.MethodGet, "/api/v1/pa/payment_intents/"+urlEscape(at.PaymentIntentID), nil, &pi); err != nil {
			return billing.ProviderChargeFacts{}, err
		}
		facts.DepositID = pi.Metadata[metaDepositID]
		facts.SubjectID = pi.Metadata[metaSubjectID]
		facts.Binding = pi.Metadata[billing.BindingMetadataKey]
		facts.CustomerID = pi.CustomerID
	}
	// Every refund, paged to completion.
	var (
		refunds []billing.ProviderRefund
		page    = 0
	)
	for {
		var list refundList
		path := "/api/v1/pa/refunds?payment_attempt_id=" + queryEscape(attemptID) + "&page_size=100&page_num=" + itoa(page)
		if err := g.call(ctx, "list refunds", http.MethodGet, path, nil, &list); err != nil {
			return billing.ProviderChargeFacts{}, err
		}
		for _, r := range list.Items {
			if r.PaymentAttemptID != attemptID {
				// The provider's own list filter, VERIFIED (AGENTS.md: a refund's own
				// id is checked against the charge we resolved).
				return billing.ProviderChargeFacts{}, &billing.ProtocolError{
					Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
					Message: "the refund list for attempt " + attemptID + " returned refund " + r.ID +
						", which names attempt " + r.PaymentAttemptID,
					Rule: "B4a-provenance", Alert: billingcontract.AlertPage, Terminal: true,
				}
			}
			dr, derr := g.refundToDomain(r)
			if derr != nil {
				return billing.ProviderChargeFacts{}, derr
			}
			refunds = append(refunds, dr)
		}
		if !list.HasMore {
			break
		}
		page++
		if page > 50 {
			return billing.ProviderChargeFacts{}, &billing.ProtocolError{
				Code: billing.CodeProviderUnavailable, Status: http.StatusServiceUnavailable,
				Message: "airwallexgw: the refund list for attempt " + attemptID + " did not finish paging",
				Rule:    "B4a-refund-consistency", Retryable: true,
			}
		}
	}
	// Disputed: a COMPLETE listing (plan §5.7), or a refusal.
	listing, derr := g.listDisputesForIntent(ctx, at.PaymentIntentID, at.ID)
	if derr != nil {
		return billing.ProviderChargeFacts{}, derr
	}
	facts.Disputed = len(listing.Disputes) > 0
	facts.Refunds = refunds
	facts.RefundsComplete = true
	return facts, nil
}

// ReadRefund: `GET /api/v1/pa/refunds/{id}`; the refund carries both the intent
// and the attempt [doc], so the thin-event problem does not arise.
func (g *Gateway) ReadRefund(ctx context.Context, refundID string) (billing.ProviderRefundFacts, error) {
	if strings.TrimSpace(refundID) == "" {
		return billing.ProviderRefundFacts{}, errors.New("airwallexgw: a refund id is required")
	}
	var r refundObject
	if err := g.call(ctx, "read refund", http.MethodGet, "/api/v1/pa/refunds/"+urlEscape(refundID), nil, &r); err != nil {
		return billing.ProviderRefundFacts{}, err
	}
	refund, err := g.refundToDomain(r)
	if err != nil {
		return billing.ProviderRefundFacts{}, err
	}
	return billing.ProviderRefundFacts{
		Provider: billing.ProviderAirwallex,
		Refund:   refund,
		ChargeID: r.PaymentAttemptID,
		IntentID: r.PaymentIntentID,
		Livemode: g.Livemode(),
		Source:   "reconcile:refund.retrieve",
	}, nil
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// truncate cuts s to at most n BYTES on a rune boundary, so a multi-byte
// character is dropped whole rather than split into invalid UTF-8.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func itoa(n int) string {
	return formatUint(uint64(n)) //nolint:gosec // G115: itoa is only used on non-negative counters
}

// rfc3339 renders a time for the list filters.
func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }
