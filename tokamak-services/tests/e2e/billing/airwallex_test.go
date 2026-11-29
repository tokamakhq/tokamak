package billing_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
	"github.com/stretchr/testify/require"
)

// The AIRWALLEX half of the provider matrix (multi-provider plan §9 row 5):
// the same money paths billing_test.go and elements_test.go prove against
// fakestripe, driven through fakeairwallex.
//
// A purchase does NOT choose its provider (plan §2 reading B, MP-5): new
// purchases and new saved-card setups go to the deployment's DEFAULT. So this
// half runs as its own phase of `make test-e2e-billing`, after the stack's
// billing service is recreated with TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=
// airwallex — and every test here skips loudly unless the config route reports
// that default (CI turns a skip into a failure, so the matrix cannot silently
// shrink to one provider). The Stripe rows created in the first phase stay
// routed to Stripe while the default is Airwallex, which is MP-4 in the wild.

type providersConfig struct {
	DefaultProvider string                    `json:"default_provider"`
	Providers       map[string]map[string]any `json:"providers"`
}

type providerDeposit struct {
	DepositID       string `json:"deposit_id"`
	Provider        string `json:"provider"`
	DepositKind     string `json:"deposit_kind"`
	PaymentIntentID string `json:"payment_intent_id"`
	ClientSecret    string `json:"client_secret"`
	CheckoutURL     string `json:"checkout_url"`
	PaymentStatus   string `json:"payment_status"`
	Quote           quote  `json:"quote"`
}

