package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/billing/internal/domain/billing"
)

// C3 (plan §3): every mutating ops verb audits the VERIFIED principal.
//
// # The defect
//
// Six of the seven mutating verbs took `actor` from the request BODY, so the
// authoritative audit column held caller-chosen text — `deposits.closed_by`, the
// inbox replay row, `billing_ops_audit.actor`, `refund_orders.actor`. Anyone
// holding the ops token could file a refund, close a deposit or override a
// wallet freeze as somebody else, and the audit trail would agree with them.
// That is small behind a cluster-private token and it is the wrong shape for the
// column an investigation starts from.
//
// # Why this is a table over all six
//
// The activation verb already read the verified principal, and it doing so in
// its own private way is exactly why the rule did not spread. So the assertion
// is per-VERB and enumerated: the next verb added to this surface should be a
// row here, and a verb that reverts to the body fails as its own named case
// rather than inside somebody else's test.
//
// Each verb is driven with a body naming a DIFFERENT actor from the verified
// principal, which is the only shape that can tell "we read the principal" from
// "we happened to receive the same string".

// ── Recording stubs ─────────────────────────────────────────────────────────
//
// Each embeds the domain interface and overrides only the method under test, so
// a store gaining a method does not gain six stub implementations. Anything the
// handler is not supposed to call panics, which is the assertion we want.

// actorRecorder captures what reached the store: the audited actor, the reason,
// and the descriptive on_behalf_of that the schema gave a column.
type actorRecorder struct{ actor, reason, onBehalfOf string }

type replayStore struct {
	billing.DepositStore
	rec *actorRecorder
}

func (s replayStore) ReplayInboxEvent(_ context.Context, providerEventID, actor,
	onBehalfOf, reason string, _ time.Time) (billing.PaymentEvent, error) {
	s.rec.actor, s.rec.reason, s.rec.onBehalfOf = actor, reason, onBehalfOf
	return billing.PaymentEvent{ProviderEventID: providerEventID}, nil
}

type closeStore struct {
	billing.DepositStore
	rec *actorRecorder
}

func (s closeStore) CloseDepositManually(_ context.Context,
	cmd billing.CloseDepositCommand) (billing.Deposit, error) {
	s.rec.actor, s.rec.reason, s.rec.onBehalfOf = cmd.Actor, cmd.Reason, cmd.OnBehalfOf
	return billing.Deposit{DepositID: cmd.DepositID}, nil
}

type reconcileStore struct {
	billing.DepositStore
	rec *actorRecorder
}

func (s reconcileStore) RecordOperatorReconcile(_ context.Context,
	cmd billing.OperatorReconcileCommand) (billing.Deposit, error) {
	s.rec.actor, s.rec.reason, s.rec.onBehalfOf = cmd.Actor, cmd.Reason, cmd.OnBehalfOf
	return billing.Deposit{DepositID: cmd.DepositID}, nil
}

type stubReconciler struct{}

func (stubReconciler) ReconcileNow(_ context.Context, depositID string,
	_ billing.ReconcileCandidate) (billing.Deposit, error) {
	return billing.Deposit{DepositID: depositID}, nil
}

// auditDisputeStore records the AUDIT row's actor, which is the column C3 is
// about, and answers the freeze release the override verb goes on to make.
type auditDisputeStore struct {
	billing.DisputeStore
	rec *actorRecorder
}

func (s auditDisputeStore) RecordDisputeOpsAction(_ context.Context,
	cmd billing.DisputeOpsAuditCommand) error {
	s.rec.actor, s.rec.reason, s.rec.onBehalfOf = cmd.Actor, cmd.Reason, cmd.OnBehalfOf
	return nil
}

func (s auditDisputeStore) ReleaseFreezeHold(_ context.Context,
	_ billing.ReleaseFreezeHoldCommand) (billing.FreezeResult, error) {
	return billing.FreezeResult{}, nil
}

type stubDisputeCloser struct{}

func (stubDisputeCloser) CloseDisputeManually(_ context.Context, disputeID, _,
	_ string) (billing.SettleDisputeResult, error) {
	return billing.SettleDisputeResult{
		Dispute: billing.Dispute{DisputeID: disputeID, State: billing.DisputeLost},
	}, nil
}

type activationStore struct {
	billing.ActivationStore
	rec *actorRecorder
}

// customerBinder records what the parked-customer bind verb hands the service.
type customerBinder struct{ rec *actorRecorder }

func (b customerBinder) BindParkedCustomer(_ context.Context, cmd billing.BindProviderCustomerCommand) error {
	b.rec.actor, b.rec.reason, b.rec.onBehalfOf = cmd.Actor, cmd.Reason, cmd.OnBehalfOf
	return nil
}

func (s activationStore) SetActivation(_ context.Context,
	cmd billing.SetActivationCommand) (billing.Wallet, error) {
	s.rec.actor, s.rec.reason = cmd.Actor, cmd.Reason
	return billing.Wallet{}, nil
}

// ── The table ───────────────────────────────────────────────────────────────

