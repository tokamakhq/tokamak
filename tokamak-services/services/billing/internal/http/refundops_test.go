package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The operator refund verb's RESPONSE, which is the part a human reads.
//
// A handler test rather than a DB-backed one: what is under test is the mapping
// from an outcome to JSON, and that mapping carried a defect no money test could
// have caught — the response answered a question nobody asked.

// stubRefunder returns a fixed outcome, so the assertion is about the rendering
// and nothing else.
type stubRefunder struct {
	out deposits.RefundOutcome
	err error
}

func (s stubRefunder) RefundDeposit(context.Context, deposits.RefundDepositRequest) (deposits.RefundOutcome, error) {
	return s.out, s.err
}

// verifiedOpsPrincipal is what ServiceTokenAuth sets: the realm plus a
// fingerprint of the token that matched. It is a fact about the credential and
// nothing the caller can choose, which is the whole reason it is the audited
// actor.
const verifiedOpsPrincipal = "tokamak-billing-ops:0a1b2c3d"

// withOpsPrincipal stands in for ServiceTokenAuth. Every ops route is mounted
// inside that group (server.go mountOpsAPI), so a handler test that omitted it
// would be driving a state production cannot reach.
func withOpsPrincipal(c *gin.Context) {
	c.Set(servicePrincipalKey, verifiedOpsPrincipal)
	c.Next()
}

func opsRefundRouter(ops *OpsAPI) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/deposits/:depositId/refund", withOpsPrincipal, ops.PostDepositRefund)
	return router
}

func postRefund(t *testing.T, ops *OpsAPI, body string) map[string]any {
	t.Helper()
	router := opsRefundRouter(ops)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/deposits/dep-1/refund", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	return out
}

// TestRefundVerbReportsSettlementFromStateAndFromThisCall pins the two fields the
// one `settled` boolean used to conflate.
//
// The old field was `out.Settled`, which is "did THIS call write the
// `refund_debit`" — an exactly-once fact, and the wrong answer to the question an
// operator is asking. Pressing the button twice reported `settled: false` the second
// time over a refund that had, in fact, gone back. So `settled` is now DERIVED FROM
// STATE ("is this refund done") and `settled_by_this_call` carries the exactly-once
// fact for a caller that needs to tell a fresh settlement from a replay.
func TestRefundVerbReportsSettlementFromStateAndFromThisCall(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name                string
		out                 deposits.RefundOutcome
		settled, byThisCall bool
	}{
		{
			name: "this call settled it",
			out: deposits.RefundOutcome{
				Order:   billing.RefundOrder{RefundOrderID: "o1", State: billing.RefundOrderSucceeded},
				Created: true, Settled: true,
			},
			settled: true, byThisCall: true,
		},
		{
			// THE REGRESSION. A second press over an already-settled order: the money is
			// back, and the response used to say it was not.
			name: "a replay over an order that already settled",
			out: deposits.RefundOutcome{
				Order:   billing.RefundOrder{RefundOrderID: "o1", State: billing.RefundOrderSucceeded},
				Created: false, Settled: false,
			},
			settled: true, byThisCall: false,
		},
		{
			name: "still with the provider",
			out: deposits.RefundOutcome{
				Order: billing.RefundOrder{
					RefundOrderID: "o1", State: billing.RefundOrderProviderRequested,
				},
				Created: true, Settled: false,
			},
			settled: false, byThisCall: false,
		},
		{
			name: "the provider refused it",
			out: deposits.RefundOutcome{
				Order:   billing.RefundOrder{RefundOrderID: "o1", State: billing.RefundOrderFailed},
				Created: true, Settled: false,
			},
			settled: false, byThisCall: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &OpsAPI{
				Refunder: stubRefunder{out: tc.out},
				Now:      func() time.Time { return now },
			}
			got := postRefund(t, ops, `{"actor":"oncall","reason":"gate test"}`)
			if got["settled"] != tc.settled {
				t.Errorf("settled = %v, want %v", got["settled"], tc.settled)
			}
			if got["settled_by_this_call"] != tc.byThisCall {
				t.Errorf("settled_by_this_call = %v, want %v",
					got["settled_by_this_call"], tc.byThisCall)
			}
		})
	}
}

