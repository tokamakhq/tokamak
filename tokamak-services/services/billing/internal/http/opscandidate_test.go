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

// The reconcile verb's two candidate shapes (multi-provider plan §5.5 / §8):
// `checkout_session_id` for a hosted-session provider, `provider_payment_id`
// for a payment-intent one. Both reach the audit row and the reconciler; both at
// once is refused before either is written.

type candidateRecorder struct {
	audited    billing.OperatorReconcileCommand
	reconciled billing.ReconcileCandidate
	calls      int
}

type candidateStore struct {
	billing.DepositStore
	rec *candidateRecorder
}

func (s candidateStore) RecordOperatorReconcile(_ context.Context, cmd billing.OperatorReconcileCommand) (billing.Deposit, error) {
	s.rec.audited = cmd
	return billing.Deposit{DepositID: cmd.DepositID}, nil
}

type candidateReconciler struct{ rec *candidateRecorder }

func (r candidateReconciler) ReconcileNow(_ context.Context, depositID string, c billing.ReconcileCandidate) (billing.Deposit, error) {
	r.rec.reconciled = c
	r.rec.calls++
	return billing.Deposit{DepositID: depositID}, nil
}

func postReconcile(t *testing.T, body string) (*httptest.ResponseRecorder, *candidateRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := &candidateRecorder{}
	ops := &OpsAPI{Store: candidateStore{rec: rec}, Reconciler: candidateReconciler{rec: rec}, Now: time.Now}
	router := gin.New()
	router.POST("/deposits/:depositId/reconcile", withOpsPrincipal, ops.PostDepositReconcile)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/deposits/dep_1/reconcile", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(w, req)
	return w, rec
}

func TestReconcileAcceptsACandidateIntentBesideACandidateSession(t *testing.T) {
	w, rec := postReconcile(t, `{"reason":"found it","provider_payment_id":"int_found"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if rec.audited.CandidatePaymentIntentID != "int_found" || rec.audited.CandidateSessionID != "" {
		t.Fatalf("audit = %+v; the candidate intent must be recorded before the read", rec.audited)
	}
	if rec.reconciled != (billing.ReconcileCandidate{PaymentIntentID: "int_found"}) || rec.calls != 1 {
		t.Fatalf("reconciler got %+v (%d calls)", rec.reconciled, rec.calls)
	}

	w, rec = postReconcile(t, `{"reason":"found it","checkout_session_id":"cs_found"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if rec.audited.CandidateSessionID != "cs_found" || rec.reconciled != (billing.ReconcileCandidate{SessionID: "cs_found"}) {
		t.Fatalf("audit = %+v, reconciled = %+v", rec.audited, rec.reconciled)
	}

	// Both at once: refused BEFORE the audit row and the reconciler.
	w, rec = postReconcile(t, `{"reason":"both","checkout_session_id":"cs_1","provider_payment_id":"int_1"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("both candidates: status = %d, body = %s", w.Code, w.Body.String())
	}
	if rec.audited.DepositID != "" || rec.calls != 0 {
		t.Fatalf("both candidates reached the store or the reconciler: %+v / %d", rec.audited, rec.calls)
	}
}