func fakeAirwallexURL() string {
	if v := os.Getenv("TEST_FAKEAIRWALLEX_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:12112"
}

func readProviders(t *testing.T) providersConfig {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/config")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var c providersConfig
	testclient.ParseJSONInto(t, body, &c)
	return c
}

// skipUnlessAirwallexConfigured needs the adapter registered and its fake up.
func skipUnlessAirwallexConfigured(t *testing.T) providersConfig {
	t.Helper()
	skipUnlessDepositSurface(t)
	c := readProviders(t)
	if _, ok := c.Providers["airwallex"]; !ok {
		t.Skip("this deployment publishes no airwallex provider: TOKAMAK_BILLING_AIRWALLEX_* unset")
	}
	if _, err := testclient.HTTPClient.Get(fakeAirwallexURL() + "/healthz"); err != nil {
		t.Skipf("fakeairwallex unreachable at %s: %v", fakeAirwallexURL(), err)
	}
	return c
}

// skipUnlessAirwallex additionally needs Airwallex to be the DEFAULT, because a
// purchase cannot name its provider (MP-5).
func skipUnlessAirwallex(t *testing.T) providersConfig {
	t.Helper()
	c := skipUnlessAirwallexConfigured(t)
	if c.DefaultProvider != "airwallex" {
		t.Skipf("default_provider is %q: the Airwallex phase runs with TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER=airwallex", c.DefaultProvider)
	}
	return c
}

// awx drives fakeairwallex's control surface.
func awx(t *testing.T, path string) map[string]any {
	t.Helper()
	resp, body := testclient.Do(t, http.MethodPost, fakeAirwallexURL()+path, nil, "-")
	require.Equalf(t, http.StatusOK, resp.StatusCode, "fakeairwallex %s: %s", path, body)
	return testclient.ParseJSON(t, body)
}

func createAirwallexDeposit(t *testing.T, amount, key string, extra map[string]any) providerDeposit {
	t.Helper()
	req := map[string]any{
		"amount": amount, "currency": "USD", "client_operation_key": key, "mode": "elements",
	}
	for k, v := range extra {
		req[k] = v
	}
	resp, body := testclient.Post(t, "/v1/billing/deposits", req)
	require.Containsf(t, []int{http.StatusCreated, http.StatusOK}, resp.StatusCode, "create airwallex deposit: %s", body)
	var out providerDeposit
	testclient.ParseJSONInto(t, body, &out)
	return out
}

func readProviderDeposit(t *testing.T, id string) providerDeposit {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/deposits/"+id)
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var d providerDeposit
	testclient.ParseJSONInto(t, body, &d)
	return d
}

func awaitDepositStatus(t *testing.T, id, want string) providerDeposit {
	t.Helper()
	deadline := time.Now().Add(pollTimeout)
	var d providerDeposit
	for time.Now().Before(deadline) {
		d = readProviderDeposit(t, id)
		if d.PaymentStatus == want {
			return d
		}
		time.Sleep(pollEvery)
	}
	t.Fatalf("deposit %s is %s, want %s", id, d.PaymentStatus, want)
	return d
}

func TestConfigPublishesBothProvidersAndTheDefault(t *testing.T) {
	c := skipUnlessAirwallexConfigured(t)
	require.Contains(t, []string{"stripe", "airwallex"}, c.DefaultProvider, "MP-5: the default is named, never inferred")
	require.Contains(t, c.Providers, "stripe")
	require.Equal(t, "demo", c.Providers["airwallex"]["env"], "the drop-in needs the environment and nothing else")
	for name, cfg := range c.Providers {
		for k := range cfg {
			require.NotContains(t, strings.ToLower(k), "secret", "provider %s publishes %s", name, k)
			require.NotContains(t, strings.ToLower(k), "api_key", "provider %s publishes %s", name, k)
		}
	}
}

func TestAirwallexDepositAnchorsOnAnIntentWithNoHostedURL(t *testing.T) {
	skipUnlessAirwallex(t)
	dep := createAirwallexDeposit(t, "10.00", opKey("awx-shape"), nil)
	require.Equal(t, "airwallex", dep.Provider, "the row records the provider that created it (MP-2)")
	require.Equal(t, "elements", dep.DepositKind)
	require.True(t, strings.HasPrefix(dep.PaymentIntentID, "int_"), "an Airwallex PaymentIntent id, got %q", dep.PaymentIntentID)
	require.NotEmpty(t, dep.ClientSecret, "the drop-in confirms with the intent's client secret")
	require.Empty(t, dep.CheckoutURL, "Airwallex has no hosted session (MP-13)")
	require.Equal(t, 0, new(big.Rat).Add(rat(t, dep.Quote.Principal), rat(t, dep.Quote.Fee)).Cmp(rat(t, dep.Quote.Gross)))
	// A hosted checkout on a provider without sessions (plan §5.2): no URL is
	// minted; the browser launches the hosted page itself from the intent id and
	// client secret, and the deposit anchors on the intent.
	resp, body := testclient.Post(t, "/v1/billing/deposits", map[string]any{
		"amount": "10.00", "currency": "USD", "client_operation_key": opKey("awx-hosted"), "mode": "checkout",
	})
	require.Containsf(t, []int{http.StatusCreated, http.StatusOK}, resp.StatusCode, "checkout on airwallex: %s", body)
	var hosted struct {
		Provider     string `json:"provider"`
		CheckoutURL  string `json:"checkout_url"`
		HostedLaunch *struct {
			URL          string `json:"url"`
			IntentID     string `json:"intent_id"`
			ClientSecret string `json:"client_secret"`
		} `json:"hosted_launch"`
	}
	testclient.ParseJSONInto(t, body, &hosted)
	require.Equal(t, "airwallex", hosted.Provider)
	require.Empty(t, hosted.CheckoutURL, "no server-minted checkout URL on Airwallex (MP-13)")
	require.NotNil(t, hosted.HostedLaunch, "the browser launches the hosted page itself")
	require.True(t, strings.HasPrefix(hosted.HostedLaunch.IntentID, "int_"), "launch = %+v", hosted.HostedLaunch)
	require.NotEmpty(t, hosted.HostedLaunch.ClientSecret)
	require.Empty(t, hosted.HostedLaunch.URL)
}

func TestAirwallexPaymentCreditsThePrincipalExactlyOnce(t *testing.T) {
	skipUnlessAirwallex(t)
	before, _ := readCredits(t)
	dep := createAirwallexDeposit(t, "25.00", opKey("awx-pay"), nil)
	want := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))

	// The customer pays in the drop-in. The webhook is HMAC-verified over
	// x-timestamp ‖ body and STORED; the drain re-reads the intent through the
	// Airwallex adapter and credits the principal.
	res := awx(t, "/_control/pay?intent="+dep.PaymentIntentID)
	require.EqualValues(t, 200, res["webhook_status"], "the x-signature must verify: %v", res)
	require.Contains(t, fmt.Sprint(res["webhook_body"]), `"stored":true`, "store-and-drain, not applied inline")
	awaitAvailable(t, "the Airwallex deposit credited", func(v *big.Rat) bool { return v.Cmp(want) == 0 })

	// Redelivery never credits twice.
	awx(t, "/_control/pay?intent="+dep.PaymentIntentID)
	time.Sleep(drainSettle)
	after, _ := readCredits(t)
	require.Equal(t, 0, want.Cmp(rat(t, after.Available)), "DOUBLE CREDIT on the Airwallex anchor: %s -> %s", want.FloatString(12), after.Available)

	d := readDeposit(t, dep.DepositID)
	require.Equal(t, "SUCCEEDED", d.PaymentStatus)
	require.Equal(t, 0, rat(t, dep.Quote.Principal).Cmp(rat(t, d.CreditedPrincipal)), "credited the principal, not the gross")
	require.NotEmpty(t, d.GrantID)
	// MP-14: the Tokamak receipt is published for a provider with no receipt URL.
	resp, body := testclient.Get(t, "/v1/billing/deposits/"+dep.DepositID+"/receipt")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
}

