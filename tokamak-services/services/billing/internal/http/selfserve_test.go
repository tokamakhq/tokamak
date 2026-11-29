package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/domain/money"
)

// TestConfigRouteIsAlwaysMounted: a deployment with no Stripe key still reports
// how it takes cards.
//
// It reports `checkout`, not `elements`, and that is the point: in-page card
// entry cannot be confirmed without a publishable key, so a deployment holding
// none must not advertise a surface it cannot serve. The default follows the
// deployment's capability (see selfServeConfig.cardEntry); an operator who
// declares `elements` without a key gets a boot failure instead.
func TestConfigRouteIsAlwaysMounted(t *testing.T) {
	e := newEnv(t, &fakeStore{}, func(c *Config) {
		c.Stripe.Currency = "USD"
		c.Stripe.SelfServe = loadSelfServeConfig()
	})
	rr := e.call(t, http.MethodGet, "/v1/billing/config", e.gatewayToken(t, "org_00000000000000aa", 0), "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/billing/config = %d: %s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["card_entry"] != "checkout" || body["publishable_key"] != "" ||
		body["currency"] != "USD" || body["receipt_mode"] != "both" {
		t.Fatalf("config = %v", body)
	}
	if rr := e.call(t, http.MethodGet, "/v1/billing/config", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated config = %d, want 401", rr.Code)
	}

	// The same deployment WITH a publishable key advertises in-page entry and
	// publishes the key, which is the one Stripe credential meant for a browser.
	withKey := newEnv(t, &fakeStore{}, func(c *Config) {
		c.Stripe.Currency = "USD"
		c.Stripe.SelfServe = loadSelfServeConfig()
		c.Stripe.SelfServe.PublishableKey = "pk_test_example"
	})
	rr = withKey.call(t, http.MethodGet, "/v1/billing/config",
		withKey.gatewayToken(t, "org_00000000000000aa", 0), "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/billing/config (with key) = %d: %s", rr.Code, rr.Body.String())
	}
	body = map[string]any{}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["card_entry"] != "elements" || body["publishable_key"] != "pk_test_example" {
		t.Fatalf("config with a publishable key = %v", body)
	}
}

// TestSelfServeConfigValidation pins the boot refusals.
func TestSelfServeConfigValidation(t *testing.T) {
	cfg := baseValidConfig()
	cfg.Stripe.SecretKey, cfg.Stripe.Band = "sk_test_abc", "test"
	cfg.Stripe.SelfServe.PublishableKey = "pk_live_abc"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "publishable") {
		t.Fatalf("a live publishable key on the test band must refuse boot, got %v", err)
	}
	cfg.Stripe.SelfServe.PublishableKey = "pk_test_abc"
	if err := cfg.validate(); err != nil {
		t.Fatalf("matching publishable key: %v", err)
	}
	cfg.Stripe.SelfServe.rawCardEntry = "hosted"
	if err := cfg.validate(); err == nil {
		t.Fatal("an unknown card-entry mode must refuse boot")
	}
	cfg.Stripe.SelfServe.rawCardEntry = "checkout"
	cfg.Stripe.SelfServe.rawReceiptMode = "paper"
	if err := cfg.validate(); err == nil {
		t.Fatal("an unknown receipt mode must refuse boot")
	}
}

// TestDepositDTOPublishesReceiptsByMode pins which links each mode publishes,
// and that ours appears only for a SUCCEEDED deposit.
func TestDepositDTOPublishesReceiptsByMode(t *testing.T) {
	now := time.Now().UTC()
	dep := billing.Deposit{
		DepositID: "11111111-1111-1111-1111-111111111111", PaymentStatus: billing.PaymentSucceeded,
		CreditedPrincipal: money.MustParse("25"), CreditedAt: &now,
		Kind: billing.DepositKindElements, ProviderReceiptURL: "https://pay.stripe.test/r/ch_1",
		CardBrand: "visa", CardLast4: "4242",
		Quote: billing.FeeQuote{Currency: "USD", PrincipalMinor: 2500, FeeMinor: 138, GrossMinor: 2638,
			PrincipalAmount: money.MustParse("25"), MinorUnitScale: 2},
	}
	both := depositToDTOWith(dep, billing.ReceiptModeBoth, true)
	if both.ReceiptURL == "" || both.TokamakReceiptURL != "/v1/billing/deposits/"+dep.DepositID+"/receipt" ||
		both.PaymentMethod == nil || both.PaymentMethod.Last4 != "4242" || both.DepositKind != "elements" {
		t.Fatalf("both = %+v", both)
	}
	// MP-14: the Tokamak receipt is published for every settled purchase, in the
	// provider mode too; the mode decides only whether the provider's is shown.
	if s := depositToDTOWith(dep, billing.ReceiptModeProvider, true); s.TokamakReceiptURL == "" || s.ReceiptURL == "" {
		t.Fatalf("provider = %+v", s)
	}
	if s := depositToDTOWith(dep, billing.ReceiptModeProvider, false); s.TokamakReceiptURL == "" || s.ReceiptURL != "" {
		t.Fatalf("provider without a provider receipt = %+v", s)
	}
	if tk := depositToDTOWith(dep, billing.ReceiptModeTokamak, true); tk.ReceiptURL != "" || tk.TokamakReceiptURL == "" {
		t.Fatalf("tokamak = %+v", tk)
	}
	dep.PaymentStatus, dep.CreditedPrincipal = billing.PaymentProcessing, money.Zero
	if p := depositToDTOWith(dep, billing.ReceiptModeBoth, true); p.TokamakReceiptURL != "" {
		t.Fatal("an unsettled deposit must publish no Tokamak receipt")
	}
	// And the receipt view renders the currency-scaled figures.
	dep.PaymentStatus, dep.CreditedPrincipal = billing.PaymentSucceeded, money.MustParse("25")
	view := receiptOf(dep)
	if view.Gross != "26.38" || view.Fee != "1.38" || view.Credited != "25.00" || view.Seller != "Tokamak" {
		t.Fatalf("receipt view = %+v", view)
	}
	var sb strings.Builder
	if err := receiptTemplate.Execute(&sb, view); err != nil {
		t.Fatal(err)
	}
	html := sb.String()
	if !strings.Contains(html, "26.38 USD") || !strings.Contains(html, "4242") || strings.Contains(html, "<script") ||
		strings.Contains(html, "http") && strings.Contains(html, "src=") {
		t.Fatalf("receipt html = %s", html)
	}
}