// TestRefundVerbRequiresAReason pins the boundary check (R3). A refund is a
// discretionary movement of a customer's money; an unjustified one is
// indistinguishable from a bug, and the handler refuses before the service is
// reached — which is also what keeps an unjustifiable request out of the audit
// table.
//
// ACTOR IS NO LONGER A BODY REQUIREMENT, because it is no longer a body field
// (C3): it comes from the verified ops principal. So a body with a reason and no
// actor is now a perfectly good request, and the cases below are the ones that
// are genuinely missing something the caller alone can supply.
func TestRefundVerbRequiresAReason(t *testing.T) {
	for _, body := range []string{
		`{}`,
		`{"actor":"oncall"}`,
		`{"on_behalf_of":"a customer"}`,
		`{"reason":"   "}`,
	} {
		ops := &OpsAPI{Refunder: stubRefunder{}, Now: time.Now}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/deposits/dep-1/refund", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		opsRefundRouter(ops).ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Errorf("body %s must be refused, got 200", body)
		}
	}
}

// TestRefundVerbAuditsTheVerifiedPrincipalNotTheBody is the C3 pin (plan §3 C3).
//
// The defect: `actor` came from the request BODY, so `refund_orders.actor` — the
// authoritative audit column, and the one an investigation into "who sent this
// money back" starts from — held whatever text the caller typed. Anyone holding
// the ops token could file a refund as somebody else and the audit trail would
// agree with them.
//
// The body here names a DIFFERENT actor from the verified principal, on purpose:
// that is the only shape that can tell "we read the principal" from "we happened
// to receive the same string".
func TestRefundVerbAuditsTheVerifiedPrincipalNotTheBody(t *testing.T) {
	recorder := &recordingRefunder{}
	ops := &OpsAPI{Refunder: recorder, Now: time.Now}

	got := postRefund(t, ops,
		`{"actor":"someone-else","on_behalf_of":"ticket-4471","reason":"duplicate charge"}`)

	if recorder.got.Actor != verifiedOpsPrincipal {
		t.Errorf("audited actor = %q, want the verified principal %q — the audit column "+
			"holds caller-chosen text", recorder.got.Actor, verifiedOpsPrincipal)
	}
	if recorder.got.Actor == "someone-else" {
		t.Error("the body chose the audited actor")
	}
	if recorder.got.Reason != "duplicate charge" {
		t.Errorf("reason = %q; the REASON is the caller's to supply and must survive",
			recorder.got.Reason)
	}
	// The response echoes what was recorded, so a script can see that the actor it
	// sent is not the actor that was stored.
	if got["actor"] != verifiedOpsPrincipal {
		t.Errorf("response actor = %v, want %q", got["actor"], verifiedOpsPrincipal)
	}
	if got["on_behalf_of"] != "ticket-4471" {
		t.Errorf("response on_behalf_of = %v, want the descriptive name to survive",
			got["on_behalf_of"])
	}
}

// TestRefundVerbFoldsTheLegacyActorFieldIntoOnBehalfOf — the older ops scripts
// and runbook curl lines send `actor`, and they must keep working. The value is
// kept as the descriptive name; it just stops being the audited one.
func TestRefundVerbFoldsTheLegacyActorFieldIntoOnBehalfOf(t *testing.T) {
	recorder := &recordingRefunder{}
	ops := &OpsAPI{Refunder: recorder, Now: time.Now}

	got := postRefund(t, ops, `{"actor":"oncall","reason":"duplicate charge"}`)

	if got["on_behalf_of"] != "oncall" {
		t.Errorf("on_behalf_of = %v, want the legacy actor field folded in", got["on_behalf_of"])
	}
	if recorder.got.Actor != verifiedOpsPrincipal {
		t.Errorf("audited actor = %q, want %q", recorder.got.Actor, verifiedOpsPrincipal)
	}
}