// A failed attempt is a RE-READ, never a terminal verdict (MP-16): the intent
// survives it and stays payable; paying afterwards credits normally.
func TestAirwallexFailedAttemptKeepsTheDepositPayable(t *testing.T) {
	skipUnlessAirwallex(t)
	before, _ := readCredits(t)
	dep := createAirwallexDeposit(t, "12.00", opKey("awx-fail"), nil)
	awx(t, "/_control/decline?intent="+dep.PaymentIntentID)
	time.Sleep(drainSettle)
	d := readProviderDeposit(t, dep.DepositID)
	require.NotEqual(t, "FAILED", d.PaymentStatus, "payment_failed must not terminalise an Airwallex deposit (MP-16)")
	require.NotEqual(t, "SUCCEEDED", d.PaymentStatus)
	mid, _ := readCredits(t)
	require.Equal(t, before.Available, mid.Available, "a failed attempt credits nothing")

	want := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))
	awx(t, "/_control/pay?intent="+dep.PaymentIntentID)
	awaitAvailable(t, "the retried Airwallex payment credited", func(v *big.Rat) bool { return v.Cmp(want) == 0 })
	awaitDepositStatus(t, dep.DepositID, "SUCCEEDED")
}

// Saved cards are PaymentConsents; a charge on one is create + SEPARATE confirm
// (MP-15). The card list is per provider and the row records `airwallex`.
func TestAirwallexSavedCardChargesThroughASeparateConfirm(t *testing.T) {
	skipUnlessAirwallex(t)
	resp, body := testclient.Post(t, "/v1/billing/payment-methods/setup-intents",
		map[string]any{"client_operation_key": opKey("awx-seti")})
	require.Containsf(t, []int{http.StatusCreated, http.StatusOK}, resp.StatusCode, "create consent: %s", body)
	var si struct {
		SetupIntentID string `json:"setup_intent_id"`
		ClientSecret  string `json:"client_secret"`
		Provider      string `json:"provider"`
	}
	testclient.ParseJSONInto(t, body, &si)
	require.True(t, strings.HasPrefix(si.SetupIntentID, "cst_"), "an Airwallex consent id, got %q", si.SetupIntentID)
	require.NotEmpty(t, si.ClientSecret, "the drop-in verifies with the customer's client secret")
	require.Equal(t, "airwallex", si.Provider)

	awx(t, "/_control/verify?consent="+si.SetupIntentID+"&card=5555555555554444")
	var saved paymentMethod
	deadline := time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) && saved.PaymentMethodID == "" {
		for _, row := range listPaymentMethods(t) {
			if row.ProviderPaymentMethodID == si.SetupIntentID {
				saved = row
			}
		}
		time.Sleep(pollEvery)
	}
	require.NotEmpty(t, saved.PaymentMethodID, "the verified consent never reached the saved-card list")
	require.Equal(t, "airwallex", saved.Provider)
	require.Equal(t, "mastercard", saved.Brand)
	require.Equal(t, "4444", saved.Last4)
	t.Cleanup(func() { testclient.Delete(t, "/v1/billing/payment-methods/"+saved.PaymentMethodID) })

	before, _ := readCredits(t)
	dep := createAirwallexDeposit(t, "15.00", opKey("awx-card"), map[string]any{"payment_method_id": saved.PaymentMethodID})
	want := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))
	awaitAvailable(t, "the saved-card charge credited through the separate confirm", func(v *big.Rat) bool { return v.Cmp(want) == 0 })
	awaitDepositStatus(t, dep.DepositID, "SUCCEEDED")

	// Saving a card DURING a payment is refused until plan §10 Q4 is answered.
	resp, body = testclient.Post(t, "/v1/billing/deposits", map[string]any{
		"amount": "10.00", "currency": "USD", "client_operation_key": opKey("awx-save"),
		"mode": "elements", "save_payment_method": true,
	})
	require.Equalf(t, http.StatusUnprocessableEntity, resp.StatusCode, "save_payment_method on airwallex: %s", body)
}

