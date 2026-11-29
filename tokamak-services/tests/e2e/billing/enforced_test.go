package billing_test

// The pay-as-you-go half: an ENFORCED wallet with no credit is refused 402
// insufficient_credit BEFORE any provider is contacted, the envelope points at
// the balance and the top-up routes, and after a purchase the same request is
// admitted and settles against the balance.
//
// Needs, beyond the deposit surface:
//   - TEST_BILLING_URL          billing's published port (default http://localhost:8093)
//   - TEST_BILLING_OPS_TOKEN    an entry of TOKAMAK_BILLING_OPS_TOKENS, to move the
//                               wallet to ENFORCED through the ops verb
//   - TEST_BILLING_PAID_MODEL   a PRICED model routed to a reachable upstream
//                               (default "openai/usagestub-mini": compose.billing-dev.yml
//                               runs the stub, `make billing-dev-seed-provider` prices it)
//   - core at TOKAMAK_BILLING_MODE=AUTHORITY (the dev override does this)
//
// The wallet is moved to ENFORCED for the duration of the test and back to its
// previous state afterwards, so the rest of the suite (and the developer's
// stack) keeps the activation it had.

import (
	"encoding/json"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokamakhq/tokamak/tests/e2e/internal/testclient"
	"github.com/stretchr/testify/require"
)

func billingURL() string {
	if v := os.Getenv("TEST_BILLING_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:8093"
}

func paidModel() string {
	if v := os.Getenv("TEST_BILLING_PAID_MODEL"); v != "" {
		return v
	}
	return "openai/usagestub-mini"
}

// setActivation drives the E1 ops verb. It is the only place the suite talks
// to billing directly (the ops surface is not behind the gateway by design).
func setActivation(t *testing.T, subject, state string) map[string]any {
	t.Helper()
	tok := os.Getenv("TEST_BILLING_OPS_TOKEN")
	if tok == "" {
		t.Skip("TEST_BILLING_OPS_TOKEN not set; cannot move the wallet's activation state")
	}
	resp, body := testclient.Do(t, http.MethodPost,
		billingURL()+"/internal/v1/ops/wallets/"+subject+"/activation",
		map[string]any{"state": state, "reason": "e2e: " + t.Name(), "force": true}, tok)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "activation %s: %s", state, body)
	return testclient.ParseJSON(t, body)
}

// billingSubject reads the caller's subject id from the deposit list's
// X-Tokamak-Organization-Id sibling: the credits response does not name it, but
// /v1/me/organizations does (public_id of the active org).
func billingSubject(t *testing.T) string {
	t.Helper()
	resp, body := testclient.Get(t, "/v1/me/organizations")
	testclient.RequireStatus(t, resp, http.StatusOK, body)
	var out struct {
		Data []struct {
			ID       int64  `json:"id"`
			PublicID string `json:"public_id"`
			Active   bool   `json:"active"`
		} `json:"data"`
	}
	testclient.ParseJSONInto(t, body, &out)
	require.NotEmpty(t, out.Data, "the caller belongs to no organization")
	// Mirror the gateway's own fallback: the active row, else the first.
	for _, o := range out.Data {
		if o.Active {
			return o.PublicID
		}
	}
	return out.Data[0].PublicID
}

func chat(t *testing.T, model string) (*http.Response, []byte) {
	t.Helper()
	return testclient.Post(t, "/v1/chat/completions", map[string]any{
		"model":      model,
		"max_tokens": 16,
		"messages":   []map[string]string{{"role": "user", "content": "say hi"}},
	})
}

