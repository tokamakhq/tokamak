package billing_test

// The self-serve surfaces a customer touches in the browser: in-page card entry
// (Stripe Elements), saved cards, and auto top-up. The hosted-checkout leg lives
// in billing_test.go; these exercise the paths that replaced it.
//
// The browser half is stood in for by fakestripe: the web app would confirm a
// PaymentIntent with the publishable key through Stripe.js, and here the test
// confirms it through the fake's control surface. What that leaves genuinely
// covered is everything on OUR side of the browser — the intent we mint, the
// anchor we settle on, the webhook we verify, the credit we post — which is the
// half a browser test cannot assert precisely anyway.

import (
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
	"github.com/stretchr/testify/require"
)

type billingConfig struct {
	CardEntry      string `json:"card_entry"`
	PublishableKey string `json:"publishable_key"`
	Currency       string `json:"currency"`
	ReceiptMode    string `json:"receipt_mode"`
}

type paymentMethod struct {
	PaymentMethodID string `json:"payment_method_id"`
	// Provider and ProviderPaymentMethodID are the multi-provider fields (MP-2);
	// StripePaymentMethodID is the historical alias kept until the contract
	// release (plan §7).
	Provider                string `json:"provider"`
	ProviderPaymentMethodID string `json:"provider_payment_method_id"`
	StripePaymentMethodID   string `json:"stripe_payment_method_id"`
	Brand                   string `json:"brand"`
	Last4                   string `json:"last4"`
	ExpMonth                int    `json:"exp_month"`
	ExpYear                 int    `json:"exp_year"`
	IsDefault               bool   `json:"is_default"`
}

type paymentMethodList struct {
	PaymentMethods []paymentMethod `json:"payment_methods"`
}

type setupIntentCreated struct {
	SetupIntentID string `json:"setup_intent_id"`
	ClientSecret  string `json:"client_secret"`
}

type autoTopup struct {
	Enabled         bool           `json:"enabled"`
	Threshold       string         `json:"threshold"`
	Amount          string         `json:"amount"`
	Failures        int            `json:"failures"`
	DisabledReason  string         `json:"disabled_reason"`
	LastDepositID   string         `json:"last_deposit_id"`
	DefaultPayment  *paymentMethod `json:"default_payment_method"`
	LastAttemptedAt *time.Time     `json:"last_attempt_at"`
}

func readConfig(t *testing.T) billingConfig {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/config")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var c billingConfig
	testclient.ParseJSONInto(t, body, &c)
	return c
}

// skipUnlessElements skips when this deployment cannot serve in-page card entry.
// Absence is a configuration fact, not a defect: without a publishable key the
// service deliberately falls back to hosted checkout.
func skipUnlessElements(t *testing.T) billingConfig {
	t.Helper()
	skipUnlessDepositSurface(t)
	c := readConfig(t)
	if c.PublishableKey == "" {
		t.Skip("no TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY: this deployment serves hosted checkout only")
	}
	return c
}

func listPaymentMethods(t *testing.T) []paymentMethod {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/payment-methods")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var out paymentMethodList
	testclient.ParseJSONInto(t, body, &out)
	return out.PaymentMethods
}

// fakeForm POSTs form-encoded to the provider stand-in, the way the Stripe API
// is actually spoken. The shared testclient sends JSON, which Stripe's API (and
// therefore the fake) does not accept.
func fakeForm(t *testing.T, path string, form url.Values) map[string]any {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fakeStripeURL()+path,
		strings.NewReader(form.Encode()))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := testclient.HTTPClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "fakestripe %s: %s", path, body)
	var m map[string]any
	require.NoErrorf(t, json.Unmarshal(body, &m), "fakestripe %s: %s", path, body)
	return m
}

// newFakeCard mints a payment method at the provider, the way Stripe.js would
// from the browser. `number` selects the fake's scripted outcome.
func newFakeCard(t *testing.T, number string) string {
	t.Helper()
	m := fakeForm(t, "/v1/payment_methods", url.Values{
		"type":            {"card"},
		"card[number]":    {number},
		"card[exp_month]": {"12"},
		"card[exp_year]":  {"2034"},
		"card[cvc]":       {"123"},
	})
	id, _ := m["id"].(string)
	require.NotEmptyf(t, id, "fakestripe returned no payment method id: %v", m)
	return id
}

