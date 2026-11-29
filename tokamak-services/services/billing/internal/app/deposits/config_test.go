package deposits_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// stubStore satisfies billing.DepositStore without a database.
//
// Its existence is the point of the port being a separate interface from
// billing.Store: the deposit flow's collaborator can be faked without standing
// up the whole authorization protocol. Every method panics, because these tests
// are about the CONSTRUCTOR — a panic here would say "this test reached the
// store", which is the information wanted.
type stubStore struct{}

func (stubStore) ActiveFeeSchedule(context.Context, string, time.Time, bool) (billing.FeeSchedule, error) {
	panic("stubStore: not used")
}
func (stubStore) EnsureProviderCustomer(context.Context, string, billing.ProviderName, billing.CustomerBinding) (string, bool, error) {
	panic("stubStore: not used")
}
func (stubStore) CreatePurchase(context.Context, billing.CreatePurchaseCommand) (billing.PurchaseResult, error) {
	panic("stubStore: not used")
}
func (stubStore) StampPurchaseResponse(context.Context, string, []byte) error {
	panic("stubStore: not used")
}
func (stubStore) ReadDeposit(context.Context, string) (billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) AdvanceDeposit(context.Context, billing.AdvanceDepositCommand) (billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) SettleDeposit(context.Context, billing.SettleDepositCommand) (billing.SettleDepositResult, error) {
	panic("stubStore: not used")
}
func (stubStore) ListNonterminalDeposits(context.Context, billing.DepositSweepQuery) ([]billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) ListDepositsBySubject(context.Context, billing.DepositHistoryQuery) ([]billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) CloseDepositManually(context.Context, billing.CloseDepositCommand) (billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) RecordReconcileOutcome(context.Context, string, int, time.Time, string) error {
	panic("stubStore: not used")
}
func (stubStore) ParkDeposit(context.Context, billing.ParkDepositCommand) (billing.Deposit, bool, error) {
	panic("stubStore: not used")
}
func (stubStore) RecordOperatorReconcile(context.Context, billing.OperatorReconcileCommand) (billing.Deposit, error) {
	panic("stubStore: not used")
}
func (stubStore) InsertInboxEvent(context.Context, billing.PaymentEvent) (bool, error) {
	panic("stubStore: not used")
}
func (stubStore) ClaimInboxEvents(context.Context, string, time.Duration, int, time.Time) ([]billing.PaymentEvent, error) {
	panic("stubStore: not used")
}
func (stubStore) FinishInboxEvent(context.Context, billing.InboxClaim, billing.InboxResult, time.Time) error {
	panic("stubStore: not used")
}
func (stubStore) FailInboxEvent(context.Context, billing.InboxClaim, string, time.Time, string) error {
	panic("stubStore: not used")
}
func (stubStore) ListInboxEvents(context.Context, billing.InboxQuery) ([]billing.PaymentEvent, error) {
	panic("stubStore: not used")
}
func (stubStore) ReplayInboxEvent(context.Context, string, string, string, string, time.Time) (billing.PaymentEvent, error) {
	panic("stubStore: not used")
}

// stubProvider is the same idea for the provider port.
type stubProvider struct{ livemode bool }

