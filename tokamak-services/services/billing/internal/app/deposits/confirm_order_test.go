package deposits

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
)

type confirmOrderStore struct {
	billing.DepositStore
	request               []byte
	persistErr, anchorErr error
	anchored              bool
}

func (s *confirmOrderStore) PersistConfirmRequest(_ context.Context, _ string, body []byte, _ string) error {
	if s.persistErr != nil {
		return s.persistErr
	}
	s.request = append([]byte(nil), body...)
	return nil
}

func (s *confirmOrderStore) AdvanceDeposit(_ context.Context, cmd billing.AdvanceDepositCommand) (billing.Deposit, error) {
	var request billing.ConfirmPaymentIntentInput
	if json.Unmarshal(s.request, &request) != nil || request.PaymentIntentID != cmd.ProviderPaymentID {
		return billing.Deposit{}, errors.New("anchoring an intent without its durable confirm request")
	}
	if s.anchorErr != nil {
		return billing.Deposit{}, s.anchorErr
	}
	s.anchored = true
	return billing.Deposit{}, nil
}

type confirmOrderProvider struct {
	billing.PaymentProvider
	store  *confirmOrderStore
	called bool
}

func (*confirmOrderProvider) Name() billing.ProviderName { return billing.ProviderAirwallex }
func (p *confirmOrderProvider) ConfirmPaymentIntent(_ context.Context, in billing.ConfirmPaymentIntentInput) (billing.PaymentIntent, error) {
	if !p.store.anchored || len(p.store.request) == 0 {
		return billing.PaymentIntent{}, errors.New("confirm before durable recovery state")
	}
	p.called = true
	return billing.PaymentIntent{Provider: billing.ProviderAirwallex, ID: in.PaymentIntentID}, nil
}

func TestSeparateConfirmPersistsRecoveryBeforeAnchoring(t *testing.T) {
	for _, failure := range []string{"persist", "anchor", "none"} {
		t.Run(failure, func(t *testing.T) {
			store := &confirmOrderStore{}
			injected := errors.New("injected storage failure")
			if failure == "persist" {
				store.persistErr = injected
			}
			if failure == "anchor" {
				store.anchorErr = injected
			}
			provider := &confirmOrderProvider{store: store}
			svc := &Service{store: store, now: time.Now}
			_, err := svc.confirmSeparately(context.Background(), provider, store,
				billing.PurchaseResult{Deposit: billing.Deposit{DepositID: "deposit-test"}},
				billing.CreatePaymentIntentInput{PaymentMethodID: "cst_test"}, "cus_test", billing.PaymentIntent{ID: "int_test"})
			if failure == "none" {
				if err != nil || !provider.called || !store.anchored {
					t.Fatalf("successful flow: %v, %+v", err, store)
				}
			} else {
				if !errors.Is(err, injected) || provider.called || store.anchored {
					t.Fatalf("storage failure reached confirm: %v, %+v", err, store)
				}
			}
			if failure == "anchor" && len(store.request) == 0 {
				t.Fatal("lost the created intent ID when anchoring failed")
			}
		})
	}
}