// Disputes and refunds, through the ops surface: the same verbs the Stripe rows
// use, resolved to the Airwallex adapter by the row's provider.
func TestAirwallexDisputeAndRefundFlows(t *testing.T) {
	skipUnlessAirwallex(t)
	tok := os.Getenv("TEST_BILLING_OPS_TOKEN")
	if tok == "" {
		t.Skip("TEST_BILLING_OPS_TOKEN not set; the dispute and refund flows need the ops surface")
	}
	ops := func(method, path string, body any) (*http.Response, []byte) {
		return testclient.Do(t, method, billingURL()+"/internal/v1/ops"+path, body, tok)
	}
	before, _ := readCredits(t)
	dep := createAirwallexDeposit(t, "20.00", opKey("awx-dsp"), nil)
	paid := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))
	awx(t, "/_control/pay?intent="+dep.PaymentIntentID)
	awaitAvailable(t, "the disputed-to-be deposit credited", func(v *big.Rat) bool { return v.Cmp(paid) == 0 })

	// A chargeback: the wallet freezes; the ops listing shows the qualified key.
	res := awx(t, "/_control/dispute?intent="+dep.PaymentIntentID)
	require.EqualValues(t, 200, res["webhook_status"], "%v", res)
	var disputeKey string
	deadline := time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) && disputeKey == "" {
		resp, body := ops(http.MethodGet, "/disputes", nil)
		testclient.RequireStatus(t, resp, http.StatusOK, body)
		var page struct {
			Disputes []struct {
				DisputeID string `json:"dispute_id"`
				Provider  string `json:"provider"`
				DepositID string `json:"deposit_id"`
				State     string `json:"state"`
			} `json:"disputes"`
		}
		testclient.ParseJSONInto(t, body, &page)
		for _, d := range page.Disputes {
			if d.DepositID == dep.DepositID {
				require.Equal(t, "airwallex", d.Provider)
				require.True(t, strings.HasPrefix(d.DisputeID, "airwallex:"), "MP-3: a qualified key, got %q", d.DisputeID)
				require.Equal(t, "NEEDS_RESPONSE", d.State)
				disputeKey = d.DisputeID
			}
		}
		time.Sleep(pollEvery)
	}
	require.NotEmpty(t, disputeKey, "the Airwallex dispute never reached the ops listing")
	frozen, _ := readCredits(t)
	require.True(t, frozen.Frozen, "an open chargeback freezes the wallet")

	// The dispute is WON: the freeze lifts.
	awx(t, "/_control/dispute-move?dispute="+strings.TrimPrefix(disputeKey, "airwallex:")+"&status=WON")
	deadline = time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) {
		if c, _ := readCredits(t); !c.Frozen {
			break
		}
		time.Sleep(pollEvery)
	}
	thawed, _ := readCredits(t)
	require.False(t, thawed.Frozen, "a won dispute thaws the wallet")

	// Our own refund (B4b), on a FRESH Airwallex deposit: LG-22's rule refunds
	// a lot's entire remaining principal, and the disputed deposit's lot has been
	// through a debit and a compensation above. The order settles when the
	// provider settles the refund, and exactly the principal comes back out.
	before, _ = readCredits(t)
	dep = createAirwallexDeposit(t, "20.00", opKey("awx-rfd"), nil)
	paid = new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))
	awx(t, "/_control/pay?intent="+dep.PaymentIntentID)
	awaitAvailable(t, "the to-be-refunded deposit credited", func(v *big.Rat) bool { return v.Cmp(paid) == 0 })
	resp, body := ops(http.MethodPost, "/deposits/"+dep.DepositID+"/refund", map[string]any{
		"requested_amount": dep.Quote.Principal, "reason": "e2e: " + t.Name(),
	})
	require.Containsf(t, []int{http.StatusOK, http.StatusCreated, http.StatusAccepted}, resp.StatusCode, "refund: %s", body)
	var filed struct {
		Order struct {
			RefundOrderID string `json:"refund_order_id"`
			Provider      string `json:"provider"`
		} `json:"refund_order"`
	}
	testclient.ParseJSONInto(t, body, &filed)
	order := filed.Order
	require.NotEmpty(t, order.RefundOrderID, "refund response: %s", body)
	require.Equal(t, "airwallex", order.Provider, "the order is issued at the deposit's provider (MP-4)")
	deadline = time.Now().Add(pollTimeout)
	state := ""
	for time.Now().Before(deadline) && state != "SUCCEEDED" {
		// The listing shows in-flight orders by default; `in_flight=false` shows
		// the settled ones too, and this deposit's are the only ones asked for.
		resp, body := ops(http.MethodGet, "/refund-orders?in_flight=false&deposit_id="+dep.DepositID+"&limit=100", nil)
		testclient.RequireStatus(t, resp, http.StatusOK, body)
		var page struct {
			RefundOrders []struct {
				RefundOrderID    string `json:"refund_order_id"`
				State            string `json:"state"`
				ProviderRefundID string `json:"provider_refund_id"`
			} `json:"refund_orders"`
		}
		testclient.ParseJSONInto(t, body, &page)
		for _, o := range page.RefundOrders {
			if o.RefundOrderID == order.RefundOrderID {
				state = o.State
				if state == "SUCCEEDED" {
					// The ops surface shows the QUALIFIED key (MP-3): `airwallex:rfd_…`.
					require.True(t, strings.HasPrefix(o.ProviderRefundID, "airwallex:rfd_"), "a qualified Airwallex refund key, got %q", o.ProviderRefundID)
				}
			}
		}
		if state != "SUCCEEDED" {
			time.Sleep(pollEvery)
		}
	}
	require.Equal(t, "SUCCEEDED", state, "the Airwallex refund order never settled")
	// EXACTLY the principal comes back out — the balance returns to where it was
	// before the purchase — and a second settlement of the same refund moves
	// nothing. A one-cent debit, an over-debit and a double debit all fail here.
	awaitAvailable(t, "the refund left the wallet exactly", func(v *big.Rat) bool {
		return v.Cmp(rat(t, before.Available)) == 0
	})
	awx(t, "/_control/settle-refunds")
	time.Sleep(drainSettle)
	after, _ := readCredits(t)
	require.Equal(t, 0, rat(t, before.Available).Cmp(rat(t, after.Available)),
		"a re-settled refund must not move the balance again: %s -> %s", before.Available, after.Available)
}

