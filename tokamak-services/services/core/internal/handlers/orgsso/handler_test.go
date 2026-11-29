package orgsso

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/orgdomain"
)

type fakeAuth struct {
	calls   []string
	payload map[string]any
}

func (f *fakeAuth) Configured() bool { return true }
func (f *fakeAuth) Do(_ context.Context, method string, org uint, _ string, payload any) (int, []byte, error) {
	f.calls = append(f.calls, method)
	if p, ok := payload.(map[string]any); ok {
		f.payload = p
	}
	return http.StatusOK, []byte(`{"connection":{"alias":"tokamak-org-1"}}`), nil
}

type domains []orgdomain.Domain

func (d domains) List(context.Context, uint) ([]orgdomain.Domain, error) { return d, nil }

var locked int

func (d domains) WithDomainLock(ctx context.Context, _ uint, fn func(context.Context) error) error {
	locked++
	return fn(ctx)
}

type eligible bool

func (e eligible) DomainClaimEligible(context.Context, uint) (bool, error) { return bool(e), nil }

func put(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 3, OrgID: 1}})
	h.Put(c)
	c.Writer.WriteHeaderNow()
	return rec
}

func TestPutRequiresVerifiedDomainsAndEligibleOrg(t *testing.T) {
	now := time.Now()
	held := domains{
		{OrganizationID: 1, Domain: "acme.test", Status: orgdomain.StatusVerified, VerifiedAt: &now},
		{OrganizationID: 1, Domain: "pending.test", Status: orgdomain.StatusPending},
	}
	auth := &fakeAuth{}
	h := NewHandler(auth, held, eligible(true), nil)

	rec := put(t, h, `{"protocol":"oidc","domains":["acme.test","pending.test","stranger.test"]}`)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusConflict || body["code"] != "domain_not_verified" || !strings.Contains(body["error"].(string), "pending.test, stranger.test") || len(auth.calls) != 0 {
		t.Fatalf("unverified domains: %d %v calls=%v", rec.Code, body, auth.calls)
	}

	rec = put(t, h, `{"protocol":"oidc","domains":[" ACME.test "],"client_secret":"s"}`)
	if rec.Code != http.StatusOK || len(auth.calls) != 1 || auth.payload["actor_user_id"] != uint(3) || auth.payload["enabled"] != true || locked == 0 {
		t.Fatalf("verified domain: %d calls=%v payload=%v", rec.Code, auth.calls, auth.payload)
	}

	h = NewHandler(auth, held, eligible(false), nil)
	if rec := put(t, h, `{"protocol":"oidc","domains":["acme.test"]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("personal org: %d", rec.Code)
	}
}

func TestDeleteHoldsTheOrganizationLock(t *testing.T) {
	gin.SetMode(gin.TestMode)
	auth := &fakeAuth{}
	h := NewHandler(auth, domains{}, eligible(true), nil)
	before := locked
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodDelete, "/", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 3, OrgID: 1}})
	h.Delete(c)
	if locked != before+1 || len(auth.calls) != 1 || auth.calls[0] != http.MethodDelete {
		t.Fatalf("delete lock=%d calls=%v", locked-before, auth.calls)
	}
}
