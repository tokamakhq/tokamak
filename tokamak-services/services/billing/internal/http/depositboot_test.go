package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokamak/billing/internal/domain/billing"
	"tokamak/billing/internal/infrastructure/stripegw"
)

// baseValidConfig is a configuration that passes validate() with no Stripe
// credential, so each test below can add exactly the one thing it is about.
func baseValidConfig() Config {
	return Config{
		DBDSN:     "postgres://user:pass@localhost:5432/db?sslmode=disable",
		DBSchema:  "tokamak_billing",
		Retention: billing.DefaultRetentionPolicy(),
		Status:    billing.DefaultStatusPolicy(),
		// MP-5: the default provider is REQUIRED whenever a key is configured; the
		// fixtures below that set one boot on Stripe.
		Stripe: stripeConfig{SelfServe: selfServeConfig{DefaultProvider: "stripe"}},
	}
}

// TestDefaultProviderIsRequiredWithAKey pins MP-5's boot refusal: a configured
// payment credential with no declared default provider does not boot, and a
// default naming an unconfigured provider does not either. From the environment
// the first case cannot arise, because LoadConfig drops the credential (see
// TestUnsetDefaultProviderTurnsPaymentsOff); a Config built in code still can.
func TestDefaultProviderIsRequiredWithAKey(t *testing.T) {
	cfg := baseValidConfig()
	cfg.Stripe.SecretKey, cfg.Stripe.Band = "sk_test_abc", "test"
	cfg.Stripe.SelfServe.DefaultProvider = ""
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER is required") {
		t.Fatalf("a key with no default provider must refuse boot, got %v", err)
	}
	cfg.Stripe.SelfServe.DefaultProvider = "airwallex"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("a default naming an unconfigured provider must refuse boot, got %v", err)
	}
	cfg.Stripe.SelfServe.DefaultProvider = "paypal"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "must be") {
		t.Fatalf("an unknown provider name must refuse boot, got %v", err)
	}
	// No key, no default: a deployment that sells no credit needs no provider.
	cfg = baseValidConfig()
	cfg.Stripe.SelfServe.DefaultProvider = ""
	if err := cfg.validate(); err != nil {
		t.Fatalf("no key and no default must boot: %v", err)
	}
}

// TestUnsetDefaultProviderTurnsPaymentsOff pins the payments switch. Production
// loads its secret item whole, so a live key staged there reaches the process
// while the deployment is still on the test band; with no default provider that
// key must neither mount the deposit surface nor refuse boot.
func TestUnsetDefaultProviderTurnsPaymentsOff(t *testing.T) {
	t.Setenv("TOKAMAK_BILLING_DB_DSN", "postgres://user:pass@localhost:5432/db?sslmode=disable")
	t.Setenv("TOKAMAK_BILLING_DEPLOYMENT_BAND", "test")
	t.Setenv("TOKAMAK_BILLING_STRIPE_SECRET_KEY", "sk_live_abc")
	t.Setenv("TOKAMAK_BILLING_STRIPE_WEBHOOK_SECRET", "whsec_abc")
	t.Setenv("TOKAMAK_BILLING_STRIPE_PUBLISHABLE_KEY", "pk_live_abc")
	t.Setenv("TOKAMAK_BILLING_AIRWALLEX_CLIENT_ID", "cid")
	t.Setenv("TOKAMAK_BILLING_AIRWALLEX_API_KEY", "key")
	t.Setenv("TOKAMAK_BILLING_AIRWALLEX_WEBHOOK_SECRET", "awx_whsec")
	t.Setenv("TOKAMAK_BILLING_AIRWALLEX_ENV", "prod")

	t.Setenv("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER", " ")
	cfg := LoadConfig()
	if cfg.paymentsEnabled() || cfg.Stripe.WebhookSecret != "" || cfg.Stripe.SelfServe.PublishableKey != "" ||
		cfg.Airwallex.WebhookSecret != "" {
		t.Fatalf("an unset default provider must drop every payment credential, got %+v / %+v", cfg.Stripe, cfg.Airwallex)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("payments-off must boot on the test band whatever keys are present: %v", err)
	}

	t.Setenv("TOKAMAK_BILLING_DEFAULT_PAYMENT_PROVIDER", "stripe")
	cfg = LoadConfig()
	if !cfg.Stripe.Enabled() || !cfg.Airwallex.Enabled() || cfg.Stripe.SelfServe.PublishableKey == "" {
		t.Fatal("a named default provider must keep the credentials")
	}
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "real customers") {
		t.Fatalf("once payments are on, a live key on the test band must still refuse boot, got %v", err)
	}
}

