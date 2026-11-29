// Package billing_test is the end-to-end suite for the customer-facing money
// path: gateway route policy -> delegation JWT -> billing service -> the Stripe
// stand-in (scripts/dev/fakestripe) -> signed webhook -> inbox drain -> ledger.
//
// It is the Go form of scripts/dev/payment-flows.sh flows 3–5, written so CI
// can run it. Unlike the shell walk it asserts DELTAS, not absolute balances,
// so it can run repeatedly against the same wallet.
//
// Requirements (skipped otherwise, loudly):
//   - a running stack with compose.billing-dev.yml (billing has a test-band key
//     pointed at fakestripe); TEST_GATEWAY_URL (default http://localhost:8080)
//   - a session credential: TEST_ACCESS_TOKEN, or preview auth (the shared
//     testclient falls back to POST /auth/preview-login when no token is set)
//   - TEST_FAKESTRIPE_URL (default http://localhost:12111), reachable from the
//     test process — the pay/cancel control calls go straight to it
//
// The webhook path is store-then-drain (B3), so every money assertion polls.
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

const (
	pollTimeout = 45 * time.Second
	pollEvery   = 500 * time.Millisecond
	// The inbox drain interval is 10s by default; a redelivery that WOULD
	// double-credit lands within one interval. Wait longer than that.
	drainSettle = 15 * time.Second
)

type purchaseBounds struct {
	FeeRateNumerator   int64  `json:"fee_rate_numerator"`
	FeeRateDenominator int64  `json:"fee_rate_denominator"`
	MinFeeMinor        int64  `json:"min_fee_minor"`
	MinPrincipalMinor  int64  `json:"min_principal_minor"`
	MaxPrincipalMinor  int64  `json:"max_principal_minor"`
	MinorUnitScale     int    `json:"minor_unit_scale"`
	RoundingMode       string `json:"rounding_mode"`
}

type credits struct {
	LedgerBalance   string          `json:"ledger_balance"`
	Available       string          `json:"available"`
	Reserved        string          `json:"reserved"`
	OutstandingDebt string          `json:"outstanding_debt"`
	ActivationState string          `json:"activation_state"`
	Frozen          bool            `json:"frozen"`
	Currency        string          `json:"currency"`
	Purchase        *purchaseBounds `json:"purchase"`
}

type quote struct {
	Currency       string `json:"currency"`
	Principal      string `json:"principal"`
	Fee            string `json:"fee"`
	Gross          string `json:"gross"`
	PrincipalMinor int64  `json:"principal_minor"`
	FeeMinor       int64  `json:"fee_minor"`
	GrossMinor     int64  `json:"gross_minor"`
}

type depositCreated struct {
	DepositID         string `json:"deposit_id"`
	CheckoutSessionID string `json:"checkout_session_id"`
	CheckoutURL       string `json:"checkout_url"`
	Quote             quote  `json:"quote"`
	// Elements mode: the deposit is anchored on a PaymentIntent the browser
	// confirms with the publishable key, and there is no hosted URL to send it to.
	DepositKind     string `json:"deposit_kind"`
	PaymentIntentID string `json:"payment_intent_id"`
	ClientSecret    string `json:"client_secret"`
	RequiresAction  bool   `json:"requires_action"`
}

type deposit struct {
	DepositID             string     `json:"deposit_id"`
	Status                string     `json:"status"`
	PaymentStatus         string     `json:"payment_status"`
	CreditedPrincipal     string     `json:"credited_principal"`
	GrantID               string     `json:"grant_id"`
	CreditRefundableUntil *time.Time `json:"credit_refundable_until"`
	CheckoutSessionID     string     `json:"checkout_session_id"`
	Quote                 quote      `json:"quote"`
}

type depositPage struct {
	Deposits []deposit `json:"deposits"`
}

