package billingops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingsettle"
)

// ── Fakes ───────────────────────────────────────────────────────────────────

type fakeOutbox struct {
	row *billingcharge.Row
	err error

	requeued bool
	parked   string
}

func (f *fakeOutbox) Append(context.Context, billingcharge.Row) error { return nil }

func (f *fakeOutbox) ClaimBatch(context.Context, string, time.Time, time.Time, int) ([]billingcharge.Row, error) {
	return nil, nil
}

func (f *fakeOutbox) MarkDelivered(context.Context, uuid.UUID, int64, time.Time) (bool, error) {
	return false, nil
}

func (f *fakeOutbox) RecordFailure(context.Context, uuid.UUID, int64, string, time.Time) (bool, error) {
	return false, nil
}

func (f *fakeOutbox) DeadLetter(_ context.Context, _ uuid.UUID, _ int64, reason string, at time.Time) (bool, error) {
	f.parked = reason
	f.row.DeadLetteredAt = &at
	f.row.DeadLetterReason = reason
	return true, nil
}

func (f *fakeOutbox) Get(context.Context, uuid.UUID) (*billingcharge.Row, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.row == nil {
		return nil, nil
	}
	out := *f.row
	return &out, nil
}

func (f *fakeOutbox) Requeue(_ context.Context, _ uuid.UUID, at time.Time) (bool, error) {
	if f.row == nil || f.row.DeadLetteredAt == nil {
		return false, nil
	}
	f.requeued = true
	f.row.DeadLetteredAt, f.row.DeadLetterReason = nil, ""
	f.row.NextAttemptAt = at
	return true, nil
}

func (f *fakeOutbox) PendingCount(context.Context) (int64, error) { return 0, nil }

func (f *fakeOutbox) OldestPendingAge(context.Context, time.Time) (time.Duration, error) {
	return 0, nil
}
func (f *fakeOutbox) DeadLetterCount(context.Context) (int64, error) { return 0, nil }

type fakeRepairs struct{ audits []billingsettle.RepairAudit }

func (f *fakeRepairs) Audit(_ context.Context, a billingsettle.RepairAudit) error {
	f.audits = append(f.audits, a)
	return nil
}

type passthroughUOW struct{ repairs *fakeRepairs }

func (u passthroughUOW) Within(ctx context.Context, fn func(context.Context) error) error {
	before := len(u.repairs.audits)
	if err := fn(ctx); err != nil {
		u.repairs.audits = u.repairs.audits[:before]
		return err
	}
	return nil
}

func (u passthroughUOW) InTransaction(context.Context) bool { return false }

type fixedClock struct{ at time.Time }

func (c fixedClock) Now() time.Time { return c.at }

// ── Harness ─────────────────────────────────────────────────────────────────

var testNow = time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)

func parkedRow() *billingcharge.Row {
	at := testNow.Add(-time.Hour)
	return &billingcharge.Row{
		ExecutionID:      uuid.New(),
		ChargeEventID:    uuid.New(),
		BillingSubjectID: "org_0123456789abcdef",
		Resolution:       billingcontract.ResolutionCapture,
		FenceToken:       1,
		Attempts:         12,
		NextAttemptAt:    at,
		LastError:        "billing answered 503 twelve times",
		DeadLetteredAt:   &at,
		DeadLetterReason: "delivery failed 12 times",
		ClaimGeneration:  4,
		CreatedAt:        at,
	}
}

// newRouter mounts the two verbs the way the admin route does, with the principal
// already on the context — the surface takes the actor from there and nowhere else.
func newRouter(t *testing.T, h *Handler, principal *contract.Principal) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if principal != nil {
		r.Use(func(c *gin.Context) {
			contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: *principal})
			c.Next()
		})
	}
	r.GET("/settlements/:execution_id", h.Get)
	r.POST("/settlements/:execution_id/repair", h.Repair)
	return r
}

func testHandler(outbox *fakeOutbox, repairs *fakeRepairs) *Handler {
	ops := billingsettle.NewOps(outbox, repairs, passthroughUOW{repairs: repairs},
		fixedClock{at: testNow}, zerolog.Nop())
	return NewHandler(ops, outbox, zerolog.Nop())
}

