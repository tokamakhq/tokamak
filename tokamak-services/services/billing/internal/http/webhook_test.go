package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/infrastructure/stripegw"
)

const testWebhookSecret = "whsec_httpapi_test_secret"

// webhookRouter mounts the webhook handler alone, with no identity middleware —
// which is the production shape (plan §4.1) and therefore the shape the security
// properties below must hold in.
//
// `Service` is nil on purpose for the tests that must never reach it. Every one
// of them asserts that the request is refused BEFORE ingestion, so a nil-pointer
// panic would be a test failure that says "this path reached the service", which
// is exactly the information wanted.
func webhookRouter(t *testing.T, api *WebhookAPI) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST(api.Path(), api.PostWebhook)
	return r
}

// testStripeWebhookAPI is a webhook handler over a test-band Stripe adapter
// holding `secret`, with no service behind it.
func testStripeWebhookAPI(t *testing.T, secret string) *WebhookAPI {
	t.Helper()
	gw, err := stripegw.New(stripegw.Config{SecretKey: "sk_test_abc", WebhookSecret: secret, Band: stripegw.BandTest})
	if err != nil {
		t.Fatal(err)
	}
	return &WebhookAPI{Provider: gw}
}

func signedEvent(t *testing.T, payload []byte, secret string, at time.Time) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe",
		strings.NewReader(string(payload)))
	req.Header.Set("Stripe-Signature", signStripePayload(payload, secret, at))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func testEventPayload(t *testing.T, id string, livemode bool) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id": id, "object": "event", "type": "checkout.session.completed",
		"api_version": "2024-06-20.acacia", "created": time.Now().Unix(),
		"livemode": livemode,
		"data": map[string]any{"object": map[string]any{
			"id": "cs_test_x", "object": "checkout.session",
			"status": "complete", "payment_status": "unpaid",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestWebhookRefusesAnUnsignedRequest pins that the signature is the ONLY
// authenticator on this route, and that a failure is terse.
//
// The reason is never echoed: a prober must learn nothing about the secret or
// the tolerance window from the response body.
func TestWebhookRefusesAnUnsignedRequest(t *testing.T) {
	api := testStripeWebhookAPI(t, testWebhookSecret)
	r := webhookRouter(t, api)

	cases := map[string]func() *http.Request{
		"no signature header": func() *http.Request {
			return httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe",
				strings.NewReader(string(testEventPayload(t, "evt_a", false))))
		},
		"garbage signature": func() *http.Request {
			req := httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe",
				strings.NewReader(string(testEventPayload(t, "evt_b", false))))
			req.Header.Set("Stripe-Signature", "t=1,v1=deadbeef")
			return req
		},
		"signed with the wrong secret": func() *http.Request {
			return signedEvent(t, testEventPayload(t, "evt_c", false), "whsec_attacker", time.Now())
		},
		"signature outside the tolerance window": func() *http.Request {
			return signedEvent(t, testEventPayload(t, "evt_d", false),
				testWebhookSecret, time.Now().Add(-24*time.Hour))
		},
		"body tampered after signing": func() *http.Request {
			payload := testEventPayload(t, "evt_e", false)
			req := signedEvent(t, payload, testWebhookSecret, time.Now())
			req.Body = httptest.NewRequest(http.MethodPost, "/",
				strings.NewReader(strings.Replace(string(payload), "unpaid", "paid", 1))).Body
			return req
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, build())
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", w.Code)
			}
			body := w.Body.String()
			if !strings.Contains(body, "webhook.invalid_signature") {
				t.Errorf("body = %s, want the terse invalid-signature code", body)
			}
			// The refusal must not leak WHY. A body mentioning the tolerance, the
			// expected signature or the secret would be free information about a
			// route anyone can reach.
			for _, leak := range []string{"tolerance", "expected", "whsec"} {
				if strings.Contains(strings.ToLower(body), leak) {
					t.Errorf("the refusal leaks %q: %s", leak, body)
				}
			}
		})
	}
}