func fakeStripeURL() string {
	if v := os.Getenv("TEST_FAKESTRIPE_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:12111"
}

// skipUnlessDepositSurface skips when the deposit routes are not mounted. They
// are registered only when billing holds a Stripe key (presence gates
// mounting), so a 404 here means "plain stack, no compose.billing-dev.yml" and
// not a bug.
func skipUnlessDepositSurface(t *testing.T) {
	t.Helper()
	testclient.SkipIfNoAuth(t)
	resp, body := testclient.Get(t, "/v1/billing/deposits?limit=1")
	if resp.StatusCode == http.StatusNotFound {
		t.Skip("deposit surface not mounted (no TOKAMAK_BILLING_STRIPE_SECRET_KEY) — run the stack with compose.billing-dev.yml")
	}
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	if _, err := testclient.HTTPClient.Get(fakeStripeURL() + "/healthz"); err != nil {
		t.Skipf("fakestripe not reachable at %s: %v", fakeStripeURL(), err)
	}
}

func readCredits(t *testing.T) (credits, *http.Response) {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/credits")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var c credits
	testclient.ParseJSONInto(t, body, &c)
	return c, resp
}

func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(s)
	require.Truef(t, ok, "not a decimal string: %q", s)
	return r
}

func ratMinor(minor int64, scale int) *big.Rat {
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	return new(big.Rat).SetFrac(big.NewInt(minor), den)
}

// awaitAvailable polls the balance until pred holds or the timeout passes.
func awaitAvailable(t *testing.T, label string, pred func(v *big.Rat) bool) *big.Rat {
	t.Helper()
	deadline := time.Now().Add(pollTimeout)
	var last *big.Rat
	for time.Now().Before(deadline) {
		c, _ := readCredits(t)
		last = rat(t, c.Available)
		if pred(last) {
			return last
		}
		time.Sleep(pollEvery)
	}
	t.Fatalf("%s: available stayed %s after %s", label, last.FloatString(12), pollTimeout)
	return nil
}

// createDeposit buys credit through the HOSTED CHECKOUT surface, and says so
// explicitly rather than relying on the deployment's default card entry. That
// default follows the deployment's capability — a stack holding a publishable
// key defaults to Elements — so a test that omitted the mode would exercise
// whichever surface the stack happened to be configured for, and would silently
// stop testing the hosted leg the day someone set a key. Elements has its own
// coverage in elements_test.go.
func createDeposit(t *testing.T, amount, key string) (*http.Response, depositCreated) {
	t.Helper()
	return createDepositIn(t, amount, key, "checkout", nil)
}

// createDepositIn buys credit through the named surface. `extra` carries the
// per-mode fields (a saved card's payment_method_id, save_payment_method).
func createDepositIn(t *testing.T, amount, key, mode string, extra map[string]any) (*http.Response, depositCreated) {
	t.Helper()
	req := map[string]any{
		"amount": amount, "currency": "USD", "client_operation_key": key,
	}
	if mode != "" {
		req["mode"] = mode
	}
	for k, v := range extra {
		req[k] = v
	}
	resp, body := testclient.Post(t, "/v1/billing/deposits", req)
	var out depositCreated
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		testclient.ParseJSONInto(t, body, &out)
	} else {
		t.Fatalf("create deposit (%s): %d %s", mode, resp.StatusCode, body)
	}
	return resp, out
}

func readDeposit(t *testing.T, id string) deposit {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/billing/deposits/"+id)
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var d deposit
	testclient.ParseJSONInto(t, body, &d)
	return d
}

// control drives fakestripe's control surface and returns its JSON answer.
func control(t *testing.T, path string) map[string]any {
	t.Helper()
	resp, body := testclient.Do(t, http.MethodPost, fakeStripeURL()+path, nil, "-")
	require.Equalf(t, http.StatusOK, resp.StatusCode, "fakestripe %s: %s", path, body)
	return testclient.ParseJSON(t, body)
}