// TestBandMismatchRefusesBootAtConfigValidation is plan §5 B3's boot gate, at
// the level that actually stops the process.
//
// The donor could only check this per-request, because its key lived in an
// encrypted database column unreadable before the DB was up — so a mismatched
// deployment booted healthy and failed at the first payment. Our key is
// env-provided, so the check happens before the process serves anything.
func TestBandMismatchRefusesBootAtConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		key     string
		band    string
		wantErr string
	}{
		{"live band with a test key", "sk_test_abc", "live", "does not exist"},
		{"test band with a live key", "sk_live_abc", "test", "real customers"},
		{"a key with no declared band", "sk_live_abc", "", "has no default"},
		{"a key with an unknown band", "sk_live_abc", "staging", "has no default"},
		{"a key whose band cannot be read", "definitely-not-a-stripe-key", "live", "refusing to guess"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseValidConfig()
			cfg.Stripe.SecretKey = tc.key
			cfg.Stripe.Band = tc.band
			err := cfg.validate()
			if err == nil {
				t.Fatal("expected the configuration to be refused")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error should mention %q, got: %v", tc.wantErr, err)
			}
		})
	}

	// The matching pairs boot.
	for _, pair := range [][2]string{{"sk_test_abc", "test"}, {"sk_live_abc", "live"},
		{"rk_test_abc", "test"}, {"rk_live_abc", "live"}} {
		cfg := baseValidConfig()
		cfg.Stripe.SecretKey, cfg.Stripe.Band = pair[0], pair[1]
		if err := cfg.validate(); err != nil {
			t.Errorf("%s + %s band must boot: %v", pair[0], pair[1], err)
		}
	}
}

// TestNoStripeKeyIsNotABootFailure pins the first of three DIFFERENT
// fail-closed shapes.
//
// A deployment with no Stripe credential still serves credits and the money API;
// it simply cannot sell credit. Treating a missing key as fatal would make
// billing unbootable in every environment that has not been given one — which
// is every environment before the first Stripe account exists.
func TestNoStripeKeyIsNotABootFailure(t *testing.T) {
	cfg := baseValidConfig()
	if err := cfg.validate(); err != nil {
		t.Fatalf("a deployment with no Stripe key must boot: %v", err)
	}
	if cfg.Stripe.Enabled() {
		t.Error("an empty secret key must not report the deposit surface as enabled")
	}
	// And an undeclared band with no key is fine, because there is nothing to
	// disagree with.
	cfg.Stripe.Band = ""
	if err := cfg.validate(); err != nil {
		t.Fatalf("no key and no band must boot: %v", err)
	}
}

// TestDepositRoutesAreNotMountedWithoutStripe pins the second fail-closed shape:
// no credential, no routes. A 404 is the truth — the surface does not exist —
// whereas a mounted route over a nil provider would be a 500.
func TestDepositRoutesAreNotMountedWithoutStripe(t *testing.T) {
	jwksURL, priv := jwksFixture(t)
	cfg := baseValidConfig()
	cfg.DelegationJWKSURL = jwksURL
	cfg.DelegationAudience = "tokamak-billing"
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")

	router, err := NewRouterWithDeposits(context.Background(), cfg, nil, nil)
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	token := mintToken(t, priv, "tokamak-billing", "billing-access")

	for _, path := range []string{
		"/v1/billing/deposits",
		"/v1/billing/webhooks/stripe",
		"/v1/billing/checkout/success/abc",
		"/v1/billing/checkout/cancel/abc",
		"/internal/v1/ops/inbox",
		"/internal/v1/ops/deposits",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			req := httptest.NewRequest(method, path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 404/405: the surface must not exist without a credential",
					method, path, w.Code)
			}
		}
	}
	// The B2 surface is unaffected: a deployment that cannot sell credit can
	// still report it.
	req := httptest.NewRequest(http.MethodGet, "/v1/billing/ping", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("/v1/billing/ping = %d, want 200: B2's surface must survive", w.Code)
	}
}

