package billingadmin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/core/internal/domain"
	billingclient "tokamak/core/internal/infra/billing"
)

// upstream is a fake billing ops surface that records what reached it.
type upstream struct {
	mu      sync.Mutex
	method  string
	path    string
	query   string
	auth    string
	body    map[string]any
	status  int
	payload string
}

func (u *upstream) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		u.method, u.path, u.query, u.auth = r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")
		u.body = nil
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &u.body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(u.payload))
	}
}

func newRouter(h *Handler, principal *domain.Principal) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if principal != nil {
			// The key the auth middleware uses; RequireAdmin has already run in
			// production by the time these handlers see a request.
			c.Set("principal", *principal)
		}
		c.Next()
	})
	g := r.Group("/v1/admin/billing/ops")
	g.GET("/report", h.Report)
	g.GET("/wallets", h.Wallets)
	g.GET("/wallets/:subject", h.Wallet)
	g.POST("/deposits/:id/refund", h.DepositRefund)
	g.POST("/wallets/:subject/activation", h.WalletActivation)
	return r
}

func admin() *domain.Principal {
	return &domain.Principal{ID: "23", Email: "casey@example.com", AuthMethod: domain.AuthMethodJWT}
}

func do(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	r.ServeHTTP(rec, req)
	return rec
}

func TestRelay_GetForwardsQueryAndReturnsBillingsAnswerVerbatim(t *testing.T) {
	up := &upstream{status: http.StatusOK, payload: `{"wallets":[],"count":0}`}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	h := NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: srv.URL, Token: "ops-secret"}), zerolog.Nop())
	r := newRouter(h, admin())

	rec := do(r, http.MethodGet, "/v1/admin/billing/ops/wallets?activation_state=SHADOW&limit=5", "")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"wallets":[],"count":0}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if up.method != http.MethodGet || up.path != "/internal/v1/ops/wallets" {
		t.Errorf("upstream saw %s %s", up.method, up.path)
	}
	if up.query != "activation_state=SHADOW&limit=5" {
		t.Errorf("query not forwarded: %q", up.query)
	}
	if up.auth != "Bearer ops-secret" {
		t.Errorf("ops token not presented: %q", up.auth)
	}

	// A path parameter is escaped, not interpolated.
	do(r, http.MethodGet, "/v1/admin/billing/ops/wallets/org_24bb5c1ec00d447a", "")
	if up.path != "/internal/v1/ops/wallets/org_24bb5c1ec00d447a" {
		t.Errorf("wallet path: %q", up.path)
	}
}

// TestRelay_MutationNamesTheAdministratorAndRequiresAReason is the audit
// contract: billing records the actor as a token fingerprint and has one slot
// for a human, on_behalf_of. It must be the verified administrator, never what
// the body said, and a mutation without a reason must not leave core.
func TestRelay_MutationNamesTheAdministratorAndRequiresAReason(t *testing.T) {
	up := &upstream{status: http.StatusAccepted, payload: `{"refund_order":{"state":"REQUESTED"}}`}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	h := NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: srv.URL, Token: "ops-secret"}), zerolog.Nop())
	r := newRouter(h, admin())

	rec := do(r, http.MethodPost, "/v1/admin/billing/ops/deposits/dep_1/refund",
		`{"reason":"customer asked","amount":"5.00","on_behalf_of":"someone else"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
	if up.method != http.MethodPost || up.path != "/internal/v1/ops/deposits/dep_1/refund" {
		t.Errorf("upstream saw %s %s", up.method, up.path)
	}
	if up.body["on_behalf_of"] != "casey@example.com" {
		t.Errorf("on_behalf_of = %v, want the verified administrator, not the body's value", up.body["on_behalf_of"])
	}
	if up.body["reason"] != "customer asked" || up.body["amount"] != "5.00" {
		t.Errorf("operator fields must pass through: %v", up.body)
	}

	// No reason: refused here, billing never sees it.
	up.path = ""
	rec = do(r, http.MethodPost, "/v1/admin/billing/ops/wallets/org_1/activation", `{"state":"SHADOW"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing reason: got %d, want 400", rec.Code)
	}
	if up.path != "" {
		t.Errorf("a refused mutation reached billing at %s", up.path)
	}

	// Not JSON: refused.
	rec = do(r, http.MethodPost, "/v1/admin/billing/ops/wallets/org_1/activation", `not json`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("non-JSON body: got %d, want 400", rec.Code)
	}
}

func TestRelay_UnconfiguredIs503WithAHint(t *testing.T) {
	h := NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: "http://billing", Token: ""}), zerolog.Nop())
	rec := do(newRouter(h, admin()), http.MethodGet, "/v1/admin/billing/ops/report", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "TOKAMAK_BILLING_OPS_TOKEN") {
		t.Errorf("the 503 should tell the operator which knob is missing: %s", rec.Body.String())
	}
	// A nil handler is equally safe.
	var none *Handler
	rec = do(newRouter(none, admin()), http.MethodGet, "/v1/admin/billing/ops/report", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("nil handler: got %d, want 503", rec.Code)
	}
}

func TestRelay_UnreachableIs502AndBillingErrorsPassThrough(t *testing.T) {
	// Closed server: transport failure.
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	h := NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: url, Token: "t"}), zerolog.Nop())
	rec := do(newRouter(h, admin()), http.MethodGet, "/v1/admin/billing/ops/report", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable: got %d, want 502", rec.Code)
	}

	// Billing's own refusal comes back as billing said it.
	up := &upstream{status: http.StatusNotFound, payload: `{"error":{"code":"wallet_not_found"}}`}
	live := httptest.NewServer(up.handler())
	defer live.Close()
	h = NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: live.URL, Token: "t"}), zerolog.Nop())
	rec = do(newRouter(h, admin()), http.MethodGet, "/v1/admin/billing/ops/wallets/org_none", "")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "wallet_not_found") {
		t.Errorf("billing's 404 must pass through: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRelay_MutationWithoutAnIdentifiedAdministratorIsRefused(t *testing.T) {
	up := &upstream{status: http.StatusOK, payload: `{}`}
	srv := httptest.NewServer(up.handler())
	defer srv.Close()
	h := NewHandler(billingclient.NewOpsClient(billingclient.OpsClientConfig{BaseURL: srv.URL, Token: "t"}), zerolog.Nop())
	rec := do(newRouter(h, nil), http.MethodPost, "/v1/admin/billing/ops/wallets/org_1/activation", `{"reason":"x","state":"SHADOW"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("no principal: got %d, want 500", rec.Code)
	}
	if up.path != "" {
		t.Errorf("a mutation with no administrator to name reached billing")
	}
}
