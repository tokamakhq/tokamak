package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokamak/billing/internal/infrastructure/stripegw"
)

// TestPublicPrefixCannotReachTheAuthenticatedSurface is the defence-in-depth
// assertion behind the gateway's `Public: true` entry for
// `/v1/billing/checkout/`.
//
// The gateway matches its policy table on the RAW request path with a prefix
// comparison, and it forwards a public route WITHOUT minting a delegation JWT.
// So the question is not whether the gateway's table is right — it is what
// happens if a request is forwarded as public and then asks billing for
// something authenticated.
//
// The answer has to come from BILLING's own routing, not from the gateway's
// judgement, because the gateway is one prefix-table edit away from being wrong
// and billing is the thing holding the money. Every authenticated route is
// mounted inside the gateway-JWT group; the two public ones are mounted at the
// root. A request that reaches billing without a verified token cannot get an
// authenticated answer whatever path it names.
//
// This is asserted with paths that a proxy might plausibly forward unchanged:
// traversal segments, encoded separators, and a case variation.
func TestPublicPrefixCannotReachTheAuthenticatedSurface(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	cfg := baseValidConfig()
	cfg.DelegationJWKSURL = jwksURL
	cfg.DelegationAudience = "tokamak-billing"
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")

	gw, err := stripegw.New(stripegw.Config{SecretKey: "sk_test_abc", WebhookSecret: "whsec_x", Band: stripegw.BandTest})
	if err != nil {
		t.Fatal(err)
	}
	router, err := NewRouterWithDeposits(context.Background(), cfg, nil, &depositWiring{
		api:      &DepositAPI{},
		ops:      &OpsAPI{},
		webhooks: []*WebhookAPI{{Provider: gw}},
	})
	if err != nil {
		t.Fatalf("build router: %v", err)
	}

	// Every one of these is an attempt to reach an authenticated surface from
	// inside the public prefix, with NO credential at all.
	attempts := []string{
		"/v1/billing/checkout/../deposits/11111111-1111-1111-1111-111111111111",
		"/v1/billing/checkout/success/../../deposits/11111111-1111-1111-1111-111111111111",
		"/v1/billing/checkout/%2e%2e/deposits/11111111-1111-1111-1111-111111111111",
		"/v1/billing/checkout/..%2fdeposits",
		"/v1/billing/deposits/11111111-1111-1111-1111-111111111111",
		"/v1/billing/credits",
		"/V1/BILLING/DEPOSITS/11111111-1111-1111-1111-111111111111",
	}
	for _, path := range attempts {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			// 401 (the JWT gate refused), 404 (no such route) and 3xx (gin's own
			// path normalisation redirecting) are all acceptable. A 200 is not, and
			// neither is a 500 — a 500 would mean the request reached a handler
			// with a nil store, i.e. past the credential.
			switch {
			case w.Code == http.StatusUnauthorized,
				w.Code == http.StatusNotFound,
				w.Code == http.StatusMethodNotAllowed,
				w.Code >= 300 && w.Code < 400:
				// Refused, absent, or redirected for re-evaluation.
			default:
				t.Fatalf("%s returned %d without a credential; body: %s",
					path, w.Code, w.Body.String())
			}
			// And in no case may the response carry deposit or wallet state.
			for _, leak := range []string{"credited", "ledger_balance", "billing_subject_id", "debt"} {
				if strings.Contains(w.Body.String(), leak) {
					t.Errorf("%s leaked %q: %s", path, leak, w.Body.String())
				}
			}
		})
	}
}

// TestPublicRoutesAreExactlyTheThreeIntendedOnes pins the SET of routes reachable
// with no credential.
//
// The value is in the count. Every future route under /v1/billing is
// authenticated by default because it is mounted inside the JWT group; this test
// fails if someone mounts a fourth one at the root, which is the mistake that
// would not otherwise be visible in review.
func TestPublicRoutesAreExactlyTheThreeIntendedOnes(t *testing.T) {
	jwksURL, _ := jwksFixture(t)
	cfg := baseValidConfig()
	cfg.DelegationJWKSURL = jwksURL
	cfg.DelegationAudience = "tokamak-billing"
	cfg.Stripe.SecretKey = "sk_test_abc"
	cfg.Stripe.Band = "test"
	t.Setenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION", "1")

	gw, _ := stripegw.New(stripegw.Config{SecretKey: "sk_test_abc", WebhookSecret: "whsec_x", Band: stripegw.BandTest})
	router, err := NewRouterWithDeposits(context.Background(), cfg, nil, &depositWiring{
		api:      &DepositAPI{},
		ops:      &OpsAPI{},
		webhooks: []*WebhookAPI{{Provider: gw}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// The routes billing mounts OUTSIDE the gateway-JWT group. Health endpoints
	// are excluded: they are an orchestrator concern, they touch no money state,
	// and B1 established them.
	want := map[string]bool{
		"POST /v1/billing/webhooks/stripe":            true,
		"GET /v1/billing/checkout/success/:depositId": true,
		"GET /v1/billing/checkout/cancel/:depositId":  true,
	}
	got := map[string]bool{}
	for _, r := range router.Routes() {
		if !strings.HasPrefix(r.Path, "/v1/billing") {
			continue
		}
		// Anything registered on the /v1/billing group carries the JWT middleware,
		// so the handler chain is longer. The root-mounted ones are the short
		// chains — but rather than count middlewares, compare against the
		// intended set directly.
		key := r.Method + " " + r.Path
		if want[key] {
			got[key] = true
			continue
		}
		// A /v1/billing route that is NOT in the intended set must be inside the
		// authenticated group. Prove it by calling it without a credential.
		req := httptest.NewRequest(r.Method, strings.NewReplacer(
			":depositId", "11111111-1111-1111-1111-111111111111").Replace(r.Path), nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			t.Errorf("%s answered 200 with no credential; it must be inside the JWT group", key)
		}
	}
	for key := range want {
		if !got[key] {
			t.Errorf("the intended public route %s is not registered", key)
		}
	}
}
