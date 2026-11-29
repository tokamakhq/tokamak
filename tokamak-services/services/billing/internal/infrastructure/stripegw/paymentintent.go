package stripegw

import (
	"context"
	"errors"
	"strings"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// PaymentIntents (plan P2): the in-page card form and the auto top-up job both
// anchor a deposit on an intent this service creates directly, instead of on a
// hosted Checkout session.
//
// Everything B3 established about the session create applies unchanged: a
// deposit-derived idempotency key, a body persisted before the call and replayed
// verbatim, metadata as a cross-check and the HMAC binding as the one metadata
// value a foreign caller cannot produce. What is NEW is that a create may be a
// CHARGE — `confirm=true` against a saved card — and a charge can be DECLINED.
// A decline is reported as a RESULT, not an error: the intent exists at the
// provider (Stripe returns it inside the card error), the deposit records it as
// its anchor and goes FAILED with the provider's own code, and the auto top-up
// job counts it towards the policy's failure limit.

// paymentIntentDescription is the statement descriptor line. Part of the request
// BODY, so a constant for the reason checkoutDescription is.
const paymentIntentDescription = "Tokamak API credit"

// CreatePaymentIntent creates the intent an Elements or auto top-up deposit is
// anchored on.
func (g *Gateway) CreatePaymentIntent(ctx context.Context, in billing.CreatePaymentIntentInput) (billing.PaymentIntent, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.PaymentIntent{}, errors.New("stripegw: refusing to create a payment intent without an idempotency key")
	}
	if in.GrossMinor <= 0 {
		return billing.PaymentIntent{}, errors.New("stripegw: payment intent amount must be positive")
	}
	currency := strings.ToLower(strings.TrimSpace(in.Currency))
	if currency == "" {
		return billing.PaymentIntent{}, errors.New("stripegw: payment intent currency is required")
	}
	if strings.TrimSpace(in.CustomerID) == "" {
		// A saved card is attached to a customer and a card entered in-page is
		// saved onto one; an intent with no customer could do neither.
		return billing.PaymentIntent{}, errors.New("stripegw: a payment intent needs the wallet's customer")
	}
	if in.OffSession && in.PaymentMethodID == "" {
		return billing.PaymentIntent{}, errors.New("stripegw: an off-session charge needs a saved payment method")
	}

	// The same metadata the session writes onto its intent, so every downstream
	// reader — the payment-intent webhook classifier, the dispute path through the
	// charge — sees one shape regardless of how the deposit was created.
	meta := map[string]string{
		"tokamak_deposit_id":         in.DepositID,
		"tokamak_billing_subject_id": in.SubjectID,
		"tokamak_principal_minor":    itoa(in.PrincipalMinor),
		"tokamak_fee_minor":          itoa(in.FeeMinor),
	}
	if in.Binding != "" {
		meta[billing.BindingMetadataKey] = in.Binding
	}
	description := in.Description
	if description == "" {
		description = paymentIntentDescription
	}
	params := &stripe.PaymentIntentCreateParams{
		Amount:      stripe.Int64(in.GrossMinor),
		Currency:    stripe.String(currency),
		Customer:    stripe.String(in.CustomerID),
		Description: stripe.String(description),
		Metadata:    meta,
		// `card` only, for the reason the session gives: an asynchronous method
		// changes what a nonterminal deposit means.
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
	}
	if in.SaveForFutureUse {
		params.SetupFutureUsage = stripe.String("off_session")
	}
	if in.PaymentMethodID != "" {
		params.PaymentMethod = stripe.String(in.PaymentMethodID)
		// A saved card is charged in the create call. A card the browser has not
		// yet collected cannot be, so `confirm` travels with the payment method.
		params.Confirm = stripe.Bool(true)
	}
	if in.OffSession {
		params.OffSession = stripe.Bool(true)
	}
	params.SetIdempotencyKey(in.IdempotencyKey)

	pi, err := g.client.V1PaymentIntents.Create(ctx, params)
	if err != nil {
		// A DECLINE on a confirmed create. Stripe answers 402 `card_error` and puts
		// the intent it created inside the error; the intent is real and is the
		// deposit's anchor, so it is returned as a result the caller records.
		var serr *stripe.Error
		if errors.As(err, &serr) && serr.Type == stripe.ErrorTypeCard && serr.PaymentIntent != nil && serr.PaymentIntent.ID != "" {
			out := paymentIntentToDomain(serr.PaymentIntent, g.Livemode())
			out.Declined = true
			out.FailureCode = string(serr.Code)
			if serr.DeclineCode != "" && serr.Code == stripe.ErrorCodeCardDeclined {
				// `card_declined` is the class; the decline code is the reason the
				// issuer gave, and it is what a customer can act on.
				out.FailureCode = string(serr.DeclineCode)
			}
			out.FailureMessage = serr.Msg
			return out, nil
		}
		return billing.PaymentIntent{}, providerError("create payment intent", err)
	}
	if pi == nil || pi.ID == "" {
		return billing.PaymentIntent{}, errors.New("stripegw: payment intent create returned no id")
	}
	return paymentIntentToDomain(pi, g.Livemode()), nil
}