func opKey(prefix string) string {
	return fmt.Sprintf("%s%s-%d", testclient.TestRunID, prefix, time.Now().UnixNano())
}

// ── The balance surface ────────────────────────────────────────────────────

func TestCreditsSurfaceAnswersWithAttribution(t *testing.T) {
	testclient.SkipIfNoAuth(t)
	c, resp := readCredits(t)
	require.NotEmpty(t, c.Available, "available")
	require.NotEmpty(t, c.LedgerBalance, "ledger_balance")
	require.NotEmpty(t, c.Currency, "currency (D2 publishes it)")
	require.GreaterOrEqual(t, rat(t, c.Available).Sign(), 0, "available is never negative")
	// D2 stack note 10: the gateway names the acting organization on every
	// authenticated billing response, so a client can fail closed on mismatch.
	require.NotEmpty(t, resp.Header.Get("X-Tokamak-Organization-Id"),
		"X-Tokamak-Organization-Id missing on an authenticated /v1/billing response")
	// available = max(0, ledger - reserved), computed on read (never stored).
	want := new(big.Rat).Sub(rat(t, c.LedgerBalance), rat(t, c.Reserved))
	if want.Sign() < 0 {
		want.SetInt64(0)
	}
	require.Equal(t, 0, want.Cmp(rat(t, c.Available)), "available != max(0, ledger - reserved)")
}

func TestPingIsolatesTheAuthChain(t *testing.T) {
	testclient.SkipIfNoAuth(t)
	resp, body := testclient.Get(t, "/v1/billing/ping")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	anon, body := testclient.DoWithToken(t, http.MethodGet, "/v1/billing/ping", nil, "-")
	require.Equalf(t, http.StatusUnauthorized, anon.StatusCode, "anonymous ping: %s", body)
}

// ── The purchase ───────────────────────────────────────────────────────────

func TestDepositQuoteMatchesThePublishedFeeSchedule(t *testing.T) {
	skipUnlessDepositSurface(t)
	c, _ := readCredits(t)
	require.NotNil(t, c.Purchase, "credits carries no `purchase` block — no fee schedule covers %s", c.Currency)
	require.Equal(t, "half_up", c.Purchase.RoundingMode, "the launch schedule rounds half-up")

	resp, dep := createDeposit(t, "25.00", opKey("quote"))
	require.Equal(t, http.StatusCreated, resp.StatusCode, "first create is 201")
	require.NotEmpty(t, dep.DepositID)
	require.NotEmpty(t, dep.CheckoutSessionID)
	require.NotEmpty(t, dep.CheckoutURL, "the client needs somewhere to send the browser")

	// fee = max(round_half_up(principal * num/den), min_fee), in minor units,
	// and the customer pays principal + fee. This is the arithmetic the web
	// form reproduces from the same published rational, so it is pinned here
	// against the service's own quote.
	scale := c.Purchase.MinorUnitScale
	// 25 major units in minor units, for whatever scale the schedule publishes.
	principalMinor := new(big.Int).Mul(big.NewInt(25),
		new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)).Int64()
	feeExact := new(big.Rat).SetFrac(
		big.NewInt(principalMinor*c.Purchase.FeeRateNumerator),
		big.NewInt(c.Purchase.FeeRateDenominator))
	// half-up: floor(x + 1/2)
	half := new(big.Rat).Add(feeExact, big.NewRat(1, 2))
	feeMinor := new(big.Int).Quo(half.Num(), half.Denom()).Int64()
	if feeMinor < c.Purchase.MinFeeMinor {
		feeMinor = c.Purchase.MinFeeMinor
	}
	require.Equal(t, 0, ratMinor(principalMinor, scale).Cmp(rat(t, dep.Quote.Principal)), "quote.principal")
	require.Equal(t, 0, ratMinor(feeMinor, scale).Cmp(rat(t, dep.Quote.Fee)),
		"quote.fee %s != expected %s from the published schedule", dep.Quote.Fee, ratMinor(feeMinor, scale).FloatString(scale))
	wantGross := new(big.Rat).Add(rat(t, dep.Quote.Principal), rat(t, dep.Quote.Fee))
	require.Equal(t, 0, wantGross.Cmp(rat(t, dep.Quote.Gross)), "gross is principal + fee, fee charged ON TOP")
}

