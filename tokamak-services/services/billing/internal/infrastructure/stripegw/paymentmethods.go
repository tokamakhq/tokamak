package stripegw

import (
	"context"
	"errors"
	"strings"
	"time"

	stripe "github.com/stripe/stripe-go/v84"

	"tokamak/billing/internal/domain/billing"
)

// Saved cards (plan P2): SetupIntents and the customer's payment-method list.
//
// None of these moves money. What they share with the money calls is the
// provenance rule: a card is attributed to a wallet through the customer id WE
// bound to it (`wallets.stripe_customer_id`), never through a metadata value the
// object carries about itself. The metadata written below is for a human in the
// Stripe dashboard.

// CreateSetupIntent creates the intent a browser confirms to save a card.
func (g *Gateway) CreateSetupIntent(ctx context.Context, in billing.CreateSetupIntentInput) (billing.SetupIntent, error) {
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return billing.SetupIntent{}, errors.New("stripegw: refusing to create a setup intent without an idempotency key")
	}
	if strings.TrimSpace(in.CustomerID) == "" {
		return billing.SetupIntent{}, errors.New("stripegw: a setup intent needs the wallet's customer")
	}
	params := &stripe.SetupIntentCreateParams{
		Customer: stripe.String(in.CustomerID),
		// `off_session`: the card is saved so the auto top-up job can charge it
		// with no customer present. It is what makes a later
		// `authentication_required` a decline rather than a challenge.
		Usage:              stripe.String("off_session"),
		PaymentMethodTypes: stripe.StringSlice([]string{"card"}),
		Metadata: map[string]string{
			"tokamak_wallet_id":          in.WalletID,
			"tokamak_billing_subject_id": in.SubjectID,
		},
	}
	params.SetIdempotencyKey(in.IdempotencyKey)
	si, err := g.client.V1SetupIntents.Create(ctx, params)
	if err != nil {
		return billing.SetupIntent{}, providerError("create setup intent", err)
	}
	if si == nil || si.ID == "" {
		return billing.SetupIntent{}, errors.New("stripegw: setup intent create returned no id")
	}
	return setupIntentToDomain(si), nil
}

// ReadSetupIntent is the authoritative read the webhook path uses: the payload
// says a setup intent succeeded, the re-read says which payment method it
// attached and to which customer.
func (g *Gateway) ReadSetupIntent(ctx context.Context, setupIntentID string) (billing.SetupIntent, error) {
	if strings.TrimSpace(setupIntentID) == "" {
		return billing.SetupIntent{}, errors.New("stripegw: a setup intent id is required")
	}
	si, err := g.client.V1SetupIntents.Retrieve(ctx, setupIntentID, &stripe.SetupIntentRetrieveParams{})
	if err != nil {
		return billing.SetupIntent{}, providerError("retrieve setup intent", err)
	}
	return setupIntentToDomain(si), nil
}

// SetupIntentStatusToState maps Stripe's setup-intent status onto the domain's
// mapped state (MP-7). An unrecognised status maps to processing — in flight,
// never succeeded.
func SetupIntentStatusToState(status string) billing.SetupState {
	switch stripe.SetupIntentStatus(strings.ToLower(strings.TrimSpace(status))) {
	case stripe.SetupIntentStatusSucceeded:
		return billing.SetupSucceeded
	case stripe.SetupIntentStatusCanceled:
		return billing.SetupCanceled
	case stripe.SetupIntentStatusRequiresAction, stripe.SetupIntentStatusRequiresConfirmation,
		stripe.SetupIntentStatusRequiresPaymentMethod:
		return billing.SetupRequiresAction
	case stripe.SetupIntentStatusProcessing:
		return billing.SetupProcessing
	}
	return billing.SetupProcessing
}

