package guardrailadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/guardrail"
	"tokamak/core/internal/domain/guardrail/guardrailtest"
)

func newRouter(features guardrailtest.Features) (*gin.Engine, *guardrail.Service) {
	gin.SetMode(gin.TestMode)
	svc := guardrail.NewService(guardrailtest.New(), features, []byte("s"), zerolog.Nop())
	h := NewHandler(svc, features, nil)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{ID: 3, OrgID: 1, Email: "admin@acme.example"}})
	})
	r.GET("/guardrails", h.Overview)
	r.POST("/guardrails", h.Create)
	r.PUT("/guardrails/:policyId", h.Update)
	r.POST("/guardrails/test", h.Test)
	r.GET("/org/:id", h.PlatformOrgSummary)
	return r, svc
}

func call(r *gin.Engine, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	return rec
}

func TestFeatureOffRefusesWritesButOverviewExplains(t *testing.T) {
	r, _ := newRouter(guardrailtest.Features{})
	rec := call(r, http.MethodGet, "/guardrails", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"feature_enabled":false`) {
		t.Fatalf("overview: %d %s", rec.Code, rec.Body.String())
	}
	rec = call(r, http.MethodPost, "/guardrails", `{"name":"x","rules":[]}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "feature_disabled") {
		t.Fatalf("create with feature off: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCreateValidateConflictAndTest(t *testing.T) {
	r, _ := newRouter(guardrailtest.Features{1: true})
	rec := call(r, http.MethodPost, "/guardrails", `{"name":"x","rules":[{"type":"regex","patterns":["(?<=a)"]}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_guardrail") {
		t.Fatalf("invalid regex: %d %s", rec.Code, rec.Body.String())
	}
	rec = call(r, http.MethodPost, "/guardrails", `{"name":"acme","is_default":true,"rules":[{"id":"pii","type":"pii","stage":"both","action":"mask","enabled":true,"entities":["email"]}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Data guardrail.Policy `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	body := `{"name":"acme","rules":[{"id":"pii","type":"pii","action":"block","enabled":true,"entities":["email"]}],"version":1}`
	if rec = call(r, http.MethodPut, "/guardrails/"+created.Data.PublicID, body); rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	if rec = call(r, http.MethodPut, "/guardrails/"+created.Data.PublicID, body); rec.Code != http.StatusConflict {
		t.Fatalf("stale update must 409: %d %s", rec.Code, rec.Body.String())
	}
	rec = call(r, http.MethodPost, "/guardrails/test", `{"policy_id":"`+created.Data.PublicID+`","format":"text","input":"mail jane@acme.com"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"action":"block"`) || !strings.Contains(rec.Body.String(), "guardrail_blocked") {
		t.Fatalf("sandbox: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPlatformSummaryCarriesNoRules(t *testing.T) {
	r, svc := newRouter(guardrailtest.Features{1: true})
	_ = svc
	call(r, http.MethodPost, "/guardrails", `{"name":"acme","is_default":true,"rules":[{"id":"kw","type":"keyword","enabled":true,"words":["project-falcon"]}]}`)
	rec := call(r, http.MethodGet, "/org/1", "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "project-falcon") || strings.Contains(rec.Body.String(), "rules") {
		t.Fatalf("platform summary leaked tenant rules: %d %s", rec.Code, rec.Body.String())
	}
}