func TestSameClientOperationKeyReplaysTheSameDeposit(t *testing.T) {
	skipUnlessDepositSurface(t)
	key := opKey("replay")
	first, a := createDeposit(t, "25.00", key)
	require.Equal(t, http.StatusCreated, first.StatusCode)
	second, b := createDeposit(t, "25.00", key)
	require.Equal(t, http.StatusOK, second.StatusCode, "a replay is 200, not 201: nothing was created")
	require.Equal(t, a.DepositID, b.DepositID, "the same key must not mint a second purchase")
	require.Equal(t, a.CheckoutSessionID, b.CheckoutSessionID)
}

func TestPaymentCreditsThePrincipalExactlyOnce(t *testing.T) {
	skipUnlessDepositSurface(t)
	before, _ := readCredits(t)
	start := rat(t, before.Available)

	_, dep := createDeposit(t, "25.00", opKey("pay"))
	principal := rat(t, dep.Quote.Principal)
	want := new(big.Rat).Add(start, principal)

	// FLOW 4: the provider says paid; the webhook is verified and STORED, not
	// applied inline; the drain credits the principal, never the gross.
	res := control(t, "/_control/pay?session="+dep.CheckoutSessionID)
	require.EqualValues(t, 200, res["webhook_status"], "the Stripe-Signature must verify: %v", res)
	require.Contains(t, fmt.Sprint(res["webhook_body"]), `"stored":true`, "B3 store-and-drain: the event is stored, not applied inline")

	awaitAvailable(t, "the drain credited the principal exactly", func(v *big.Rat) bool { return v.Cmp(want) == 0 })

	// FLOW 4b: redelivering the same event must not credit twice. Wait past a
	// full drain interval, because a second credit WOULD land inside one.
	control(t, "/_control/pay?session="+dep.CheckoutSessionID)
	time.Sleep(drainSettle)
	after, _ := readCredits(t)
	require.Equal(t, 0, want.Cmp(rat(t, after.Available)),
		"DOUBLE CREDIT across redelivery: %s -> %s", want.FloatString(12), after.Available)

	// FLOW 5: the deposit reads back terminal with its grant and refund window.
	d := readDeposit(t, dep.DepositID)
	require.Equal(t, "SUCCEEDED", d.PaymentStatus)
	require.Equal(t, 0, principal.Cmp(rat(t, d.CreditedPrincipal)), "credited_principal is the principal, not the gross")
	require.NotEmpty(t, d.GrantID, "the credit is a GRANT (a lot), not a scalar balance")
	require.NotNil(t, d.CreditRefundableUntil, "the refund window is recorded on the deposit")

	// D2: the caller-facing history lists it.
	resp, body := testclient.Get(t, "/v1/billing/deposits?limit=50")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var page depositPage
	testclient.ParseJSONInto(t, body, &page)
	found := false
	for _, row := range page.Deposits {
		if row.DepositID == dep.DepositID {
			found = true
		}
	}
	require.True(t, found, "the purchase is missing from GET /v1/billing/deposits")
}

// ── The browser leg (fakestripe's /pay page) ───────────────────────────────

