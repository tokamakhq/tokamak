package airwallexgw

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"tokamak/billing/internal/domain/billing"
	"tokamak/contract/billingcontract"
)

// Customers and payment intents (plan §5.2, §5.5, §5.8).

// checkoutDescriptor is the statement descriptor (≤ 32 characters [doc]). A
// constant because it is part of the request BODY under a body-bound key.
const checkoutDescriptor = "Tokamak API credit"

// ── customers ───────────────────────────────────────────────────────────────

type customerObject struct {
	ID                 string            `json:"id"`
	MerchantCustomerID string            `json:"merchant_customer_id"`
	Email              string            `json:"email"`
	ClientSecret       string            `json:"client_secret"`
	Metadata           map[string]string `json:"metadata"`
}

// CreateCustomer: `POST /api/v1/pa/customers/create` with `request_id` derived
// from the persisted key, `merchant_customer_id` = the wallet id, and metadata
// for humans plus the binding tag the lookup adopts by (plan §5.5).
func (g *Gateway) CreateCustomer(ctx context.Context, in billing.CreateCustomerInput) (string, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return "", errors.New("airwallexgw: refusing to create a customer without an idempotency key")
	}
	if strings.TrimSpace(in.WalletID) == "" {
		return "", errors.New("airwallexgw: a customer needs its wallet id (merchant_customer_id)")
	}
	body := map[string]any{
		"request_id":           DerivedRequestID(in.IdempotencyKey),
		"merchant_customer_id": in.WalletID,
		"metadata": map[string]string{
			metaWalletID:  in.WalletID,
			metaSubjectID: in.SubjectID,
			metaLivemode:  strconv.FormatBool(g.Livemode()),
		},
	}
	if email := strings.TrimSpace(in.Email); email != "" {
		body["email"] = email
	}
	var out customerObject
	if err := g.call(ctx, "create customer", http.MethodPost, "/api/v1/pa/customers/create", body, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("airwallexgw: customer create returned no id")
	}
	return out.ID, nil
}

type customerList struct {
	Items   []customerObject `json:"items"`
	HasMore bool             `json:"has_more"`
}