// ── MP-4 across a default switch ───────────────────────────────────────────

// matrixStateFile is where phase 1 (Stripe default) leaves a Stripe deposit for
// phase 1b (Airwallex default) to finish: the row was created on Stripe and MUST
// keep routing to Stripe — its webhook, its re-read, its credit — whatever the
// deployment's default says now. Set TEST_MATRIX_STATE_FILE for both phases;
// without it both halves skip loudly.
func matrixStateFile() string { return os.Getenv("TEST_MATRIX_STATE_FILE") }

type matrixState struct {
	DepositID string `json:"deposit_id"`
	SessionID string `json:"checkout_session_id"`
	Principal string `json:"principal"`
}

// TestStripeDepositLeftOpenForTheMatrix runs in phase 1: an UNPAID Stripe
// checkout is created and recorded for the Airwallex phase to pay.
func TestStripeDepositLeftOpenForTheMatrix(t *testing.T) {
	skipUnlessDepositSurface(t)
	if matrixStateFile() == "" {
		t.Skip("TEST_MATRIX_STATE_FILE not set; the cross-default matrix case runs only from make test-e2e-billing")
	}
	if readProviders(t).DefaultProvider != "stripe" {
		t.Skip("phase 1 runs with stripe as the default provider")
	}
	_, dep := createDeposit(t, "13.00", opKey("matrix-stripe"))
	require.Equal(t, "stripe", readProviderDeposit(t, dep.DepositID).Provider)
	raw, err := json.Marshal(matrixState{DepositID: dep.DepositID, SessionID: dep.CheckoutSessionID, Principal: dep.Quote.Principal})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(matrixStateFile(), raw, 0o600))
}