func TestBrowserPayPageCompletesTheCheckoutReturnLeg(t *testing.T) {
	skipUnlessDepositSurface(t)
	before, _ := readCredits(t)
	_, dep := createDeposit(t, "10.00", opKey("browser"))
	want := new(big.Rat).Add(rat(t, before.Available), rat(t, dep.Quote.Principal))

	// The web app follows checkout_url. With the fake, that is its /pay page.
	require.Contains(t, dep.CheckoutURL, "/pay/"+dep.CheckoutSessionID, "checkout_url points at the fake's pay page")
	page, body := testclient.Do(t, http.MethodGet, dep.CheckoutURL, nil, "-")
	testclient.RequireStatus(t, page, http.StatusOK, body)
	require.Contains(t, string(body), `id="fakestripe-pay"`)

	// Pressing Pay delivers the signed webhook first, then redirects the browser
	// to the success leg the SERVICE minted (never a client-supplied URL).
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 30 * time.Second}
	req, err := http.NewRequest(http.MethodPost, dep.CheckoutURL+"/confirm", nil)
	require.NoError(t, err)
	resp, err := noRedirect.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	loc := resp.Header.Get("Location")
	require.Contains(t, loc, "/v1/billing/checkout/success/"+dep.DepositID, "redirects to the service-minted success leg")

	// The success leg is PUBLIC at the gateway (a capability, not a session):
	// it answers without a bearer, and either forwards to the web app
	// (CHECKOUT_APP_RETURN_URL set) or renders the outcome as JSON.
	req, err = http.NewRequest(http.MethodGet, loc, nil)
	require.NoError(t, err)
	cb, err := noRedirect.Do(req)
	require.NoError(t, err)
	cb.Body.Close()
	require.Contains(t, []int{http.StatusOK, http.StatusSeeOther}, cb.StatusCode, "checkout success leg")
	if cb.StatusCode == http.StatusSeeOther {
		require.Contains(t, cb.Header.Get("Location"), "deposit="+dep.DepositID, "the app return URL carries the deposit id to adopt")
	}

	awaitAvailable(t, "the browser-paid deposit credited", func(v *big.Rat) bool { return v.Cmp(want) == 0 })
}

func TestCancelledCheckoutCreditsNothing(t *testing.T) {
	skipUnlessDepositSurface(t)
	before, _ := readCredits(t)
	_, dep := createDeposit(t, "10.00", opKey("cancel"))

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 30 * time.Second}
	req, err := http.NewRequest(http.MethodPost, dep.CheckoutURL+"/cancel", nil)
	require.NoError(t, err)
	resp, err := noRedirect.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Location"), "/v1/billing/checkout/cancel/"+dep.DepositID)

	// The cancel leg reads no state and mutates nothing; give the drain a
	// chance to prove nothing arrived for it to apply.
	time.Sleep(drainSettle)
	after, _ := readCredits(t)
	require.Equal(t, before.Available, after.Available, "a cancelled session must not move the balance")
	d := readDeposit(t, dep.DepositID)
	require.NotEqual(t, "SUCCEEDED", d.PaymentStatus, "an unpaid deposit is not SUCCEEDED")
	require.Equal(t, "0.000000000000", d.CreditedPrincipal)
}

// ── Authorization shape ────────────────────────────────────────────────────

func TestDepositMutationNeedsASession(t *testing.T) {
	skipUnlessDepositSurface(t)
	resp, body := testclient.DoWithToken(t, http.MethodPost, "/v1/billing/deposits",
		map[string]string{"amount": "25.00", "currency": "USD", "client_operation_key": opKey("anon")}, "-")
	require.Equalf(t, http.StatusUnauthorized, resp.StatusCode, "anonymous purchase: %s", body)
}

func TestForeignDepositIs404NotForbidden(t *testing.T) {
	skipUnlessDepositSurface(t)
	// A UUID nobody owns. 404, never 403: a 403 would confirm the existence of
	// another tenant's purchase.
	resp, body := testclient.Get(t, "/v1/billing/deposits/00000000-0000-4000-8000-000000000000")
	require.Equalf(t, http.StatusNotFound, resp.StatusCode, "foreign deposit: %s", body)
	// The body is the protocol envelope, not a hint about whose deposit it was.
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "404 body is the JSON envelope: %s", body)
	require.NotEmpty(t, env.Error.Code, "the 404 names a code")
}
