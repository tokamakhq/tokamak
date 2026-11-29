package deposits

// In-package checks for two pure rules the DB-backed `deposits_test` suite can
// only reach through a provider: the launch-shape rule the service applies
// before a hosted payment is recorded (plan §5.2) and the replay rule for a
// persisted customer request (plan §5.5, MP-10).

import (
	"encoding/json"
	"testing"

	"tokamak/billing/internal/domain/billing"
)

func TestHostedLaunchAgreesWithItsAnchor(t *testing.T) {
	session := billing.ProviderCapabilities{ServerMintedCheckoutURL: true, HostedSessions: true}
	browser := billing.ProviderCapabilities{}
	cases := []struct {
		name   string
		caps   billing.ProviderCapabilities
		hosted billing.HostedPayment
		ok     bool
	}{
		{"stripe: URL minted for the anchored session", session,
			billing.HostedPayment{SessionID: "cs_1", Launch: billing.HostedLaunch{URL: "https://pay/x", ForSessionID: "cs_1"}}, true},
		{"stripe: URL minted for ANOTHER session is refused", session,
			billing.HostedPayment{SessionID: "cs_1", Launch: billing.HostedLaunch{URL: "https://pay/x", ForSessionID: "cs_2"}}, false},
		{"stripe: URL with no word on its session is refused", session,
			billing.HostedPayment{SessionID: "cs_1", Launch: billing.HostedLaunch{URL: "https://pay/x"}}, false},
		{"stripe: no URL", session,
			billing.HostedPayment{SessionID: "cs_1", Launch: billing.HostedLaunch{ForSessionID: "cs_1"}}, false},
		{"stripe: a browser launch beside the URL", session,
			billing.HostedPayment{SessionID: "cs_1", Launch: billing.HostedLaunch{URL: "https://pay/x", ForSessionID: "cs_1", IntentID: "pi_1"}}, false},
		{"airwallex: intent id and secret for the anchored intent", browser,
			billing.HostedPayment{PaymentIntentID: "int_1", Launch: billing.HostedLaunch{IntentID: "int_1", ClientSecret: "s"}}, true},
		{"airwallex: launch names another intent", browser,
			billing.HostedPayment{PaymentIntentID: "int_1", Launch: billing.HostedLaunch{IntentID: "int_2", ClientSecret: "s"}}, false},
		{"airwallex: a URL from a browser-launched provider", browser,
			billing.HostedPayment{PaymentIntentID: "int_1", Launch: billing.HostedLaunch{URL: "https://x", IntentID: "int_1", ClientSecret: "s"}}, false},
		{"airwallex: no secret", browser,
			billing.HostedPayment{PaymentIntentID: "int_1", Launch: billing.HostedLaunch{IntentID: "int_1"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := hostedLaunchAgrees(tc.caps, tc.hosted)
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted a launch that disagrees with its anchor")
			}
		})
	}
}

func TestSuccessURLCarriesStripesPlaceholderOnlyToASessionProvider(t *testing.T) {
	s := &Service{cfg: Config{ReturnBaseURL: "https://api.example.test"}}
	if got := s.successURLFor(billing.ProviderCapabilities{HostedSessions: true}, "dep_1"); got !=
		"https://api.example.test/v1/billing/checkout/success/dep_1?session_id={CHECKOUT_SESSION_ID}" {
		t.Fatalf("session provider = %q", got)
	}
	if got := s.successURLFor(billing.ProviderCapabilities{}, "dep_1"); got !=
		"https://api.example.test/v1/billing/checkout/success/dep_1" {
		t.Fatalf("a provider without sessions must not receive Stripe's substitution syntax, got %q", got)
	}
	if s.successURL("dep_1") != s.successURLFor(billing.ProviderCapabilities{HostedSessions: true}, "dep_1") {
		t.Fatal("successURL is the session-provider form")
	}
}

func TestHostedLaunchSessionProvenanceIsNotPublished(t *testing.T) {
	body, err := json.Marshal(billing.HostedLaunch{URL: "https://pay/x", ForSessionID: "cs_1"})
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"url":"https://pay/x"}` {
		t.Fatalf("the session the URL was minted for is adapter-to-service only, got %s", body)
	}
}

func TestReplayCustomerRequestPresentsThePersistedBodyWhole(t *testing.T) {
	first := billing.CreateCustomerInput{WalletID: "w_1", SubjectID: "org_1", IdempotencyKey: "wallet:w_1:customer:v1"}
	persisted, _ := json.Marshal(first)
	// The retrying request now carries an email the first body did not.
	retry := first
	retry.Email = "later@example.com"
	got, err := replayCustomerRequest(retry, persisted)
	if err != nil {
		t.Fatal(err)
	}
	if got != first {
		t.Fatalf("a replay must present the FIRST body under the original key, got %+v", got)
	}
	// No persisted body (a first attempt): the current request is the body.
	if got, err = replayCustomerRequest(retry, nil); err != nil || got != retry {
		t.Fatalf("first attempt = %+v, %v", got, err)
	}
	// A persisted row without the key keeps the deterministic current one.
	if got, err = replayCustomerRequest(retry, []byte(`{"WalletID":"w_1","SubjectID":"org_1"}`)); err != nil ||
		got.IdempotencyKey != retry.IdempotencyKey || got.Email != "" {
		t.Fatalf("keyless replay = %+v, %v", got, err)
	}
	if _, err = replayCustomerRequest(retry, []byte(`{not json`)); err == nil {
		t.Fatal("a corrupt persisted body is refused, not replaced")
	}
}