func setupIntentToDomain(si *stripe.SetupIntent) billing.SetupIntent {
	if si == nil {
		return billing.SetupIntent{}
	}
	out := billing.SetupIntent{
		Provider:     billing.ProviderStripe,
		ID:           si.ID,
		ClientSecret: si.ClientSecret,
		Status:       string(si.Status),
		State:        SetupIntentStatusToState(string(si.Status)),
		Livemode:     si.Livemode,
	}
	if si.Customer != nil {
		out.CustomerID = si.Customer.ID
	}
	if si.PaymentMethod != nil {
		out.PaymentMethodID = si.PaymentMethod.ID
	}
	return out
}

// ListPaymentMethods is the authority on which cards a customer holds.
func (g *Gateway) ListPaymentMethods(ctx context.Context, customerID string) ([]billing.ProviderPaymentMethod, error) {
	if strings.TrimSpace(customerID) == "" {
		return nil, errors.New("stripegw: a customer id is required")
	}
	params := &stripe.PaymentMethodListParams{
		Customer: stripe.String(customerID),
		Type:     stripe.String("card"),
	}
	out := []billing.ProviderPaymentMethod{}
	for pm, err := range g.client.V1PaymentMethods.List(ctx, params) {
		if err != nil {
			return nil, providerError("list payment methods", err)
		}
		out = append(out, paymentMethodToDomain(pm))
	}
	return out, nil
}

// ReadPaymentMethod reads one card.
func (g *Gateway) ReadPaymentMethod(ctx context.Context, paymentMethodID string) (billing.ProviderPaymentMethod, error) {
	if strings.TrimSpace(paymentMethodID) == "" {
		return billing.ProviderPaymentMethod{}, errors.New("stripegw: a payment method id is required")
	}
	pm, err := g.client.V1PaymentMethods.Retrieve(ctx, paymentMethodID, &stripe.PaymentMethodRetrieveParams{})
	if err != nil {
		return billing.ProviderPaymentMethod{}, providerError("retrieve payment method", err)
	}
	return paymentMethodToDomain(pm), nil
}

// DetachPaymentMethod removes a card from its customer at the provider.
func (g *Gateway) DetachPaymentMethod(ctx context.Context, paymentMethodID string) error {
	if strings.TrimSpace(paymentMethodID) == "" {
		return errors.New("stripegw: a payment method id is required")
	}
	if _, err := g.client.V1PaymentMethods.Detach(ctx, paymentMethodID, &stripe.PaymentMethodDetachParams{}); err != nil {
		return providerError("detach payment method", err)
	}
	return nil
}

// SetCustomerDefaultPaymentMethod mirrors OUR default onto the customer's
// `invoice_settings.default_payment_method`, so a human in the dashboard sees the
// same card the job will charge.
func (g *Gateway) SetCustomerDefaultPaymentMethod(ctx context.Context, customerID, paymentMethodID string) error {
	if strings.TrimSpace(customerID) == "" || strings.TrimSpace(paymentMethodID) == "" {
		return errors.New("stripegw: a customer id and a payment method id are required")
	}
	if _, err := g.client.V1Customers.Update(ctx, customerID, &stripe.CustomerUpdateParams{
		InvoiceSettings: &stripe.CustomerUpdateInvoiceSettingsParams{
			DefaultPaymentMethod: stripe.String(paymentMethodID),
		},
	}); err != nil {
		return providerError("update customer default payment method", err)
	}
	return nil
}

func paymentMethodToDomain(pm *stripe.PaymentMethod) billing.ProviderPaymentMethod {
	if pm == nil {
		return billing.ProviderPaymentMethod{}
	}
	// Every Stripe card is usable: an attached payment method has no paused
	// state (MP-13, plan §5.8).
	out := billing.ProviderPaymentMethod{Provider: billing.ProviderStripe, ID: pm.ID, Livemode: pm.Livemode, Usable: true}
	if pm.Customer != nil {
		out.CustomerID = pm.Customer.ID
	}
	if pm.Card != nil {
		out.Brand = string(pm.Card.Brand)
		out.Last4 = pm.Card.Last4
		out.ExpMonth = int(pm.Card.ExpMonth)
		out.ExpYear = int(pm.Card.ExpYear)
	}
	if pm.Created != 0 {
		out.Created = time.Unix(pm.Created, 0).UTC()
	}
	return out
}