// TestWebhookSecretPresenceGatesTheMount pins the third fail-closed shape.
//
// An endpoint that cannot verify a signature is not a degraded endpoint — it
// accepts forged payment notifications. So a missing secret removes the route
// while the rest of the deposit surface keeps working, which is the same shape
// B1 chose for a missing JWKS URL.
func TestWebhookSecretPresenceGatesTheMount(t *testing.T) {
	// The wiring is built through webhookAPIs over a one-member registry rather
	// than through buildDeposits, because buildDeposits needs a live store. What
	// is under test is the MOUNT condition: an adapter with no signing secret
	// gets no route (MP-12).
	for _, tc := range []struct {
		name        string
		secret      string
		wantMounted bool
	}{
		{"no secret", "", false},
		{"whitespace secret", "   ", false},
		{"a real secret", "whsec_abc", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw, err := stripegw.New(stripegw.Config{SecretKey: "sk_test_abc", WebhookSecret: tc.secret, Band: stripegw.BandTest})
			if err != nil {
				t.Fatal(err)
			}
			registry, err := billing.NewProviderRegistry(billing.ProviderStripe, gw)
			if err != nil {
				t.Fatal(err)
			}
			hooks := webhookAPIs(nil, registry)
			if (len(hooks) == 1) != tc.wantMounted {
				t.Fatalf("webhook wiring present = %v, want %v", len(hooks) == 1, tc.wantMounted)
			}
			if tc.wantMounted && hooks[0].Path() != "/v1/billing/webhooks/stripe" {
				t.Fatalf("path = %s", hooks[0].Path())
			}
		})
	}
}

// TestOpsSurfaceRequiresItsOwnToken pins that the ops credential is SEPARATE.
//
// The internal money API's token must not open the ops surface and vice versa.
// The reason servicetoken.go gives for the first split applies harder here:
// these three verbs list what is broken, re-trigger an effect and declare a
// payment closed.
func TestOpsSurfaceRequiresItsOwnToken(t *testing.T) {
	const (
		moneyToken = "money-api-token-0000000000000000000000"
		opsToken   = "ops-api-token-00000000000000000000000000"
	)
	cfg := baseValidConfig()
	cfg.InternalServiceTokens = moneyToken
	cfg.OpsServiceTokens = opsToken
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"

	router, err := NewRouterWithDeposits(context.Background(), cfg, nil,
		&depositWiring{api: &DepositAPI{}, ops: &OpsAPI{}})
	if err != nil {
		t.Fatalf("build router: %v", err)
	}

	call := func(path, token string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w.Code
	}
	// The money token must NOT open the ops surface.
	if got := call("/internal/v1/ops/inbox", moneyToken); got != http.StatusUnauthorized {
		t.Errorf("ops/inbox with the money token = %d, want 401", got)
	}
	// No token at all is 401, never a 200.
	if got := call("/internal/v1/ops/inbox", ""); got != http.StatusUnauthorized {
		t.Errorf("ops/inbox with no token = %d, want 401", got)
	}
	// The ops token reaches the handler.
	//
	// The store is nil here, so the handler faults and gin's Recovery middleware
	// (installed by serviceruntime.NewRouter) turns that into a 500. The
	// assertion is therefore that the response is a 500 and NOT a 401: the
	// credential was accepted and the request got as far as the handler.
	//
	// Asserting 500 explicitly rather than "not 401" matters. An earlier version
	// wrapped this in `recover()` on the belief that the panic escaped
	// ServeHTTP — with Recovery installed it never does, so the deferred recover
	// swallowed nothing, and had the token been REJECTED the test would still
	// have passed on the 401 never reaching the assertion.
	if got := call("/internal/v1/ops/inbox", opsToken); got != http.StatusInternalServerError {
		t.Errorf("ops/inbox with the ops token = %d, want 500 (authenticated, then faulted on the "+
			"nil store); a 401 means the credential was rejected", got)
	}
}