// ReadPaymentIntent is the authoritative read of an intent-anchored deposit.
//
// It expands the latest charge and its balance transaction in one call, for the
// reason ReadPayment does — and the charge is ALSO where the receipt facts live:
// `receipt_url` and `payment_method_details.card` are on the charge, not the
// intent.
func (g *Gateway) ReadPaymentIntent(ctx context.Context, intentID string) (billing.ProviderPaymentFacts, error) {
	if strings.TrimSpace(intentID) == "" {
		return billing.ProviderPaymentFacts{}, errors.New("stripegw: a payment intent id is required")
	}
	pi, err := g.client.V1PaymentIntents.Retrieve(ctx, intentID, &stripe.PaymentIntentRetrieveParams{
		Expand: []*string{
			stripe.String("latest_charge"),
			stripe.String("latest_charge.balance_transaction"),
		},
	})
	if err != nil {
		return billing.ProviderPaymentFacts{}, providerError("retrieve payment intent", err)
	}
	facts := factsFromPaymentIntent(pi)
	facts.Source = "reconcile:payment_intent.retrieve"
	return facts, nil
}

// CancelPaymentIntent abandons an intent the customer never confirmed.
//
// It is the Elements analogue of a session expiring: without it an abandoned
// in-page purchase sits `requires_payment_method` at the provider forever and the
// sweep visits it forever. The provider's own word after the cancel is what the
// deposit records — never a local guess.
func (g *Gateway) CancelPaymentIntent(ctx context.Context, intentID string) (billing.ProviderPaymentFacts, error) {
	if strings.TrimSpace(intentID) == "" {
		return billing.ProviderPaymentFacts{}, errors.New("stripegw: a payment intent id is required")
	}
	pi, err := g.client.V1PaymentIntents.Cancel(ctx, intentID, &stripe.PaymentIntentCancelParams{
		CancellationReason: stripe.String("abandoned"),
	})
	if err != nil {
		return billing.ProviderPaymentFacts{}, providerError("cancel payment intent", err)
	}
	facts := factsFromPaymentIntent(pi)
	facts.Source = "reconcile:payment_intent.cancel"
	return facts, nil
}

// ConfirmPaymentIntent is MP-15's second verb. Stripe confirms in the create
// call, so there is nothing to send: the intent is RE-READ and its current state
// returned, which is what a caller that persisted a confirm request and crashed
// before recording the answer needs.
func (g *Gateway) ConfirmPaymentIntent(ctx context.Context, in billing.ConfirmPaymentIntentInput) (billing.PaymentIntent, error) {
	if strings.TrimSpace(in.PaymentIntentID) == "" {
		return billing.PaymentIntent{}, errors.New("stripegw: a payment intent id is required")
	}
	pi, err := g.client.V1PaymentIntents.Retrieve(ctx, in.PaymentIntentID, &stripe.PaymentIntentRetrieveParams{})
	if err != nil {
		return billing.PaymentIntent{}, providerError("retrieve payment intent", err)
	}
	return paymentIntentToDomain(pi, g.Livemode()), nil
}

// PaymentIntentStatusToState maps Stripe's intent status onto the domain's
// mapped state (MP-7).
//
// `requires_confirmation` is folded into `requires_action`: both mean the
// browser has something to finish. After a decline the intent returns to
// `requires_payment_method`; the FAILED the webhook recorded outranks it, so the
// sweep's hint is refused as a regression, which is correct. An unrecognised
// status maps to PROCESSING for the reason SessionStatusToPayment gives.
func PaymentIntentStatusToState(status string) billing.PaymentIntentState {
	switch stripe.PaymentIntentStatus(strings.ToLower(strings.TrimSpace(status))) {
	case stripe.PaymentIntentStatusSucceeded:
		return billing.PaymentIntentSucceeded
	case stripe.PaymentIntentStatusCanceled:
		return billing.PaymentIntentCanceled
	case stripe.PaymentIntentStatusRequiresAction, stripe.PaymentIntentStatusRequiresConfirmation:
		return billing.PaymentIntentRequiresAction
	case stripe.PaymentIntentStatusRequiresPaymentMethod:
		return billing.PaymentIntentRequiresPaymentMethod
	case stripe.PaymentIntentStatusProcessing, stripe.PaymentIntentStatusRequiresCapture:
		return billing.PaymentIntentProcessing
	}
	return billing.PaymentIntentProcessing
}