// stubRegistry wraps a stub in the one-member registry the constructor takes.
func stubRegistry(t *testing.T, p billing.PaymentProvider) *billing.ProviderRegistry {
	t.Helper()
	r, err := billing.NewProviderRegistry(billing.ProviderStripe, p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (s stubProvider) Livemode() bool           { return s.livemode }
func (stubProvider) Name() billing.ProviderName { return billing.ProviderStripe }
func (stubProvider) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{}
}
func (stubProvider) IdempotencyPolicy() billing.IdempotencyPolicy {
	return billing.IdempotencyPolicy{MaxKeyLen: 255, RetentionWindow: 24 * time.Hour}
}
func (stubProvider) VerifyWebhook(billing.WebhookEnvelope) (billing.ProviderEvent, error) {
	panic("stubProvider: not used")
}
func (stubProvider) Classify(billing.ProviderEvent) (billing.EventClassification, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ConfirmPaymentIntent(context.Context, billing.ConfirmPaymentIntentInput) (billing.PaymentIntent, error) {
	panic("stubProvider: not used")
}
func (stubProvider) CreateCustomer(context.Context, billing.CreateCustomerInput) (string, error) {
	panic("stubProvider: not used")
}
func (stubProvider) CreateHostedPayment(context.Context, billing.CreateCheckoutInput) (billing.HostedPayment, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadPayment(context.Context, string) (billing.ProviderPaymentFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadDispute(context.Context, string) (billing.ProviderDisputeFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadCharge(context.Context, string) (billing.ProviderChargeFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ListChargeDisputes(context.Context, string) (billing.ProviderDisputeListing, error) {
	panic("stubProvider: not used")
}
func (stubProvider) RefundPayment(context.Context, billing.RefundPaymentInput) (billing.ProviderRefundResult, error) {
	return billing.ProviderRefundResult{}, billing.ErrInternal("stubProvider cannot refund", nil)
}
func (stubProvider) ReadRefund(context.Context, string) (billing.ProviderRefundFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) CreatePaymentIntent(context.Context, billing.CreatePaymentIntentInput) (billing.PaymentIntent, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadPaymentIntent(context.Context, string) (billing.ProviderPaymentFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) CancelPaymentIntent(context.Context, string) (billing.ProviderPaymentFacts, error) {
	panic("stubProvider: not used")
}
func (stubProvider) CreateSetupIntent(context.Context, billing.CreateSetupIntentInput) (billing.SetupIntent, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadSetupIntent(context.Context, string) (billing.SetupIntent, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ListPaymentMethods(context.Context, string) ([]billing.ProviderPaymentMethod, error) {
	panic("stubProvider: not used")
}
func (stubProvider) ReadPaymentMethod(context.Context, string) (billing.ProviderPaymentMethod, error) {
	panic("stubProvider: not used")
}
func (stubProvider) DetachPaymentMethod(context.Context, string) error {
	panic("stubProvider: not used")
}
func (stubProvider) SetCustomerDefaultPaymentMethod(context.Context, string, string) error {
	panic("stubProvider: not used")
}

// TestNewRefusesAnUnsafeCheckoutConfiguration pins the configuration checks that
// protect the redirect leg.
//
// Each refusal has a distinct consequence, which is why they are separate
// checks rather than one "is this sane" pass:
//
//   - no return base URL: billing would have to take one from the client, and a
//     client-supplied return URL on a route that mints a capability is an open
//     redirect that leaks the capability through the Referer of whatever page
//     the attacker names.
//   - a relative URL: Stripe requires an absolute one, so this would be a 400
//     per purchase instead of a boot failure.
//   - a callback TTL that does not outlive the session: a customer pays and then
//     hits a dead link. The money is fine (the webhook credits it) but the
//     experience is indistinguishable from a lost payment.
func TestNewRefusesAnUnsafeCheckoutConfiguration(t *testing.T) {
	base := deposits.Config{
		ReturnBaseURL:      "https://api.tokamak.test",
		CallbackTokenTTL:   48 * time.Hour,
		CheckoutSessionTTL: time.Hour,
	}
	if _, err := deposits.New(stubStore{}, stubRegistry(t, stubProvider{}), base, nil, nil); err != nil {
		t.Fatalf("a sane configuration must build: %v", err)
	}

	cases := map[string]func(*deposits.Config){
		"no return base URL":  func(c *deposits.Config) { c.ReturnBaseURL = "" },
		"relative return URL": func(c *deposits.Config) { c.ReturnBaseURL = "api.tokamak.test/x" },
		"scheme-relative URL": func(c *deposits.Config) { c.ReturnBaseURL = "//api.tokamak.test" },
		"callback TTL below session TTL": func(c *deposits.Config) {
			c.CallbackTokenTTL = 30 * time.Minute
		},
		"callback TTL equal to session TTL": func(c *deposits.Config) {
			c.CallbackTokenTTL = time.Hour
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			if _, err := deposits.New(stubStore{}, stubRegistry(t, stubProvider{}), cfg, nil, nil); err == nil {
				t.Fatal("expected the configuration to be refused")
			}
		})
	}

	// A trailing slash is normalised rather than refused, so an operator's URL
	// with or without one produces the same callback path.
	withSlash := base
	withSlash.ReturnBaseURL = "https://api.tokamak.test/"
	svc, err := deposits.New(stubStore{}, stubRegistry(t, stubProvider{}), withSlash, nil, nil)
	if err != nil {
		t.Fatalf("a trailing slash must be tolerated: %v", err)
	}
	url := svc.CallbackURLWithToken("dep-1", "tok")
	if strings.Contains(url, "//v1/") {
		t.Errorf("the trailing slash was not normalised: %s", url)
	}
	if !strings.HasPrefix(url, "https://api.tokamak.test/v1/billing/checkout/success/dep-1?token=tok") {
		t.Errorf("unexpected callback URL: %s", url)
	}
}

// TestNewRefusesMissingCollaborators pins that neither port may be nil. A
// deposit flow with no provider cannot sell credit and a flow with no store
// cannot record it; either one mounted would be a 500 where a 404 is the truth.
func TestNewRefusesMissingCollaborators(t *testing.T) {
	cfg := deposits.Config{
		ReturnBaseURL:      "https://api.tokamak.test",
		CallbackTokenTTL:   48 * time.Hour,
		CheckoutSessionTTL: time.Hour,
	}
	if _, err := deposits.New(nil, stubRegistry(t, stubProvider{}), cfg, nil, nil); err == nil {
		t.Error("a nil store must be refused")
	}
	if _, err := deposits.New(stubStore{}, nil, cfg, nil, nil); err == nil {
		t.Error("a nil provider must be refused")
	}
}
