package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// fakeFeeSchedules is the credits surface's one-method dependency.
type fakeFeeSchedules struct {
	schedule billing.FeeSchedule
	err      error
	asked    []string
}

func (f *fakeFeeSchedules) ActiveFeeSchedule(
	_ context.Context, currency string, _ time.Time, _ bool) (billing.FeeSchedule, error) {
	f.asked = append(f.asked, currency)
	if f.err != nil {
		return billing.FeeSchedule{}, f.err
	}
	return f.schedule, nil
}

// openRouterSchedule is the D4 schedule: max(5.5% * C, $0.80) on a $5–$25,000
// cent-aligned principal.
func openRouterSchedule() billing.FeeSchedule {
	return billing.FeeSchedule{
		ID: "fs_launch_usd", Version: 1, Currency: "USD",
		EffectiveFrom:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		RateNumerator:     55000,
		RateDenominator:   1000000,
		MinFeeMinor:       80,
		MinPrincipalMinor: 500,
		MaxPrincipalMinor: 2_500_000,
		MinorUnitScale:    2,
		RoundingMode:      money.RoundHalfUp,
	}
}

// walletOnlyStore is a billing.Store that can answer a wallet and NOTHING about
// fee schedules — the shape a deployment gets when the store is a test double or
// a future implementation that has not grown the method.
type walletOnlyStore struct {
	billing.Store
	wallet billing.Wallet
}

func (s *walletOnlyStore) ReadWallet(context.Context, string) (billing.Wallet, error) {
	return s.wallet, nil
}

// feeAwareStore is walletOnlyStore plus the fee-schedule method, which is what
// the real ledger store is. The router's wiring finds it by interface, so these
// two types are the exact difference the production type assertion sees.
type feeAwareStore struct {
	*walletOnlyStore
	fees *fakeFeeSchedules
}

func (s *feeAwareStore) ActiveFeeSchedule(
	ctx context.Context, currency string, at time.Time, isPersonal bool) (billing.FeeSchedule, error) {
	return s.fees.ActiveFeeSchedule(ctx, currency, at, isPersonal)
}

// creditsEnv builds the credits surface over a wallet store that either can or
// cannot answer fee schedules.
//
// It goes through newEnv — the same assembly the production path uses, including
// the interface check that decides whether bounds are published at all. A
// test-only constructor that set the field directly would prove the DTO works
// and say nothing about whether anything wires it.
func creditsEnv(t *testing.T, fees *fakeFeeSchedules, currency string) env {
	t.Helper()
	base := &walletOnlyStore{wallet: billing.Wallet{
		OrgPublicID:     "org_00000000000000aa",
		ActivationState: billing.ActivationDisabled,
		Version:         1,
	}}
	var store billing.Store = base
	if fees != nil {
		store = &feeAwareStore{walletOnlyStore: base, fees: fees}
	}
	return newEnv(t, store, func(c *Config) { c.Stripe.Currency = currency })
}

// TestCreditsPublishesItsCurrency.
//
// Stack note 7: every amount on this response is denominated in the deployment's
// single configured currency IMPLICITLY, so a client had to take the unit from
// its own build-time configuration. A UI built for USD pointed at a EUR
// deployment then renders the right digits under the wrong symbol, which is not
// a rendering bug — it is a false statement about money.
func TestCreditsPublishesItsCurrency(t *testing.T) {
	fees := &fakeFeeSchedules{schedule: openRouterSchedule()}
	e := creditsEnv(t, fees, "USD")

	body := getCredits(t, e)
	if body["currency"] != "USD" {
		t.Fatalf("currency = %v, want USD", body["currency"])
	}
	if len(fees.asked) != 1 || fees.asked[0] != "USD" {
		t.Fatalf("the schedule was looked up for %v; it must be the configured currency", fees.asked)
	}
}

// TestCreditsPublishesTheActiveFeeScheduleBounds.
//
// The web app duplicated the min and max purchase amounts as build-time
// constants, so a schedule change was a release rather than a row — and a
// deployment that forgot the rebuild validated an amount the service would then
// refuse. These are the bounds the SERVICE will price against.
func TestCreditsPublishesTheActiveFeeScheduleBounds(t *testing.T) {
	e := creditsEnv(t, &fakeFeeSchedules{schedule: openRouterSchedule()}, "USD")
	body := getCredits(t, e)

	purchase, ok := body["purchase"].(map[string]any)
	if !ok {
		t.Fatalf("credits must publish the purchase bounds: %v", body)
	}
	for field, want := range map[string]any{
		"fee_schedule_id":      "fs_launch_usd",
		"currency":             "USD",
		"min_amount":           "5.000000000000",
		"max_amount":           "25000.000000000000",
		"min_fee":              "0.800000000000",
		"minor_unit_scale":     float64(2),
		"min_amount_minor":     float64(500),
		"max_amount_minor":     float64(2_500_000),
		"min_fee_minor":        float64(80),
		"fee_rate_numerator":   float64(55000),
		"fee_rate_denominator": float64(1000000),
		"rounding_mode":        "half_up",
		"collects_tax":         false,
	} {
		if purchase[field] != want {
			t.Errorf("purchase.%s = %#v, want %#v", field, purchase[field], want)
		}
	}

	// THE RATE IS A RATIONAL AND STAYS ONE. 5.5% is not representable in binary
	// floating point, so publishing it as a decimal string would have put the
	// lossiness back in at the last step — the client reconstructs the percentage
	// from the two integers exactly.
	num := purchase["fee_rate_numerator"].(float64)
	den := purchase["fee_rate_denominator"].(float64)
	if num*100/den != 5.5 {
		t.Errorf("the published rational must reconstruct 5.5%%, got %v", num*100/den)
	}
}

// TestCreditsStillAnswersWithoutAFeeSchedule.
//
// A deployment that cannot sell credit right now can still show what a customer
// holds. Failing the balance read on a purchasing problem would turn it into a
// billing-page outage — including for the org trying to find out why its
// requests are being refused.
func TestCreditsStillAnswersWithoutAFeeSchedule(t *testing.T) {
	for _, tc := range []struct {
		name string
		fees *fakeFeeSchedules
	}{
		{"no schedule covers this currency", &fakeFeeSchedules{
			err: &billing.ProtocolError{Code: billing.CodeNoFeeSchedule,
				Status: http.StatusServiceUnavailable, Message: "no schedule"}}},
		{"the schedule table is unreadable", &fakeFeeSchedules{
			err: errors.New("connection refused")}},
		{"this build has no fee source at all", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := creditsEnv(t, tc.fees, "USD")
			body := getCredits(t, e)
			if body["currency"] != "USD" {
				t.Errorf("the currency is configuration and is always known: %v", body["currency"])
			}
			if _, present := body["purchase"]; present {
				t.Errorf("bounds must be OMITTED rather than invented: %v", body["purchase"])
			}
			if _, present := body["ledger_balance"]; !present {
				t.Error("the balance must still be readable")
			}
		})
	}
}

func getCredits(t *testing.T, e env) map[string]any {
	t.Helper()
	rr := e.call(t, http.MethodGet, "/v1/billing/credits",
		e.gatewayToken(t, "org_00000000000000aa", 7), "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return body
}