// attachCard runs the whole add-a-card flow and returns the saved row.
func attachCard(t *testing.T, number string) paymentMethod {
	t.Helper()
	resp, body := testclient.Post(t, "/v1/billing/payment-methods/setup-intents",
		map[string]string{"client_operation_key": opKey("seti")})
	require.Containsf(t, []int{http.StatusCreated, http.StatusOK}, resp.StatusCode,
		"create setup intent: %s", body)
	var si setupIntentCreated
	testclient.ParseJSONInto(t, body, &si)
	require.NotEmpty(t, si.SetupIntentID)
	require.NotEmpty(t, si.ClientSecret, "the browser needs a client secret to confirm")

	pm := newFakeCard(t, number)
	control(t, "/_control/confirm?intent="+si.SetupIntentID+"&payment_method="+pm)

	// The row appears when the webhook is drained, never because the browser
	// said so — so poll for it.
	deadline := time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) {
		for _, row := range listPaymentMethods(t) {
			if row.StripePaymentMethodID == pm {
				return row
			}
		}
		time.Sleep(pollEvery)
	}
	t.Fatalf("the confirmed card %s never reached the saved-card list", pm)
	return paymentMethod{}
}

// ── In-page card entry ─────────────────────────────────────────────────────

func TestConfigPublishesTheCardEntrySurface(t *testing.T) {
	skipUnlessDepositSurface(t)
	c := readConfig(t)
	require.Contains(t, []string{"elements", "checkout"}, c.CardEntry)
	require.NotEmpty(t, c.Currency, "the client cannot render an amount without the currency")
	require.Contains(t, []string{"both", "stripe", "tokamak"}, c.ReceiptMode)
	if c.CardEntry == "elements" {
		require.NotEmpty(t, c.PublishableKey,
			"elements without a publishable key is unservable and must not be advertised")
	}
}

func TestElementsDepositMintsAnIntentAndNoHostedURL(t *testing.T) {
	skipUnlessElements(t)
	_, dep := createDepositIn(t, "10.00", opKey("el-shape"), "elements", nil)
	require.Equal(t, "elements", dep.DepositKind)
	require.NotEmpty(t, dep.PaymentIntentID, "elements settles on a PaymentIntent anchor")
	require.NotEmpty(t, dep.ClientSecret, "the browser confirms with the client secret")
	require.Empty(t, dep.CheckoutURL, "elements has no hosted page to redirect to")
	require.Empty(t, dep.CheckoutSessionID)
	// The fee is quoted identically whichever surface takes the card.
	require.Equal(t, 0, new(big.Rat).Add(rat(t, dep.Quote.Principal), rat(t, dep.Quote.Fee)).
		Cmp(rat(t, dep.Quote.Gross)), "gross is principal + fee in elements mode too")
}

func TestElementsPaymentCreditsThePrincipalExactlyOnce(t *testing.T) {
	skipUnlessElements(t)
	before, _ := readCredits(t)
	_, dep := createDepositIn(t, "25.00", opKey("el-pay"), "elements", nil)
	want := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))

	// The browser attaches a card and confirms; here the card is minted at the
	// fake and named on the confirm, which is the same two facts in the same
	// order.
	pm := newFakeCard(t, "4242424242424242")
	control(t, "/_control/confirm?intent="+dep.PaymentIntentID+"&payment_method="+pm)
	awaitAvailable(t, "the PaymentIntent-anchored deposit credited", func(v *big.Rat) bool {
		return v.Cmp(want) == 0
	})

	// The same event again: settlement resolves on the PI anchor, and exactly
	// once, the same way the checkout-session anchor does.
	control(t, "/_control/confirm?intent="+dep.PaymentIntentID+"&payment_method="+pm)
	time.Sleep(drainSettle)
	after, _ := readCredits(t)
	require.Equal(t, 0, want.Cmp(rat(t, after.Available)),
		"DOUBLE CREDIT on the payment-intent anchor: %s -> %s", want.FloatString(12), after.Available)

	d := readDeposit(t, dep.DepositID)
	require.Equal(t, "SUCCEEDED", d.PaymentStatus)
	require.Equal(t, 0, rat(t, dep.Quote.Principal).Cmp(rat(t, d.CreditedPrincipal)),
		"credited the principal, not the gross")
}

// ── Saved cards ────────────────────────────────────────────────────────────

