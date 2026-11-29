package deposits_test

import (
	"context"
	"testing"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

type unavailableCardProvider struct{ stubProvider }

func (unavailableCardProvider) Name() billing.ProviderName { return billing.ProviderAirwallex }
func (unavailableCardProvider) ListPaymentMethods(context.Context, string) ([]billing.ProviderPaymentMethod, error) {
	return nil, billing.ErrProviderUnavailable(billing.ProviderAirwallex)
}

func TestCardListingRefusesUnavailableBoundProvider(t *testing.T) {
	for _, configured := range []bool{false, true} {
		name := "unconfigured"
		if configured {
			name = "outage"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			subject := h.subject(t, 0x3011)
			h.saveCard(t, subject, "stripe-card", "visa", "4242")
			_, _, err := h.store.EnsureProviderCustomer(ctx, subject, billing.ProviderAirwallex,
				bindWith(func(context.Context) (string, error) { return "cus_awx", nil }))
			if err != nil {
				t.Fatal(err)
			}
			providers := []billing.PaymentProvider{h.gw}
			if configured {
				providers = append(providers, unavailableCardProvider{})
			}
			registry, err := billing.NewProviderRegistry(billing.ProviderStripe, providers...)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := deposits.New(h.store, registry, h.depositConfig(), deposits.NewMetrics(), h.clock)
			if err != nil {
				t.Fatal(err)
			}
			if cards, err := svc.ListPaymentMethods(ctx, subject); err == nil {
				t.Fatalf("published a successful listing with an unreadable bound provider: %+v", cards)
			}
			cards, err := h.store.ListPaymentMethods(ctx, subject)
			if err != nil || len(cards) != 1 {
				t.Fatalf("healthy provider's saved card must survive: %+v, %v", cards, err)
			}
		})
	}
}
