package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

type quoteReadStore struct {
	billing.DepositStore
	seenSubject string
}

func (s *quoteReadStore) ActiveFeeSchedule(context.Context, string, time.Time, bool) (billing.FeeSchedule, error) {
	return openRouterSchedule(), nil
}
func (s *quoteReadStore) ReadPurchaseQuote(_ context.Context, subject, _ string) (*billing.Deposit, error) {
	s.seenSubject = subject
	return nil, nil
}

// unusedQuoteProvider is the one adapter the registry needs to exist: a quote
// never reaches a provider, so only its name and (empty) capabilities are real.
type unusedQuoteProvider struct{ billing.PaymentProvider }

func (unusedQuoteProvider) Name() billing.ProviderName { return billing.ProviderStripe }
func (unusedQuoteProvider) Capabilities() billing.ProviderCapabilities {
	return billing.ProviderCapabilities{}
}

func TestDepositQuoteUsesVerifiedPayerAndNeverWrites(t *testing.T) {
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")
	store := &quoteReadStore{}
	registry, err := billing.NewProviderRegistry(billing.ProviderStripe, unusedQuoteProvider{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := deposits.New(store, registry, deposits.Config{ReturnBaseURL: "https://api.example.test"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, priv := jwksFixture(t)
	cfg := baseValidConfig()
	cfg.DelegationJWKSURL, cfg.DelegationAudience = jwks, "tokamak-billing"
	cfg.Stripe.SecretKey, cfg.Stripe.Band = "sk_test_quote", "test"
	router, err := NewRouterWithDeposits(context.Background(), cfg, nil, &depositWiring{
		api: &DepositAPI{Store: store, Service: svc, SubjectResolver: &SubjectResolver{}}, ops: &OpsAPI{},
	})
	if err != nil {
		t.Fatal(err)
	}
	e := env{router: router, priv: priv}
	path := "/v1/billing/deposit-quote?amount=25&currency=USD&client_operation_key=review&subject_id=org_00000000000000bb"
	rr := e.call(t, http.MethodGet, path, e.gatewayToken(t, "org_00000000000000aa", 7), "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"gross":"26.380000000000"`) {
		t.Fatalf("quote: %d %s", rr.Code, rr.Body.String())
	}
	if store.seenSubject != "org_00000000000000aa" {
		t.Fatalf("unverified payer: %s", store.seenSubject)
	}
	if rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("quote may be cached")
	}
	if rr := e.call(t, http.MethodGet, path, "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated quote: %d", rr.Code)
	}
	if rr := e.call(t, http.MethodGet, "/v1/billing/deposit-quote?amount=25.001", e.gatewayToken(t, "org_00000000000000aa", 7), ""); rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid precision: %d %s", rr.Code, rr.Body.String())
	}
}