type opsVerb struct {
	name    string
	route   string
	target  string
	build   func(rec *actorRecorder) *OpsAPI
	handler func(*OpsAPI) gin.HandlerFunc
	// noOnBehalfOf marks the one verb whose body carries no human name (the
	// activation verb, by design), so the persistence assertion skips it.
	noOnBehalfOf bool
}

func mutatingOpsVerbs() []opsVerb {
	return []opsVerb{
		{
			name: "inbox replay", route: "/inbox/:providerEventId/replay",
			target: "/inbox/evt_1/replay",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{Store: replayStore{rec: rec}, Now: time.Now}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostInboxReplay },
		},
		{
			name: "deposit close", route: "/deposits/:depositId/close",
			target: "/deposits/dep_1/close",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{Store: closeStore{rec: rec}, Now: time.Now}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostDepositClose },
		},
		{
			name: "deposit reconcile", route: "/deposits/:depositId/reconcile",
			target: "/deposits/dep_1/reconcile",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{
					Store: reconcileStore{rec: rec}, Reconciler: stubReconciler{}, Now: time.Now,
				}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostDepositReconcile },
		},
		{
			name: "dispute close", route: "/disputes/:disputeId/close",
			target: "/disputes/dp_1/close",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{
					Disputes:      auditDisputeStore{rec: rec},
					DisputeCloser: stubDisputeCloser{}, Now: time.Now,
				}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostDisputeClose },
		},
		{
			name: "freeze override", route: "/wallets/:billingSubjectId/freeze-override",
			target: "/wallets/org_00000000000000ab/freeze-override",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{Disputes: auditDisputeStore{rec: rec}, Now: time.Now}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostFreezeOverride },
		},
		{
			// The verb that already did this correctly, kept in the table so it
			// cannot regress and so the rule reads as one rule.
			name: "wallet activation", route: "/wallets/:billingSubjectId/activation",
			target: "/wallets/org_00000000000000ab/activation",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{Activation: activationStore{rec: rec}, Now: time.Now}
			},
			handler:      func(o *OpsAPI) gin.HandlerFunc { return o.PostWalletActivation },
			noOnBehalfOf: true,
		},
		{
			// Multi-provider plan §5.5: the parked-customer bind.
			name: "provider customer bind", route: "/wallets/:billingSubjectId/provider-customers/:provider",
			target: "/wallets/org_00000000000000ab/provider-customers/airwallex",
			build: func(rec *actorRecorder) *OpsAPI {
				return &OpsAPI{Customers: customerBinder{rec: rec}, Now: time.Now}
			},
			handler: func(o *OpsAPI) gin.HandlerFunc { return o.PostProviderCustomerBind },
		},
	}
}

// callOpsVerb POSTs body to the verb behind the ops principal stand-in.
func callOpsVerb(v opsVerb, ops *OpsAPI, body string, withPrincipal bool) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	if withPrincipal {
		router.POST(v.route, withOpsPrincipal, v.handler(ops))
	} else {
		router.POST(v.route, v.handler(ops))
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, v.target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	return rec
}

// TestEveryMutatingOpsVerbAuditsTheVerifiedPrincipal is the C3 assertion.
func TestEveryMutatingOpsVerbAuditsTheVerifiedPrincipal(t *testing.T) {
	// A well-formed activation body; the other five ignore the extra fields.
	const body = `{"actor":"someone-else","on_behalf_of":"ticket-4471",` +
		`"reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`

	for _, v := range mutatingOpsVerbs() {
		t.Run(v.name, func(t *testing.T) {
			rec := &actorRecorder{}
			resp := callOpsVerb(v, v.build(rec), body, true)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
			}
			if rec.actor != verifiedOpsPrincipal {
				t.Errorf("audited actor = %q, want the verified principal %q — the audit "+
					"column holds text the caller chose", rec.actor, verifiedOpsPrincipal)
			}
			if rec.actor == "someone-else" {
				t.Error("the request body chose the audited actor")
			}
			if rec.reason != "audited by test" {
				t.Errorf("reason = %q; the REASON is the caller's to supply and must survive",
					rec.reason)
			}
		})
	}
}

// TestEveryMutatingOpsVerbStillRequiresAReason — the actor stopped being the
// caller's to supply; the reason did not. A financial decision nobody justified
// is still refused, and refused BEFORE the store is reached.
func TestEveryMutatingOpsVerbStillRequiresAReason(t *testing.T) {
	for _, v := range mutatingOpsVerbs() {
		t.Run(v.name, func(t *testing.T) {
			for _, body := range []string{`{}`, `{"actor":"oncall"}`, `{"reason":"  "}`} {
				rec := &actorRecorder{}
				resp := callOpsVerb(v, v.build(rec), body, true)
				if resp.Code == http.StatusOK {
					t.Errorf("body %s must be refused, got 200", body)
				}
				if rec.actor != "" || rec.reason != "" {
					t.Errorf("body %s reached the store (actor=%q reason=%q)",
						body, rec.actor, rec.reason)
				}
			}
		})
	}
}