func TestEnforcedEmptyWalletIs402ThenPaysAfterTopUp(t *testing.T) {
	skipUnlessDepositSurface(t)
	if os.Getenv("TEST_BILLING_OPS_TOKEN") == "" {
		t.Skip("TEST_BILLING_OPS_TOKEN not set")
	}
	subject := billingSubject(t)

	c, _ := readCredits(t)
	previous := c.ActivationState
	if previous == "" {
		previous = "DISABLED"
	}
	// An empty wallet is what the refusal is about; a funded developer wallet
	// would make this test pass by accident. Refuse to run rather than drain it.
	if rat(t, c.Available).Sign() != 0 {
		t.Skipf("wallet holds %s; this test needs an empty wallet (run make billing-dev-reset)", c.Available)
	}
	setActivation(t, subject, "ENFORCED")
	t.Cleanup(func() { setActivation(t, subject, previous) })

	// Core caches the activation entry for up to the lease TTL (30s); poll until
	// the refusal is the enforced one rather than sleeping a fixed interval.
	var resp *http.Response
	var body []byte
	deadline := time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) {
		resp, body = chat(t, paidModel())
		if resp.StatusCode == http.StatusPaymentRequired {
			break
		}
		time.Sleep(pollEvery)
	}
	require.Equalf(t, http.StatusPaymentRequired, resp.StatusCode,
		"an ENFORCED wallet with no credit must answer 402: %s", body)

	// AZ-30: one envelope across dialects, balance_url/top_up_url ONLY on 402.
	var env struct {
		Error   any `json:"error"`
		Billing struct {
			Code       string `json:"code"`
			Retryable  bool   `json:"retryable"`
			BalanceURL string `json:"balance_url"`
			TopUpURL   string `json:"top_up_url"`
		} `json:"billing"`
		Code       string `json:"code"`
		BalanceURL string `json:"balance_url"`
		TopUpURL   string `json:"top_up_url"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "402 body is JSON: %s", body)
	code := env.Billing.Code
	if code == "" {
		code = env.Code
	}
	require.Equal(t, "insufficient_credit", code, "402 code: %s", body)
	balanceURL, topUpURL := env.Billing.BalanceURL, env.Billing.TopUpURL
	if balanceURL == "" {
		balanceURL, topUpURL = env.BalanceURL, env.TopUpURL
	}
	require.Equal(t, "/v1/billing/credits", balanceURL, "the balance pointer names a route that exists")
	require.Equal(t, "/v1/billing/deposits", topUpURL, "the top-up pointer names a route that exists")

	// Top up through the same path a customer uses, then the same request is
	// admitted. The upstream answer itself is the stub's business; what this
	// pins is that admission moved from 402 to "not a billing refusal".
	_, dep := createDeposit(t, "10.00", opKey("enforced"))
	control(t, "/_control/pay?session="+dep.CheckoutSessionID)
	principal := rat(t, dep.Quote.Principal)
	awaitAvailable(t, "top-up credited", func(v *big.Rat) bool { return v.Cmp(principal) >= 0 })

	deadline = time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) {
		resp, body = chat(t, paidModel())
		if resp.StatusCode != http.StatusPaymentRequired && resp.StatusCode != http.StatusServiceUnavailable {
			break
		}
		time.Sleep(pollEvery)
	}
	require.NotEqualf(t, http.StatusPaymentRequired, resp.StatusCode, "still 402 after the top-up: %s", body)
	require.NotEqualf(t, http.StatusServiceUnavailable, resp.StatusCode, "billing_unavailable after the top-up: %s", body)
	require.Equalf(t, http.StatusOK, resp.StatusCode, "paid model with credit: %s", body)

	// AT-30, as the forward-only routes honour it: the response is the provider's
	// byte for byte — no cost member is merged into it — and the charge is
	// reachable through the X-Tokamak-Execution-Id header and GET /v1/generation.
	// What is pinned here is the header and the ledger, not a body edit.
	require.NotEmpty(t, resp.Header.Get("X-Tokamak-Execution-Id"),
		"the forwarded response names its execution id, which is how a caller reaches the charge")
	deadline = time.Now().Add(pollTimeout)
	for time.Now().Before(deadline) {
		after, _ := readCredits(t)
		if rat(t, after.Available).Cmp(principal) < 0 {
			return
		}
		time.Sleep(pollEvery)
	}
	after, _ := readCredits(t)
	t.Fatalf("the settled charge never reduced available: still %s", after.Available)
}