// TestWebhookRefusesABandMismatchWith400 pins the per-event livemode guard, its
// ORDER, and its status code.
//
// It is 400 rather than 5xx because the event will never be applicable to this
// deployment: a 5xx would make Stripe retry it for days. And it runs AFTER the
// signature, which the "unsigned live event" case below asserts — an unsigned
// caller must get the same generic signature refusal, so it cannot probe which
// band this deployment is in.
func TestWebhookRefusesABandMismatchWith400(t *testing.T) {
	api := testStripeWebhookAPI(t, testWebhookSecret)
	r := webhookRouter(t, api)

	// A correctly SIGNED live-mode event against a test-band deployment.
	w := httptest.NewRecorder()
	r.ServeHTTP(w, signedEvent(t, testEventPayload(t, "evt_live", true), testWebhookSecret, time.Now()))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (a 5xx would make Stripe retry forever)", w.Code)
	}
	if !strings.Contains(w.Body.String(), "webhook.livemode_mismatch") {
		t.Errorf("body = %s, want the livemode-mismatch code", w.Body.String())
	}

	// The same event UNSIGNED must be indistinguishable from any other unsigned
	// request, so the band cannot be probed.
	w = httptest.NewRecorder()
	unsigned := httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe",
		strings.NewReader(string(testEventPayload(t, "evt_live2", true))))
	r.ServeHTTP(w, unsigned)
	if !strings.Contains(w.Body.String(), "webhook.invalid_signature") {
		t.Errorf("an unsigned live event must get the generic signature refusal, got %s", w.Body.String())
	}
}

// TestWebhookRefusesAnOversizedBody pins the bound and the reason it is
// explicit.
//
// A body that exactly fills the limit was probably TRUNCATED, and a truncated
// body cannot verify anyway — so refusing it as too-large means the log says
// "raise the limit" instead of sending an operator hunting for a key mismatch.
func TestWebhookRefusesAnOversizedBody(t *testing.T) {
	api := testStripeWebhookAPI(t, testWebhookSecret)
	r := webhookRouter(t, api)

	huge := strings.Repeat("x", MaxWebhookBody+4096)
	req := httptest.NewRequest(http.MethodPost, "/v1/billing/webhooks/stripe", strings.NewReader(huge))
	req.Header.Set("Stripe-Signature", "t=1,v1=deadbeef")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", w.Code)
	}
	if !strings.Contains(w.Body.String(), "webhook.too_large") {
		t.Errorf("body = %s, want the too-large code", w.Body.String())
	}
}

// TestVerifyEventToleratesAnAPIVersionSkew pins the decision that
// IgnoreAPIVersionMismatch encodes.
//
// The SDK's DEFAULT rejects any event whose `api_version` differs from the
// version it pins. A Stripe account's API version moves independently of our
// dependency graph, so that default turns routine skew into a rejection on
// EVERY delivery — Stripe then retries for days and the money never lands. The
// signature is still fully verified either way.
func TestVerifyEventToleratesAnAPIVersionSkew(t *testing.T) {
	payload := testEventPayload(t, "evt_skew", false) // carries 2024-06-20.acacia
	ev, err := stripegw.VerifyEvent(payload, signStripePayload(payload, testWebhookSecret, time.Now()), testWebhookSecret)
	if err != nil {
		t.Fatalf("an event from an older API version must still verify: %v", err)
	}
	if ev.ID != "evt_skew" {
		t.Errorf("event id = %q", ev.ID)
	}
	// And the same payload with a BAD signature is still refused, so the
	// tolerance is scoped to the version comparison alone.
	if _, err := stripegw.VerifyEvent(payload, "t=1,v1=deadbeef", testWebhookSecret); err == nil {
		t.Fatal("a bad signature must still be refused")
	}
}

// TestVerifyEventRefusesAnEmptySecret pins the assertion behind
// presence-gates-mounting.
//
// The route is not mounted without a secret, so this is unreachable in
// production — but "verify with an empty secret" is one refactor away from
// accepting anything, so the verifier refuses it outright rather than trusting
// the mount condition to stay correct.
func TestVerifyEventRefusesAnEmptySecret(t *testing.T) {
	payload := testEventPayload(t, "evt_nosecret", false)
	if _, err := stripegw.VerifyEvent(payload, "t=1,v1=x", ""); err == nil {
		t.Fatal("verification with an empty signing secret must be refused")
	}
	if _, err := stripegw.VerifyEvent(payload, "t=1,v1=x", "   "); err == nil {
		t.Fatal("a whitespace secret is an empty secret")
	}
}

// signStripePayload builds a `Stripe-Signature` header the way Stripe does —
// `t=<unix>,v1=<hex HMAC-SHA256(secret, "<unix>.<payload>")>` — without
// importing the SDK: the SDK is fenced to the adapter package (B3), tests
// included, and the signature scheme is three lines.
func signStripePayload(payload []byte, secret string, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(payload)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}