// TestAirwallexDefaultKeepsStripeRowsOnStripe runs in phase 1b: with Airwallex
// as the default, the Stripe deposit from phase 1 is paid at FAKESTRIPE and its
// webhook, re-read and credit all route to Stripe (MP-4). The Airwallex fake
// must not see it.
func TestAirwallexDefaultKeepsStripeRowsOnStripe(t *testing.T) {
	skipUnlessAirwallex(t)
	if matrixStateFile() == "" {
		t.Skip("TEST_MATRIX_STATE_FILE not set; the cross-default matrix case runs only from make test-e2e-billing")
	}
	raw, err := os.ReadFile(matrixStateFile())
	if err != nil {
		t.Skipf("no Stripe deposit was left by phase 1 (%v)", err)
	}
	var st matrixState
	require.NoError(t, json.Unmarshal(raw, &st))
	require.NotEmpty(t, st.DepositID)
	before, _ := readCredits(t)
	want := new(big.Rat).Add(rat(t, before.Available), rat(t, st.Principal))

	awxBefore := awxState(t)
	res := control(t, "/_control/pay?session="+st.SessionID)
	require.EqualValues(t, 200, res["webhook_status"], "the Stripe webhook route is still mounted and verifying: %v", res)
	awaitAvailable(t, "the Stripe deposit credited while Airwallex is the default", func(v *big.Rat) bool { return v.Cmp(want) == 0 })
	d := readProviderDeposit(t, st.DepositID)
	require.Equal(t, "stripe", d.Provider, "the row keeps the provider that created it")
	require.Equal(t, "SUCCEEDED", d.PaymentStatus)
	// Nothing about this deposit reached the Airwallex fake: no intent, no
	// customer, no attempt was created there by a Stripe row's settlement.
	require.Equal(t, awxBefore, awxState(t), "the Airwallex fake saw traffic for a Stripe deposit (MP-4 fallback)")
	// Its re-read goes to Stripe too: the deposit's own history reads back a
	// Stripe session id, never an Airwallex intent.
	require.Equal(t, st.SessionID, readDeposit(t, st.DepositID).CheckoutSessionID)
}

// awxState is a fingerprint of everything fakeairwallex holds.
func awxState(t *testing.T) string {
	t.Helper()
	resp, body := testclient.Do(t, http.MethodGet, fakeAirwallexURL()+"/_control/state", nil, "-")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var s struct {
		Customers []any `json:"customers"`
		Intents   []any `json:"payment_intents"`
		Attempts  []any `json:"payment_attempts"`
		Consents  []any `json:"payment_consents"`
		Refunds   []any `json:"refunds"`
		Disputes  []any `json:"payment_disputes"`
	}
	testclient.ParseJSONInto(t, body, &s)
	return fmt.Sprintf("customers=%d intents=%d attempts=%d consents=%d refunds=%d disputes=%d",
		len(s.Customers), len(s.Intents), len(s.Attempts), len(s.Consents), len(s.Refunds), len(s.Disputes))
}