// TestEveryMutatingOpsVerbFailsClosedWithNoVerifiedPrincipal.
//
// Unreachable behind ServiceTokenAuth — every ops route is mounted inside that
// group (server.go mountOpsAPI) — and asserted anyway, because the failure it
// guards against is a future route mounted outside it, and the wrong answer is
// an audit row recording nobody.
func TestEveryMutatingOpsVerbFailsClosedWithNoVerifiedPrincipal(t *testing.T) {
	const body = `{"reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`
	for _, v := range mutatingOpsVerbs() {
		t.Run(v.name, func(t *testing.T) {
			rec := &actorRecorder{}
			resp := callOpsVerb(v, v.build(rec), body, false)
			if resp.Code == http.StatusOK {
				t.Fatalf("a mutating verb with no verified principal must be refused, "+
					"got 200: %s", resp.Body.String())
			}
			if rec.actor != "" {
				t.Errorf("an unattributable request reached the store as actor %q", rec.actor)
			}
		})
	}
}

// TestEveryMutatingOpsVerbPersistsOnBehalfOf — the human the operator acts FOR
// used to be logged and echoed and stored nowhere, so an investigation starting
// from the audit row found who pressed the button and had to grep logs for who
// asked. The schema gave it a column; every verb that accepts the
// name must hand it to the store, beside the actor and never as it.
func TestEveryMutatingOpsVerbPersistsOnBehalfOf(t *testing.T) {
	const body = `{"on_behalf_of":"ticket-4471","reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`
	for _, v := range mutatingOpsVerbs() {
		if v.noOnBehalfOf {
			continue
		}
		t.Run(v.name, func(t *testing.T) {
			rec := &actorRecorder{}
			resp := callOpsVerb(v, v.build(rec), body, true)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
			}
			if rec.onBehalfOf != "ticket-4471" {
				t.Errorf("on_behalf_of reached the store as %q, want %q — the name was logged "+
					"and lost", rec.onBehalfOf, "ticket-4471")
			}
			if rec.actor != verifiedOpsPrincipal {
				t.Errorf("audited actor = %q, want the verified principal", rec.actor)
			}
		})
	}
}

// TestTheLegacyActorFieldIsPersistedAsOnBehalfOf — the older scripts send
// `actor`; it is folded into on_behalf_of and must reach the store as such.
func TestTheLegacyActorFieldIsPersistedAsOnBehalfOf(t *testing.T) {
	for _, v := range mutatingOpsVerbs() {
		if v.noOnBehalfOf {
			continue
		}
		t.Run(v.name, func(t *testing.T) {
			rec := &actorRecorder{}
			resp := callOpsVerb(v, v.build(rec), `{"actor":"oncall","reason":"audited by test","provider_customer_id":"cus_1"}`, true)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
			}
			if rec.onBehalfOf != "oncall" {
				t.Errorf("legacy actor reached the store as on_behalf_of %q, want %q", rec.onBehalfOf, "oncall")
			}
		})
	}
}

// TestEveryMutatingOpsVerbRefusesAnOverlongOnBehalfOf — the schema bounds
// the column at 255 characters. Without a check at the front door that bound
// fired inside the ledger's commit, where an unnamed constraint is a bare 500 on
// a recovery verb — for what is a caller's typo. The refusal must be the surface's ordinary invalid_request (422), and
// nothing may reach the store.
func TestEveryMutatingOpsVerbRefusesAnOverlongOnBehalfOf(t *testing.T) {
	tooLong := strings.Repeat("x", maxOnBehalfOfLen+1)
	fits := strings.Repeat("é", maxOnBehalfOfLen) // characters, not bytes: the CHECK counts length(text)
	for _, v := range mutatingOpsVerbs() {
		if v.noOnBehalfOf {
			continue
		}
		t.Run(v.name, func(t *testing.T) {
			for _, body := range []string{
				`{"on_behalf_of":"` + tooLong + `","reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`,
				`{"actor":"` + tooLong + `","reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`,
			} {
				rec := &actorRecorder{}
				resp := callOpsVerb(v, v.build(rec), body, true)
				if resp.Code != http.StatusUnprocessableEntity {
					t.Errorf("an overlong on_behalf_of must be the surface's invalid_request refusal, got %d: %s", resp.Code, resp.Body.String())
				}
				if rec.actor != "" || rec.onBehalfOf != "" {
					t.Errorf("an overlong on_behalf_of reached the store (actor=%q on_behalf_of=%q)",
						rec.actor, rec.onBehalfOf)
				}
			}
			rec := &actorRecorder{}
			resp := callOpsVerb(v, v.build(rec),
				`{"on_behalf_of":"`+fits+`","reason":"audited by test","state":"SHADOW","provider_customer_id":"cus_1"}`, true)
			if resp.Code != http.StatusOK {
				t.Errorf("a name of exactly %d characters must be accepted, got %d: %s",
					maxOnBehalfOfLen, resp.Code, resp.Body.String())
			}
		})
	}
}