// TestRefundVerbFailsClosedWithNoVerifiedPrincipal.
//
// Unreachable behind ServiceTokenAuth, and asserted anyway: the failure it
// guards against is a future route mounted outside that group, and the wrong
// answer is an audit row recording nobody.
func TestRefundVerbFailsClosedWithNoVerifiedPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := &recordingRefunder{}
	router := gin.New()
	// Deliberately WITHOUT withOpsPrincipal.
	router.POST("/deposits/:depositId/refund",
		(&OpsAPI{Refunder: recorder, Now: time.Now}).PostDepositRefund)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/deposits/dep-1/refund",
		strings.NewReader(`{"actor":"oncall","reason":"duplicate charge"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("a refund with no verified principal must be refused, got 200: %s",
			rec.Body.String())
	}
	if recorder.calls != 0 {
		t.Error("an unattributable refund reached the saga")
	}
}

// recordingRefunder captures the request the handler built, which is where the
// audited actor actually lives.
type recordingRefunder struct {
	got   deposits.RefundDepositRequest
	calls int
}

func (r *recordingRefunder) RefundDeposit(_ context.Context,
	req deposits.RefundDepositRequest) (deposits.RefundOutcome, error) {
	r.calls++
	r.got = req
	return deposits.RefundOutcome{
		Order:   billing.RefundOrder{RefundOrderID: "o1", State: billing.RefundOrderSucceeded},
		Created: true, Settled: true,
	}, nil
}

// TestRefundVerbPersistsOnBehalfOf — the refund verb binds its own body, so it
// is asserted on its own: the descriptive name reaches the refund request (and
// from there `refund_orders.on_behalf_of` and the audit row), and the audited
// actor is still the verified principal.
func TestRefundVerbPersistsOnBehalfOf(t *testing.T) {
	recorder := &recordingRefunder{}
	ops := &OpsAPI{Refunder: recorder, Now: time.Now}

	postRefund(t, ops, `{"on_behalf_of":"ticket-4471","reason":"duplicate charge"}`)

	if recorder.got.OnBehalfOf != "ticket-4471" {
		t.Errorf("RefundDepositRequest.OnBehalfOf = %q, want %q", recorder.got.OnBehalfOf, "ticket-4471")
	}
	if recorder.got.Actor != verifiedOpsPrincipal {
		t.Errorf("RefundDepositRequest.Actor = %q, want the verified principal", recorder.got.Actor)
	}
	// And the legacy spelling folds the same way.
	recorder = &recordingRefunder{}
	ops = &OpsAPI{Refunder: recorder, Now: time.Now}
	postRefund(t, ops, `{"actor":"oncall","reason":"duplicate charge"}`)
	if recorder.got.OnBehalfOf != "oncall" {
		t.Errorf("legacy actor folded into OnBehalfOf = %q, want %q", recorder.got.OnBehalfOf, "oncall")
	}
}

// TestRefundVerbRefusesAnOverlongOnBehalfOf — the refund verb binds its own body
// and so cannot share bindOpsAction; the schema bound must hold there too, as a
// 400 before any money moves, not a bare 500 out of the ledger's commit.
func TestRefundVerbRefusesAnOverlongOnBehalfOf(t *testing.T) {
	tooLong := strings.Repeat("x", maxOnBehalfOfLen+1)
	for _, body := range []string{
		`{"on_behalf_of":"` + tooLong + `","reason":"customer asked"}`,
		`{"actor":"` + tooLong + `","reason":"customer asked"}`,
	} {
		ops := &OpsAPI{Refunder: stubRefunder{}, Now: time.Now}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/deposits/dep-1/refund", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		opsRefundRouter(ops).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("an overlong on_behalf_of must be the surface's invalid_request refusal, got %d: %s", rec.Code, rec.Body.String())
		}
	}
}
