package server

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// TestActingOrganizationHeaderIsStrippedFromUpstreamResponses.
//
// httputil.ReverseProxy copies upstream headers onto the ResponseWriter
// ADDITIVELY, so an upstream that also emitted this header would produce two
// values and leave a client choosing between them — which is exactly the
// ambiguity the header exists to remove. The gateway must be its only writer.
func TestActingOrganizationHeaderIsStrippedFromUpstreamResponses(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set(contract.ActingOrganizationHeader, "999")
	resp.Header.Set("Content-Type", "application/json")

	if err := stripUpstreamHeaders(resp); err != nil {
		t.Fatalf("stripUpstreamHeaders: %v", err)
	}
	if got := resp.Header.Get(contract.ActingOrganizationHeader); got != "" {
		t.Errorf("upstream %s survived as %q; the gateway must be its only writer",
			contract.ActingOrganizationHeader, got)
	}
	if resp.Header.Get("Content-Type") != "application/json" {
		t.Error("unrelated headers must be left alone")
	}
}

// TestActingOrganizationHeaderIsExposedToBrowsers.
//
// The web app runs on a different origin from the gateway in dev and in every
// split-host deployment. An unexposed response header is invisible to fetch(),
// so the assertion would be made by the gateway and never received by the only
// client that needs it — a failure that shows up as "the check never fires"
// rather than as an error.
func TestActingOrganizationHeaderIsExposedToBrowsers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rr := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rr)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/billing/credits", nil)
	corsMiddleware([]string{"http://localhost:3001"})(c)

	exposed := rr.Header().Get("Access-Control-Expose-Headers")
	if !strings.Contains(exposed, contract.ActingOrganizationHeader) {
		t.Fatalf("Access-Control-Expose-Headers = %q; it must name %s or a browser "+
			"cannot read the assertion", exposed, contract.ActingOrganizationHeader)
	}
}

// TestActingOrganizationHeaderIsStrippedOnIngressForEveryRoute.
//
// The first version of this strip lived inside forwardMinter.Mint, which is not
// enough: wrapServiceProxy returns early on a `Public: true` route and never
// calls Mint. `/v1/billing/checkout/*` and the Stripe webhook are exactly those
// routes — they have to be public — so a client could have sent an
// acting-organization header of its own choosing straight through to billing.
//
// Nothing downstream reads it today. That is the wrong thing to rely on: the
// header exists so that a downstream will eventually trust it, and a strip that
// covers only the authenticated paths stops working on the day one does.
func TestActingOrganizationHeaderIsStrippedOnIngressForEveryRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []string{
		"/v1/billing/credits", // authenticated
		"/v1/billing/checkout/success/11111111-1111-1111-1111-111111111111", // public
		"/v1/billing/webhooks/stripe",                                       // public
		"/v1/billing/webhooks/airwallex",                                    // public
		"/v1/chat/completions",                                              // core fall-through
		"/healthz",
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, path, nil)
		c.Request.Header.Set(contract.ActingOrganizationHeader, "999")

		stripSpoofableIngressHeaders()(c)

		if got := c.Request.Header.Get(contract.ActingOrganizationHeader); got != "" {
			t.Errorf("%s: a client-supplied %s survived as %q", path,
				contract.ActingOrganizationHeader, got)
		}
	}
}

// TestGatewaySetHeaderSurvivesTheProxyAndTheUpstreamDoesNot.
//
// The claim under test is a property of httputil.ReverseProxy rather than of our
// code: it copies upstream headers onto the ResponseWriter with Add, not Set. So
// a header the gateway pre-set survives the proxy — which is what makes setting
// it before `inner(c)` work at all — and an upstream that emitted the SAME name
// would arrive ALONGSIDE it, leaving a client with two values and no way to tell
// which one the gateway meant.
//
// Both halves are asserted here because either one alone is a broken feature: if
// the pre-set value did not survive, the assertion would never be delivered; if
// the upstream copy were not deleted, the assertion would be ambiguous, which is
// worse than absent.
func TestGatewaySetHeaderSurvivesTheProxyAndTheUpstreamDoesNot(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An upstream that also asserts an acting organization — a
		// misconfiguration, or a compromised peer.
		w.Header().Set(contract.ActingOrganizationHeader, "999")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Director: func(r *http.Request) { //nolint:staticcheck // SA1019: mirrors the production proxy, which keeps Director
			r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		},
		ModifyResponse: stripUpstreamHeaders,
	}

	rr := httptest.NewRecorder()
	// What forwardMinter.Mint does, at the point it does it: the value is on the
	// ResponseWriter before the proxy runs.
	rr.Header().Set(contract.ActingOrganizationHeader, "42")
	proxy.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/billing/credits", nil))

	got := rr.Result().Header.Values(contract.ActingOrganizationHeader)
	if len(got) != 1 {
		t.Fatalf("%s = %v; exactly one value must reach the client, or the "+
			"assertion is ambiguous", contract.ActingOrganizationHeader, got)
	}
	if got[0] != "42" {
		t.Errorf("%s = %q, want the GATEWAY's value; the upstream must not be able "+
			"to overwrite it either", contract.ActingOrganizationHeader, got[0])
	}
	if rr.Result().Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("the upstream CORS header must still be stripped too")
	}
}