func TestSavedCardLifecycle(t *testing.T) {
	skipUnlessElements(t)
	clearCards(t)
	t.Cleanup(func() { clearCards(t) })

	first := attachCard(t, "4242424242424242")
	require.Equal(t, "visa", first.Brand)
	require.Equal(t, "4242", first.Last4)
	require.True(t, first.IsDefault, "the first saved card becomes the default")

	second := attachCard(t, "5555555555554444")
	require.NotEqual(t, first.PaymentMethodID, second.PaymentMethodID)

	resp, body := testclient.Put(t, "/v1/billing/payment-methods/"+second.PaymentMethodID+"/default", nil)
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	rows := listPaymentMethods(t)
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Equalf(t, r.PaymentMethodID == second.PaymentMethodID, r.IsDefault,
			"exactly one default, and it is the one just set (%s)", r.PaymentMethodID)
	}

	resp, body = testclient.Delete(t, "/v1/billing/payment-methods/"+first.PaymentMethodID)
	require.Containsf(t, []int{http.StatusNoContent, http.StatusOK}, resp.StatusCode,
		"detach: %s", body)
	rows = listPaymentMethods(t)
	require.Len(t, rows, 1, "the detached card is gone from the list")
	require.Equal(t, second.PaymentMethodID, rows[0].PaymentMethodID)
}

func TestPaymentMethodsNeedASession(t *testing.T) {
	skipUnlessElements(t)
	resp, body := testclient.DoWithToken(t, http.MethodGet, "/v1/billing/payment-methods", nil, "-")
	require.Equalf(t, http.StatusUnauthorized, resp.StatusCode, "anonymous card list: %s", body)
}

// ── Auto top-up ────────────────────────────────────────────────────────────

// clearCards returns the wallet to "no saved cards, auto top-up off".
//
// These suites share ONE wallet — the preview identity's organization — so a
// test that assumed a clean slate would instead read whatever the test above it
// left behind, and the failure would look like a defect in the code rather than
// in the ordering. Each auto top-up case therefore establishes its own
// precondition instead of inheriting one.
func clearCards(t *testing.T) {
	t.Helper()
	resp, body := testclient.Put(t, "/v1/billing/auto-topup", map[string]any{
		"enabled": false, "threshold": "0", "amount": "0",
	})
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	for _, row := range listPaymentMethods(t) {
		resp, body := testclient.Delete(t, "/v1/billing/payment-methods/"+row.PaymentMethodID)
		require.Containsf(t, []int{http.StatusNoContent, http.StatusOK}, resp.StatusCode,
			"clearing card %s: %s", row.PaymentMethodID, body)
	}
	require.Empty(t, listPaymentMethods(t), "the wallet should hold no cards after clearing")
}

func TestAutoTopupRefusesToEnableWithoutADefaultCard(t *testing.T) {
	skipUnlessElements(t)
	clearCards(t)
	resp, body := testclient.Put(t, "/v1/billing/auto-topup", map[string]any{
		"enabled": true, "threshold": "5.00", "amount": "25.00",
	})
	require.Equalf(t, http.StatusUnprocessableEntity, resp.StatusCode,
		"enabling auto top-up with no card must be refused, not accepted-and-broken: %s", body)
}

func TestAutoTopupRoundTrips(t *testing.T) {
	skipUnlessElements(t)
	clearCards(t)
	card := attachCard(t, "4242424242424242")
	require.True(t, card.IsDefault, "the only card is the default the job will charge")
	t.Cleanup(func() { clearCards(t) })

	resp, body := testclient.Put(t, "/v1/billing/auto-topup", map[string]any{
		"enabled": true, "threshold": "5.00", "amount": "25.00",
	})
	testclient.RequireStatus(t, resp, http.StatusOK, body)

	resp, body = testclient.Get(t, "/v1/billing/auto-topup")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var got autoTopup
	testclient.ParseJSONInto(t, body, &got)
	require.True(t, got.Enabled)
	require.Equal(t, 0, rat(t, "5.00").Cmp(rat(t, got.Threshold)), "threshold round-trips exactly")
	require.Equal(t, 0, rat(t, "25.00").Cmp(rat(t, got.Amount)), "amount round-trips exactly")
	require.Equal(t, 0, got.Failures)
	require.NotNil(t, got.DefaultPayment, "the settings name the card that will be charged")
	require.Equal(t, card.Last4, got.DefaultPayment.Last4)

	// Removing the only card while auto top-up is armed would leave the job with
	// nothing to charge; that is refused rather than silently disarmed.
	resp, body = testclient.Delete(t, "/v1/billing/payment-methods/"+card.PaymentMethodID)
	require.Equalf(t, http.StatusConflict, resp.StatusCode,
		"detaching the last card while auto top-up is on must conflict: %s", body)

	resp, body = testclient.Put(t, "/v1/billing/auto-topup", map[string]any{
		"enabled": false, "threshold": "0", "amount": "0",
	})
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	resp, body = testclient.Delete(t, "/v1/billing/payment-methods/"+card.PaymentMethodID)
	require.Containsf(t, []int{http.StatusNoContent, http.StatusOK}, resp.StatusCode,
		"detach after disarming: %s", body)
}