// PaymentIntentStatusToPayment maps the provider's intent status onto the
// deposit's payment status, through the mapped state.
func PaymentIntentStatusToPayment(status string) billing.PaymentStatus {
	return PaymentIntentStatusToState(status).PaymentStatus()
}

func paymentIntentToDomain(pi *stripe.PaymentIntent, livemode bool) billing.PaymentIntent {
	out := billing.PaymentIntent{
		Provider:     billing.ProviderStripe,
		ID:           pi.ID,
		ClientSecret: pi.ClientSecret,
		Status:       string(pi.Status),
		State:        PaymentIntentStatusToState(string(pi.Status)),
		Livemode:     pi.Livemode,
		AmountMinor:  pi.Amount,
		Currency:     strings.ToUpper(string(pi.Currency)),
	}
	if pi.Customer != nil {
		out.CustomerID = pi.Customer.ID
	}
	if pi.PaymentMethod != nil {
		out.PaymentMethodID = pi.PaymentMethod.ID
	}
	if pi.LatestCharge != nil {
		out.LatestChargeID = pi.LatestCharge.ID
	}
	_ = livemode
	return out
}

// factsFromPaymentIntent extracts the facts the settlement command compares.
//
// `Paid` is `status == succeeded`, and the AMOUNT compared is `amount_received`
// once paid — the authoritative settled figure — and `amount` before, so a
// pre-payment read still reports what the intent will charge.
func factsFromPaymentIntent(pi *stripe.PaymentIntent) billing.ProviderPaymentFacts {
	if pi == nil {
		return billing.ProviderPaymentFacts{}
	}
	paid := pi.Status == stripe.PaymentIntentStatusSucceeded
	f := billing.ProviderPaymentFacts{
		Provider:         billing.ProviderStripe,
		Paid:             paid,
		Status:           PaymentIntentStatusToPayment(string(pi.Status)),
		DepositID:        pi.Metadata["tokamak_deposit_id"],
		SubjectID:        pi.Metadata["tokamak_billing_subject_id"],
		Binding:          pi.Metadata[billing.BindingMetadataKey],
		AmountTotalMinor: pi.Amount,
		Currency:         strings.ToUpper(string(pi.Currency)),
		Livemode:         pi.Livemode,
		PaymentIntentID:  pi.ID,
	}
	if paid && pi.AmountReceived != 0 {
		f.AmountTotalMinor = pi.AmountReceived
	}
	if pi.Customer != nil {
		f.CustomerID = pi.Customer.ID
	}
	if ch := pi.LatestCharge; ch != nil {
		f.ChargeID = ch.ID
		f.AmountRefundedMinor = ch.AmountRefunded
		f.Disputed = ch.Disputed
		if bt := ch.BalanceTransaction; bt != nil {
			f.BalanceTransactionID = bt.ID
		}
		applyChargeReceiptFacts(&f, ch)
	}
	return f
}

// applyChargeReceiptFacts copies the receipt and card facts off an EXPANDED
// charge. Guarded on `Created` like refundResultOf's charge check: an unexpanded
// charge is an id-only stub whose every other field is the zero value, and
// Created is the one field a real charge can never have at zero. The first cut
// wrote `Created == 0 && ReceiptURL == ""`, which Go's precedence made "a stub
// unless it happens to carry a receipt URL" — and a stub with that one field set
// then had its card facts read from a nil PaymentMethodDetails, silently as
// empty strings.
func applyChargeReceiptFacts(f *billing.ProviderPaymentFacts, ch *stripe.Charge) {
	if ch == nil || ch.Created == 0 {
		return
	}
	f.ReceiptURL = ch.ReceiptURL
	if ch.PaymentMethodDetails != nil && ch.PaymentMethodDetails.Card != nil {
		f.CardBrand = string(ch.PaymentMethodDetails.Card.Brand)
		f.CardLast4 = ch.PaymentMethodDetails.Card.Last4
	}
}