// LookupCustomer is the §5.5 recovery read: `GET
// /api/v1/pa/customers?merchant_customer_id=<wallet id>` [doc], adopting a
// customer whose metadata carries our wallet tag. Found-and-untagged is "not
// ours": a merchant id collision at the provider is not a binding.
func (g *Gateway) LookupCustomer(ctx context.Context, walletID string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, providerReadTimeout)
	defer cancel()
	// Paged to completion, with a cap: "not found" is only authoritative when the
	// whole list was seen, and a list that cannot be finished is an error rather
	// than a miss (a miss would license another create).
	var matches []string
	for page := 0; ; page++ {
		var out customerList
		if err := g.call(ctx, "list customers", http.MethodGet,
			"/api/v1/pa/customers?merchant_customer_id="+queryEscape(walletID)+"&page_size=100&page_num="+itoa(page), nil, &out); err != nil {
			return "", false, err
		}
		for _, c := range out.Items {
			if c.MerchantCustomerID == walletID && c.Metadata[metaWalletID] == walletID {
				matches = append(matches, c.ID)
			}
		}
		if !out.HasMore {
			break
		}
		if page > 20 {
			return "", false, &billing.ProtocolError{
				Code: billing.CodeProviderUnavailable, Status: http.StatusServiceUnavailable,
				Message: "airwallexgw: the customer list for wallet " + walletID + " did not finish paging",
				Rule:    "MP-10", Retryable: true,
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", false, nil
	case 1:
		return matches[0], true, nil
	}
	// Two customers carrying OUR tag for one wallet is the duplicate the binding
	// exists to prevent; adopting either would hide it. Refused for an operator.
	return "", false, &billing.ProtocolError{
		Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
		Message: "airwallexgw: " + itoa(len(matches)) + " customers carry wallet " + walletID + "'s binding tag; refusing to adopt one",
		Rule:    "MP-10", Alert: billingcontract.AlertPage, Terminal: true,
	}
}

// customerClientSecret mints a fresh 60-minute customer secret [doc], which is
// what the drop-in needs for a consent.
func (g *Gateway) customerClientSecret(ctx context.Context, customerID string) (string, error) {
	var out struct {
		ClientSecret string `json:"client_secret"`
	}
	if err := g.call(ctx, "generate customer client secret", http.MethodGet,
		"/api/v1/pa/customers/"+urlEscape(customerID)+"/generate_client_secret", nil, &out); err != nil {
		return "", err
	}
	return out.ClientSecret, nil
}

// ── payment intents ─────────────────────────────────────────────────────────

// intentObject is the narrow projection of a PaymentIntent: the fields a money
// decision rests on, decoded with json.Number.
type intentObject struct {
	ID                   string            `json:"id"`
	RequestID            string            `json:"request_id"`
	Amount               json.Number       `json:"amount"`
	CapturedAmount       json.Number       `json:"captured_amount"`
	Currency             string            `json:"currency"`
	MerchantOrderID      string            `json:"merchant_order_id"`
	Status               string            `json:"status"`
	CustomerID           string            `json:"customer_id"`
	ClientSecret         string            `json:"client_secret"`
	Metadata             map[string]string `json:"metadata"`
	LatestPaymentAttempt *attemptObject    `json:"latest_payment_attempt"`
	NextAction           json.RawMessage   `json:"next_action"`
	CancelledAt          string            `json:"cancelled_at"`
	CancellationReason   string            `json:"cancellation_reason"`
	CreatedAt            string            `json:"created_at"`
	UpdatedAt            string            `json:"updated_at"`
	LastError            *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"last_error"`
}

// attemptObject is a PaymentAttempt [doc].
type attemptObject struct {
	ID                      string      `json:"id"`
	PaymentIntentID         string      `json:"payment_intent_id"`
	Status                  string      `json:"status"`
	Amount                  json.Number `json:"amount"`
	CapturedAmount          json.Number `json:"captured_amount"`
	RefundedAmount          json.Number `json:"refunded_amount"`
	Currency                string      `json:"currency"`
	SettleVia               string      `json:"settle_via"`
	AuthorizationCode       string      `json:"authorization_code"`
	AcquirerReferenceNumber string      `json:"acquirer_reference_number"`
	FailureCode             string      `json:"failure_code"`
	FailureReason           string      `json:"failure_reason"`
	CreatedAt               string      `json:"created_at"`
	PaymentMethod           *struct {
		Type string `json:"type"`
		Card *struct {
			Brand string `json:"brand"`
			Last4 string `json:"last4"`
		} `json:"card"`
	} `json:"payment_method"`
}

// IntentStatusToState maps Airwallex's intent status onto the domain state
// (MP-7). Only SUCCEEDED and CANCELLED are terminal [doc]; REQUIRES_CAPTURE,
// PENDING and PENDING_REVIEW are in flight; an unrecognised status is in flight
// too, for the reason every adapter gives.
func IntentStatusToState(status string) billing.PaymentIntentState {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SUCCEEDED":
		return billing.PaymentIntentSucceeded
	case "CANCELLED", "CANCELED":
		return billing.PaymentIntentCanceled
	case "REQUIRES_CUSTOMER_ACTION":
		return billing.PaymentIntentRequiresAction
	case "REQUIRES_PAYMENT_METHOD":
		return billing.PaymentIntentRequiresPaymentMethod
	case "REQUIRES_CAPTURE", "PENDING", "PENDING_REVIEW":
		return billing.PaymentIntentProcessing
	}
	return billing.PaymentIntentProcessing
}

// intentMetadata is the metadata every intent carries (plan §5.2).
func (g *Gateway) intentMetadata(depositID, subjectID, binding string, principalMinor, feeMinor int64) map[string]string {
	meta := map[string]string{
		metaDepositID:      depositID,
		metaSubjectID:      subjectID,
		metaLivemode:       strconv.FormatBool(g.Livemode()),
		metaPrincipalMinor: strconv.FormatInt(principalMinor, 10),
		metaFeeMinor:       strconv.FormatInt(feeMinor, 10),
	}
	if binding != "" {
		meta[billing.BindingMetadataKey] = binding
	}
	return meta
}

// CreateHostedPayment: `POST /api/v1/pa/payment_intents/create`. There is no
// session object; the browser launches the hosted page from the intent id and
// client secret, and the deposit anchors on the intent (plan §5.2).
func (g *Gateway) CreateHostedPayment(ctx context.Context, in billing.CreateCheckoutInput) (billing.HostedPayment, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.HostedPayment{}, errors.New("airwallexgw: refusing to create a payment without an idempotency key")
	}
	if in.GrossMinor <= 0 {
		return billing.HostedPayment{}, errors.New("airwallexgw: payment amount must be positive")
	}
	if strings.TrimSpace(in.CustomerID) == "" {
		return billing.HostedPayment{}, errors.New("airwallexgw: a payment intent needs the wallet's customer")
	}
	amount, err := g.decimalOf(in.GrossMinor, in.Currency)
	if err != nil {
		return billing.HostedPayment{}, err
	}
	body := map[string]any{
		"request_id":        DerivedRequestID(in.IdempotencyKey),
		"amount":            json.Number(amount),
		"currency":          strings.ToUpper(in.Currency),
		"merchant_order_id": in.DepositID,
		"customer_id":       in.CustomerID,
		"descriptor":        checkoutDescriptor,
		"return_url":        in.SuccessURL,
		"metadata":          g.intentMetadata(in.DepositID, in.SubjectID, in.Binding, in.PrincipalMinor, in.FeeMinor),
	}
	var out intentObject
	if err := g.call(ctx, "create payment intent", http.MethodPost, "/api/v1/pa/payment_intents/create", body, &out); err != nil {
		return billing.HostedPayment{}, err
	}
	if out.ID == "" {
		return billing.HostedPayment{}, errors.New("airwallexgw: payment intent create returned no id")
	}
	total, err := g.minorOf("amount", out.Amount, out.Currency)
	if err != nil {
		return billing.HostedPayment{}, err
	}
	state := IntentStatusToState(out.Status)
	return billing.HostedPayment{
		Provider:        billing.ProviderAirwallex,
		PaymentIntentID: out.ID,
		Launch:          billing.HostedLaunch{IntentID: out.ID, ClientSecret: out.ClientSecret},
		Status:          out.Status,
		State:           state.PaymentStatus(),
		Livemode:        g.Livemode(),
		AmountTotal:     total,
		Currency:        strings.ToUpper(out.Currency),
	}, nil
}

// ReadPayment is NOT supported: there are no sessions
// (`Capabilities().HostedSessions == false`), and ReadPaymentIntent is the
// authoritative read for every Airwallex deposit.
func (g *Gateway) ReadPayment(_ context.Context, sessionID string) (billing.ProviderPaymentFacts, error) {
	return billing.ProviderPaymentFacts{}, &billing.ProtocolError{
		Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
		Message: "airwallex has no hosted session object; " + sessionID + " cannot be read as one",
		Rule:    "MP-13", Terminal: true,
	}
}

// ReadPaymentIntent is the authoritative read (plan §5.2): `Paid` iff SUCCEEDED
// with `captured_amount == amount`, the attempt's refunded amount and card, and
// `Disputed` from a COMPLETE dispute listing — or a refusal if the listing cannot
// be completed.
func (g *Gateway) ReadPaymentIntent(ctx context.Context, intentID string) (billing.ProviderPaymentFacts, error) {
	if strings.TrimSpace(intentID) == "" {
		return billing.ProviderPaymentFacts{}, errors.New("airwallexgw: a payment intent id is required")
	}
	var pi intentObject
	if err := g.call(ctx, "retrieve payment intent", http.MethodGet, "/api/v1/pa/payment_intents/"+urlEscape(intentID), nil, &pi); err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	facts, err := g.factsFromIntent(ctx, pi, true)
	if err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	facts.Source = "reconcile:payment_intent.retrieve"
	return facts, nil
}

// CancelPaymentIntent: `POST /api/v1/pa/payment_intents/{id}/cancel`, the
// abandonment path for an intent nobody paid (plan §5.2).
func (g *Gateway) CancelPaymentIntent(ctx context.Context, intentID string) (billing.ProviderPaymentFacts, error) {
	if strings.TrimSpace(intentID) == "" {
		return billing.ProviderPaymentFacts{}, errors.New("airwallexgw: a payment intent id is required")
	}
	var pi intentObject
	if err := g.call(ctx, "cancel payment intent", http.MethodPost, "/api/v1/pa/payment_intents/"+urlEscape(intentID)+"/cancel",
		map[string]any{"request_id": DerivedRequestID("cancel:" + intentID), "cancellation_reason": "abandoned"}, &pi); err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	facts, err := g.factsFromIntent(ctx, pi, false)
	if err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	facts.Source = "reconcile:payment_intent.cancel"
	return facts, nil
}

// factsFromIntent projects an intent onto the settlement facts. `withDisputes`
// says whether to run the complete dispute listing (an authoritative read does;
// a cancel's answer is never credited and does not).
func (g *Gateway) factsFromIntent(ctx context.Context, pi intentObject, withDisputes bool) (billing.ProviderPaymentFacts, error) {
	state := IntentStatusToState(pi.Status)
	amount, err := g.minorOf("amount", pi.Amount, pi.Currency)
	if err != nil {
		return billing.ProviderPaymentFacts{}, err
	}
	captured := int64(0)
	if strings.TrimSpace(pi.CapturedAmount.String()) != "" {
		if captured, err = g.minorOf("captured_amount", pi.CapturedAmount, pi.Currency); err != nil {
			return billing.ProviderPaymentFacts{}, err
		}
	}
	paid := state == billing.PaymentIntentSucceeded && captured == amount && amount > 0
	f := billing.ProviderPaymentFacts{
		Provider:         billing.ProviderAirwallex,
		Paid:             paid,
		Status:           state.PaymentStatus(),
		DepositID:        pi.Metadata[metaDepositID],
		SubjectID:        pi.Metadata[metaSubjectID],
		Binding:          pi.Metadata[billing.BindingMetadataKey],
		AmountTotalMinor: amount,
		Currency:         strings.ToUpper(pi.Currency),
		Livemode:         g.Livemode(),
		PaymentIntentID:  pi.ID,
		CustomerID:       pi.CustomerID,
	}
	if paid {
		f.AmountTotalMinor = captured
	}
	at := pi.LatestPaymentAttempt
	if at != nil && at.ID != "" && at.PaymentIntentID == "" {
		// The embedded attempt names no parent, so its provenance is not on the
		// page: the attempt is READ and its own `payment_intent_id` decides.
		// Provenance is never optional — the attempt becomes the charge handle
		// refunds and disputes are keyed by.
		full, rerr := g.readAttempt(ctx, at.ID)
		if rerr != nil {
			return billing.ProviderPaymentFacts{}, rerr
		}
		if full.PaymentIntentID == "" {
			return billing.ProviderPaymentFacts{}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "payment intent " + pi.ID + " reports latest attempt " + at.ID + ", which names no payment intent",
				Rule:    "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		at = &full
	}
	if at != nil && at.ID != "" && at.PaymentIntentID != pi.ID {
		return billing.ProviderPaymentFacts{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "payment intent " + pi.ID + " reports latest attempt " + at.ID + ", which belongs to intent " + at.PaymentIntentID,
			Rule:    "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if paid && (at == nil || at.ID == "") {
		// A paid intent with no attempt has no charge handle to refund or dispute
		// against and no way to complete the dispute listing: not an authoritative
		// "paid", a refusal.
		return billing.ProviderPaymentFacts{}, &billing.ProtocolError{
			Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
			Message: "payment intent " + pi.ID + " is SUCCEEDED but names no payment attempt; refusing to treat it as paid",
			Rule:    "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
		}
	}
	if at != nil && at.ID != "" {
		f.ChargeID = at.ID
		if strings.TrimSpace(at.RefundedAmount.String()) != "" {
			refunded, rerr := g.minorOf("latest_payment_attempt.refunded_amount", at.RefundedAmount, pi.Currency)
			if rerr != nil {
				return billing.ProviderPaymentFacts{}, rerr
			}
			f.AmountRefundedMinor = refunded
		}
		if at.PaymentMethod != nil && at.PaymentMethod.Card != nil {
			f.CardBrand = strings.ToLower(at.PaymentMethod.Card.Brand)
			f.CardLast4 = at.PaymentMethod.Card.Last4
		}
		// BalanceTransactionID stays EMPTY until Q5 confirms
		// `acquirer_reference_number` is the reconciliation handle finance wants.
		if withDisputes && paid {
			listing, derr := g.listDisputesForIntent(ctx, pi.ID, at.ID)
			if derr != nil {
				return billing.ProviderPaymentFacts{}, derr
			}
			f.Disputed = len(listing.Disputes) > 0
		}
	}
	return f, nil
}

// CreatePaymentIntent is CREATE ONLY (MP-15): the intent comes back unconfirmed
// whether or not a saved card was named; the service stamps its id, persists
// the confirm request and calls ConfirmPaymentIntent. Without a saved card the
// create alone returns the client secret for the drop-in.
func (g *Gateway) CreatePaymentIntent(ctx context.Context, in billing.CreatePaymentIntentInput) (billing.PaymentIntent, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: refusing to create a payment intent without an idempotency key")
	}
	if in.GrossMinor <= 0 {
		return billing.PaymentIntent{}, errors.New("airwallexgw: payment intent amount must be positive")
	}
	if strings.TrimSpace(in.CustomerID) == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: a payment intent needs the wallet's customer")
	}
	if in.SaveForFutureUse {
		// Plan §5.8 / §10 Q4: refused until the consent-on-confirm shape is confirmed.
		return billing.PaymentIntent{}, &billing.ProtocolError{
			Code: billing.CodeInvalidRequest, Status: http.StatusBadRequest,
			Message: "saving a card during an Airwallex payment is not supported; save it through the setup flow",
			Rule:    "MP-13",
		}
	}
	if in.OffSession && in.PaymentMethodID == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: an off-session charge needs a saved payment consent")
	}
	amount, err := g.decimalOf(in.GrossMinor, in.Currency)
	if err != nil {
		return billing.PaymentIntent{}, err
	}
	body := map[string]any{
		"request_id":        DerivedRequestID(in.IdempotencyKey),
		"amount":            json.Number(amount),
		"currency":          strings.ToUpper(in.Currency),
		"merchant_order_id": in.DepositID,
		"customer_id":       in.CustomerID,
		"descriptor":        checkoutDescriptor,
		"metadata":          g.intentMetadata(in.DepositID, in.SubjectID, in.Binding, in.PrincipalMinor, in.FeeMinor),
	}
	var out intentObject
	if err := g.call(ctx, "create payment intent", http.MethodPost, "/api/v1/pa/payment_intents/create", body, &out); err != nil {
		return billing.PaymentIntent{}, err
	}
	if out.ID == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: payment intent create returned no id")
	}
	return g.intentToDomain(out, in.PaymentMethodID)
}

// ConfirmPaymentIntent: `POST …/payment_intents/{id}/confirm` with a derived
// `request_id`, the consent, and `triggered_by` = merchant (off-session, the
// job) or customer (present). A REQUIRES_CUSTOMER_ACTION answer to a
// MERCHANT-triggered confirm is a DECLINE (`authentication_required`), exactly
// as Stripe's off-session path is treated; a declined confirm is a RESULT, never
// an error (plan §5.8).
func (g *Gateway) ConfirmPaymentIntent(ctx context.Context, in billing.ConfirmPaymentIntentInput) (billing.PaymentIntent, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: refusing to confirm without an idempotency key")
	}
	if strings.TrimSpace(in.PaymentIntentID) == "" || strings.TrimSpace(in.PaymentMethodID) == "" {
		return billing.PaymentIntent{}, errors.New("airwallexgw: a confirm needs the intent and the consent")
	}
	triggered := "customer"
	if in.OffSession {
		triggered = "merchant"
	}
	body := map[string]any{
		"request_id":         DerivedRequestID(in.IdempotencyKey),
		"payment_consent_id": in.PaymentMethodID,
		"payment_method_options": map[string]any{
			"card": map[string]any{"triggered_by": triggered},
		},
	}
	var out intentObject
	err := g.call(ctx, "confirm payment intent", http.MethodPost,
		"/api/v1/pa/payment_intents/"+urlEscape(in.PaymentIntentID)+"/confirm", body, &out)
	if err != nil {
		pe := billing.AsProtocolError(err)
		if pe == nil || !pe.Terminal {
			return billing.PaymentIntent{}, err
		}
		// A 4xx on the confirm is NOT taken as a decline on its own: a malformed
		// request, a lost permission, a missing intent or an idempotency conflict
		// all answer 4xx too, and one of them can follow a confirm that already
		// charged. The intent is RE-READ (MP-16) and its own state decides:
		// SUCCEEDED is the charge; REQUIRES_PAYMENT_METHOD is the decline ONLY when
		// this refusal itself carries a decline code — the intent's `last_error`
		// may belong to an earlier attempt and is not consulted; anything else
		// propagates the refusal so the deposit stays payable for the sweep or an
		// operator.
		var pi intentObject
		if rerr := g.call(ctx, "retrieve payment intent", http.MethodGet,
			"/api/v1/pa/payment_intents/"+urlEscape(in.PaymentIntentID), nil, &pi); rerr != nil {
			// The re-read's OWN failure is the answer: an unreachable provider is
			// ambiguous and retryable, a refused read is its own refusal. The
			// confirm's 4xx must not stand in for it — it would hide an outcome we
			// could not verify.
			return billing.PaymentIntent{}, rerr
		}
		if pi.ID != in.PaymentIntentID {
			return billing.PaymentIntent{}, &billing.ProtocolError{
				Code: billing.CodeVerificationFailed, Status: http.StatusConflict,
				Message: "a read of payment intent " + in.PaymentIntentID + " after a refused confirm returned intent " + pi.ID,
				Rule:    "B3-provenance", Alert: billingcontract.AlertPage, Terminal: true,
			}
		}
		state := IntentStatusToState(pi.Status)
		if state == billing.PaymentIntentSucceeded {
			return g.intentToDomain(pi, in.PaymentMethodID)
		}
		if code := apiErrorCode(err); state == billing.PaymentIntentRequiresPaymentMethod && isDeclineCode(code) {
			return billing.PaymentIntent{
				Provider: billing.ProviderAirwallex, ID: in.PaymentIntentID,
				State: billing.PaymentIntentFailed, Status: "DECLINED",
				Livemode: g.Livemode(), Declined: true,
				FailureCode: code, FailureMessage: pe.Message,
			}, nil
		}
		return billing.PaymentIntent{}, err
	}
	pi, err := g.intentToDomain(out, in.PaymentMethodID)
	if err != nil {
		return billing.PaymentIntent{}, err
	}
	if in.OffSession && pi.RequiresAction() {
		pi.Declined = true
		pi.FailureCode = "authentication_required"
		pi.FailureMessage = "the card requires customer authentication and no customer is present"
		pi.State = billing.PaymentIntentFailed
	}
	return pi, nil
}

func (g *Gateway) intentToDomain(pi intentObject, paymentMethodID string) (billing.PaymentIntent, error) {
	amount, err := g.minorOf("amount", pi.Amount, pi.Currency)
	if err != nil {
		return billing.PaymentIntent{}, err
	}
	out := billing.PaymentIntent{
		Provider:        billing.ProviderAirwallex,
		ID:              pi.ID,
		ClientSecret:    pi.ClientSecret,
		Status:          pi.Status,
		State:           IntentStatusToState(pi.Status),
		Livemode:        g.Livemode(),
		AmountMinor:     amount,
		Currency:        strings.ToUpper(pi.Currency),
		CustomerID:      pi.CustomerID,
		PaymentMethodID: paymentMethodID,
	}
	if pi.LatestPaymentAttempt != nil {
		out.LatestChargeID = pi.LatestPaymentAttempt.ID
	}
	if pi.LastError != nil && out.State == billing.PaymentIntentRequiresPaymentMethod && paymentMethodID != "" {
		// A saved-card confirm the provider declined leaves the intent payable and
		// records the failure on it.
		out.Declined = true
		out.State = billing.PaymentIntentFailed
		out.FailureCode = firstNonEmpty(pi.LastError.Code, "payment_failed")
		out.FailureMessage = pi.LastError.Message
	}
	return out, nil
}

// urlEscape escapes a value interpolated into a PATH SEGMENT (an object id
// between slashes): the standard library's segment escaper.
func urlEscape(s string) string {
	return url.PathEscape(s)
}

// queryEscape escapes a value placed after `?` or `&`: the query escaper, which
// unlike the segment escaper also escapes `&`, `=` and `+`, so a value can
// never inject or override an adjacent parameter.
func queryEscape(s string) string {
	return url.QueryEscape(s)
}

// isDeclineCode is the documented Airwallex decline vocabulary on a confirm: the
// codes that mean the CARD was refused, as opposed to the request.
func isDeclineCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "card_declined", "insufficient_funds", "expired_card", "incorrect_cvc", "do_not_honor",
		"authentication_required", "issuer_declined", "fraud_detected", "risk_declined", "payment_blocked":
		return true
	}
	return false
}