func do(t *testing.T, r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// ── Tests ───────────────────────────────────────────────────────────────────

// TestTheRedriveIsAuditedAgainstTheVERIFIEDPrincipal.
//
// The audit row is the whole reason this is a verb rather than SQL somebody runs,
// and an actor taken from the request body would make it an audit trail of whatever
// the caller typed.
func TestTheRedriveIsAuditedAgainstTheVerifiedPrincipal(t *testing.T) {
	outbox := &fakeOutbox{row: parkedRow()}
	repairs := &fakeRepairs{}
	h := testHandler(outbox, repairs)
	r := newRouter(t, h, &contract.Principal{
		ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
	})

	w := do(t, r, http.MethodPost,
		"/settlements/"+outbox.row.ExecutionID.String()+"/repair",
		`{"action":"redrive","reason":"the peer was misconfigured and has been fixed"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if !outbox.requeued {
		t.Fatal("the envelope was not requeued, so the money is still owed")
	}
	if len(repairs.audits) != 1 {
		t.Fatalf("%d audit rows, want 1", len(repairs.audits))
	}
	if got := repairs.audits[0].Actor; got != "ops@example.com" {
		t.Errorf("audit actor = %q, want the verified principal's email", got)
	}
	if repairs.audits[0].Action != billingsettle.RepairRedrive {
		t.Errorf("audit action = %s", repairs.audits[0].Action)
	}
	// The reason is the OPERATOR's, recorded verbatim: the next person reads it.
	if !strings.Contains(repairs.audits[0].Reason, "misconfigured") {
		t.Errorf("audit reason = %q", repairs.audits[0].Reason)
	}
}

// TestAnUnattributableRepairIsRefused.
//
// No verified principal means no owner for the money movement. It is a 401 rather
// than a fallback to "unknown", which is the value an audit trail is worthless with.
func TestAnUnattributableRepairIsRefused(t *testing.T) {
	outbox := &fakeOutbox{row: parkedRow()}
	repairs := &fakeRepairs{}
	r := newRouter(t, testHandler(outbox, repairs), nil)

	w := do(t, r, http.MethodPost,
		"/settlements/"+outbox.row.ExecutionID.String()+"/repair",
		`{"action":"redrive","reason":"because"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401: %s", w.Code, w.Body.String())
	}
	if outbox.requeued || len(repairs.audits) != 0 {
		t.Fatal("an unattributable repair must change nothing and audit nothing")
	}
}

// TestAnUnknownActionAndAMissingReasonAreRefusedWithTheirOwnMessage.
//
// They are 4xx rather than 500 because they are statements about what the operator
// asked for, and a 500 would make them retry a request the system will never accept.
func TestAnUnknownActionAndAMissingReasonAreRefused(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"an unknown action", `{"action":"delete_the_evidence","reason":"because"}`},
		{"no reason", `{"action":"redrive","reason":"   "}`},
		{"no action", `{"reason":"because"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outbox := &fakeOutbox{row: parkedRow()}
			repairs := &fakeRepairs{}
			r := newRouter(t, testHandler(outbox, repairs), &contract.Principal{
				ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
			})
			w := do(t, r, http.MethodPost,
				"/settlements/"+outbox.row.ExecutionID.String()+"/repair", tc.body)
			// 400, not 409: the COMMAND is wrong, and retrying it unchanged is
			// pointless. Answering a conflict would tell the operator to look at the
			// state when the problem is what they typed.
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
			}
			if outbox.requeued || len(repairs.audits) != 0 {
				t.Fatal("a refused repair must change nothing and audit nothing")
			}
		})
	}
}

// TestEachRepairFailureClassGetsItsOwnStatus.
//
// Collapsing them was an operational cost rather than an aesthetic one: a database
// outage answered as 409 tells an operator to stop trying while a money message
// stays parked, and a malformed command answered as 500 tells them to retry
// something the system will never accept.
func TestEachRepairFailureClassGetsItsOwnStatus(t *testing.T) {
	principal := &contract.Principal{ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com"}

	t.Run("no envelope is 404, and it names the invariant", func(t *testing.T) {
		r := newRouter(t, testHandler(&fakeOutbox{}, &fakeRepairs{}), principal)
		w := do(t, r, http.MethodPost, "/settlements/"+uuid.New().String()+"/repair",
			`{"action":"redrive","reason":"the reconciler flagged it"}`)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status %d, want 404: %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "AT-I11") {
			t.Errorf("the answer must say the reconciler owns this, not delivery: %s",
				w.Body.String())
		}
	})

	t.Run("a state refusal is 409", func(t *testing.T) {
		row := parkedRow()
		row.DeadLetteredAt, row.DeadLetterReason = nil, ""
		outbox := &fakeOutbox{row: row}
		r := newRouter(t, testHandler(outbox, &fakeRepairs{}), principal)
		w := do(t, r, http.MethodPost, "/settlements/"+row.ExecutionID.String()+"/repair",
			`{"action":"redrive","reason":"impatient"}`)
		if w.Code != http.StatusConflict {
			t.Fatalf("status %d, want 409: %s", w.Code, w.Body.String())
		}
	})

	t.Run("an infrastructure failure is 503 with an opaque body", func(t *testing.T) {
		outbox := &fakeOutbox{row: parkedRow(), err: errStorage}
		repairs := &fakeRepairs{}
		r := newRouter(t, testHandler(outbox, repairs), principal)
		w := do(t, r, http.MethodPost, "/settlements/"+outbox.row.ExecutionID.String()+"/repair",
			`{"action":"redrive","reason":"the peer is fixed"}`)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503: %s", w.Code, w.Body.String())
		}
		// The body must NOT carry the repository's own text: it can contain a query, a
		// constraint name or a hostname, and the operator's next action is the same
		// either way.
		if strings.Contains(w.Body.String(), errStorage.Error()) {
			t.Errorf("the 503 body leaked the internal error: %s", w.Body.String())
		}
		if len(repairs.audits) != 0 {
			t.Error("nothing happened, so nothing is audited")
		}
	})
}

var errStorage = errors.New("pq: connection reset by peer while reading llm_api.billing_charge_outbox")

// TestGetShowsWhyAnEnvelopeIsParked, which is what an operator needs before
// deciding: redriving a malformed envelope twelve more times is not a repair.
func TestGetShowsWhyAnEnvelopeIsParked(t *testing.T) {
	outbox := &fakeOutbox{row: parkedRow()}
	r := newRouter(t, testHandler(outbox, &fakeRepairs{}), &contract.Principal{
		ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
	})

	w := do(t, r, http.MethodGet, "/settlements/"+outbox.row.ExecutionID.String(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var dto envelopeDTO
	if err := json.Unmarshal(w.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dto.DeadLetterReason == "" || dto.LastError == "" || dto.Attempts != 12 {
		t.Fatalf("the operator cannot see why it stopped: %+v", dto)
	}
	// The immutable payload is NOT exposed: showing it invites a request to edit it.
	if strings.Contains(w.Body.String(), "customer_charge") {
		t.Error("the envelope payload must not be on this surface")
	}
}

// TestAnAttemptWithNoEnvelopeIsDiagnosedRatherThanJust404d.
//
// It is a SETTLEMENT problem rather than a delivery one, and the operator's next
// step is different — so the answer says which.
func TestAnAttemptWithNoEnvelopeIsDiagnosed(t *testing.T) {
	r := newRouter(t, testHandler(&fakeOutbox{}, &fakeRepairs{}), &contract.Principal{
		ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
	})
	w := do(t, r, http.MethodGet, "/settlements/"+uuid.New().String(), "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", w.Code)
	}
	if !strings.Contains(w.Body.String(), "AT-I11") {
		t.Errorf("the answer must name the invariant so the operator knows where to look: %s",
			w.Body.String())
	}
}

// TestAMalformedExecutionIDIsRefusedBeforeAnythingIsRead.
func TestAMalformedExecutionIDIsRefused(t *testing.T) {
	outbox := &fakeOutbox{row: parkedRow()}
	r := newRouter(t, testHandler(outbox, &fakeRepairs{}), &contract.Principal{
		ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
	})
	for _, path := range []string{"/settlements/not-a-uuid", "/settlements/00000000-0000-0000-0000-000000000000"} {
		w := do(t, r, http.MethodGet, path, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400", path, w.Code)
		}
	}
}

// TestAnUnconfiguredDeploymentAnswers503RatherThanPanicking.
//
// The routes are mounted in every deployment on purpose — a route that only exists
// once billing is switched on is a route nobody has called — so the off state has to
// be a state an operator can read.
func TestAnUnconfiguredDeploymentAnswers503(t *testing.T) {
	r := newRouter(t, NewHandler(nil, nil, zerolog.Nop()), &contract.Principal{
		ID: 7, Type: contract.PrincipalUser, Email: "ops@example.com",
	})
	id := uuid.New().String()
	if w := do(t, r, http.MethodGet, "/settlements/"+id, ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("GET: status %d, want 503", w.Code)
	}
	w := do(t, r, http.MethodPost, "/settlements/"+id+"/repair",
		`{"action":"redrive","reason":"because"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("POST: status %d, want 503", w.Code)
	}
}

// TestANonUserPrincipalIsStillAttributable, because a service credential running a
// scripted redrive is a legitimate operator — it just has to be named.
func TestANonUserPrincipalIsStillAttributable(t *testing.T) {
	outbox := &fakeOutbox{row: parkedRow()}
	repairs := &fakeRepairs{}
	r := newRouter(t, testHandler(outbox, repairs), &contract.Principal{
		ID: 99, Type: contract.PrincipalAPIKey,
	})
	w := do(t, r, http.MethodPost,
		"/settlements/"+outbox.row.ExecutionID.String()+"/repair",
		`{"action":"requeue_from_dlq","reason":"parked while investigating; it is fine to send"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if got := repairs.audits[0].Actor; !strings.Contains(got, "99") {
		t.Errorf("audit actor = %q, want the principal's own identifier", got)
	}
}