// TestOpsSurfaceIsUnmountedWithoutItsToken pins that an unconfigured ops
// credential removes the routes rather than opening them.
func TestOpsSurfaceIsUnmountedWithoutItsToken(t *testing.T) {
	cfg := baseValidConfig()
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"
	// OpsServiceTokens deliberately unset.
	router, err := NewRouterWithDeposits(context.Background(), cfg, nil,
		&depositWiring{api: &DepositAPI{}, ops: &OpsAPI{}})
	if err != nil {
		t.Fatalf("build router: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/internal/v1/ops/inbox", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404: an unconfigured ops surface must not exist", w.Code)
	}
}

// TestDisputeOpsRoutesAreGatedOnTheDisputePort pins B4a's mount condition.
//
// The dispute queue is served over a store that has to be able to answer it, so
// the routes exist only when the port does — presence gates mounting, the same
// rule the Stripe key and the webhook secret follow. The value of the test is the
// negative case: a dispute surface mounted over a store that cannot answer would
// return 500s where a 404 is the truth, and the mistake is invisible in review
// because the field is nil-checked three files away from the router.
func TestDisputeOpsRoutesAreGatedOnTheDisputePort(t *testing.T) {
	const opsToken = "ops-api-token-00000000000000000000000000"
	routes := func(disputes billing.DisputeStore) map[string]bool {
		t.Helper()
		cfg := baseValidConfig()
		cfg.OpsServiceTokens = opsToken
		cfg.Stripe.SecretKey = "sk_test_abc"
		cfg.Stripe.Band = "test"
		router, err := NewRouterWithDeposits(context.Background(), cfg, nil,
			&depositWiring{api: &DepositAPI{}, ops: &OpsAPI{Disputes: disputes}})
		if err != nil {
			t.Fatalf("build router: %v", err)
		}
		out := map[string]bool{}
		for _, r := range router.Routes() {
			out[r.Method+" "+r.Path] = true
		}
		return out
	}

	want := []string{
		"GET /internal/v1/ops/disputes",
		"POST /internal/v1/ops/disputes/:disputeId/close",
		"GET /internal/v1/ops/wallets/:billingSubjectId/freeze-holds",
		"POST /internal/v1/ops/wallets/:billingSubjectId/freeze-override",
	}
	withPort := routes(stubDisputeStore{})
	for _, r := range want {
		if !withPort[r] {
			t.Errorf("%s is not mounted with the dispute port present", r)
		}
	}
	withoutPort := routes(nil)
	for _, r := range want {
		if withoutPort[r] {
			t.Errorf("%s is mounted WITHOUT the dispute port; it could only 500", r)
		}
	}
	// The B3 verbs are unaffected either way: B4a's absence must not take the
	// deposit queue with it.
	if !withoutPort["GET /internal/v1/ops/deposits"] {
		t.Error("the deposit ops listing must stay mounted without the dispute port")
	}
}

// stubDisputeStore satisfies the port without implementing it: what is under test
// is the MOUNT condition, which reads exactly one field for nil-ness.
type stubDisputeStore struct{ billing.DisputeStore }

// TestShortOpsTokenRefusesBoot pins that a weak secret is a boot failure rather
// than a warning. On this surface the token IS the boundary.
func TestShortOpsTokenRefusesBoot(t *testing.T) {
	cfg := baseValidConfig()
	cfg.OpsServiceTokens = "too-short"
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"
	_, err := NewRouterWithDeposits(context.Background(), cfg, nil,
		&depositWiring{api: &DepositAPI{}, ops: &OpsAPI{}})
	if err == nil {
		t.Fatal("a short ops token must refuse to build the router")
	}
	if !strings.Contains(err.Error(), "shorter than") {
		t.Errorf("the refusal should name the length rule, got: %v", err)
	}
}

// TestLoadStripeConfigHasNoBandDefault pins that the env loader leaves the band
// undeclared rather than inventing one.
//
// A default here would be silently load-bearing: `validate` refuses an
// undeclared band only when a key is present, so a loader that defaulted to
// "test" would let a live key boot in test mode with no complaint anywhere.
func TestLoadStripeConfigHasNoBandDefault(t *testing.T) {
	t.Setenv("TOKAMAK_BILLING_DEPLOYMENT_BAND", "")
	if got := loadStripeConfig().Band; got != "" {
		t.Errorf("band = %q, want empty: there is deliberately no default", got)
	}
	t.Setenv("TOKAMAK_BILLING_DEPLOYMENT_BAND", "live")
	if got := loadStripeConfig().Band; got != "live" {
		t.Errorf("band = %q, want live", got)
	}
}

// TestAirwallexConfigIsBandCheckedAtBoot pins plan §3.4's presence rules for
// the second adapter: half a credential, a missing environment, and every
// disagreement between the declared environment and the deployment band refuse
// boot; a base URL on the live band refuses boot; and a default naming Airwallex
// boots once Airwallex is configured, even with no Stripe key at all.
func TestAirwallexConfigIsBandCheckedAtBoot(t *testing.T) {
	awx := func(mutate func(*Config)) error {
		cfg := baseValidConfig()
		cfg.Stripe.Band = "test"
		cfg.Stripe.SelfServe.DefaultProvider = "airwallex"
		cfg.Airwallex = airwallexConfig{ClientID: "cid", APIKey: "key", Env: "demo"}
		mutate(&cfg)
		return cfg.validate()
	}
	if err := awx(func(*Config) {}); err != nil {
		t.Fatalf("an Airwallex-only demo deployment on the test band must boot: %v", err)
	}
	if err := awx(func(c *Config) { c.Airwallex.APIKey = "" }); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("half a credential must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) { c.Airwallex.Env = "" }); err == nil || !strings.Contains(err.Error(), "TOKAMAK_BILLING_AIRWALLEX_ENV") {
		t.Fatalf("no environment must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) { c.Airwallex.Env = "sandbox" }); err == nil || !strings.Contains(err.Error(), "TOKAMAK_BILLING_AIRWALLEX_ENV") {
		t.Fatalf("an unknown environment must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) { c.Airwallex.Env = "prod" }); err == nil || !strings.Contains(err.Error(), "real customers") {
		t.Fatalf("prod on the test band must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) { c.Stripe.Band = "live" }); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("demo on the live band must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) {
		c.Stripe.Band = "live"
		c.Airwallex.Env = "prod"
		c.Airwallex.BaseURL = "http://fake:1"
	}); err == nil ||
		!strings.Contains(err.Error(), "TOKAMAK_BILLING_AIRWALLEX_BASE_URL") {
		t.Fatalf("a base URL on the live band must refuse boot, got %v", err)
	}
	if err := awx(func(c *Config) { c.Stripe.Band = "live"; c.Airwallex.Env = "prod" }); err != nil {
		t.Fatalf("prod on the live band must boot: %v", err)
	}
	if err := awx(func(c *Config) { c.Stripe.Band = "" }); err == nil || !strings.Contains(err.Error(), "has no default") {
		t.Fatalf("a credential with no band must refuse boot, got %v", err)
	}
	// Both configured: the default may name either; a third name is refused.
	both := func(def string) error {
		return awx(func(c *Config) {
			c.Stripe.SecretKey = "sk_test_abc"
			c.Stripe.SelfServe.DefaultProvider = def
		})
	}
	if err := both("stripe"); err != nil {
		t.Fatalf("default stripe with both configured: %v", err)
	}
	if err := both("airwallex"); err != nil {
		t.Fatalf("default airwallex with both configured: %v", err)
	}
	if err := both(""); err == nil || !strings.Contains(err.Error(), "stripe, airwallex") {
		t.Fatalf("no default with both configured must list both, got %v", err)
	}
	// Stripe only: the default may not name Airwallex.
	cfg := baseValidConfig()
	cfg.Stripe.SecretKey, cfg.Stripe.Band = "sk_test_abc", "test"
	cfg.Stripe.SelfServe.DefaultProvider = "airwallex"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "configured: stripe)") {
		t.Fatalf("default airwallex with only Stripe configured must refuse boot, got %v", err)
	}
	// The client configuration the config route publishes: no secret in either.
	cfg.Airwallex = airwallexConfig{ClientID: "cid", APIKey: "very-secret", Env: "demo", WebhookSecret: "whsec"}
	cfg.Stripe.SelfServe.PublishableKey = "pk_test_abc"
	render := providerClientConfig(cfg)
	if got := render(stubNamed(billing.ProviderAirwallex)); got["env"] != "demo" || len(got) != 1 {
		t.Fatalf("airwallex client config = %v, want only the environment", got)
	}
	if got := render(stubNamed(billing.ProviderStripe)); got["publishable_key"] != "pk_test_abc" || len(got) != 1 {
		t.Fatalf("stripe client config = %v", got)
	}
}

// namedStub is a PaymentProvider that knows only its name; the client-config
// renderer asks for nothing else.
type namedStub struct {
	billing.PaymentProvider
	name billing.ProviderName
}

func (n namedStub) Name() billing.ProviderName { return n.name }

func stubNamed(name billing.ProviderName) billing.PaymentProvider { return namedStub{name: name} }
