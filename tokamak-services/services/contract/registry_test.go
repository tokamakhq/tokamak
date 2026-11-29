package contract

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRegistrar_RegisterCapturesPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	var out []RoutePolicy
	r := NewRegistrar(engine, engine, ServiceGateway, &out)

	r.Register("GET", "/v1/me/identity", RoutePolicy{
		AuthzKind:       AuthzAuthOnly,
		TargetAuthzKind: AuthzAuthOnly,
		ScopeKind:       ScopeNone,
		ScopeSource:     ScopeNotApplicable,
	}, func(c *gin.Context) { c.Status(http.StatusOK) })

	if len(out) != 1 {
		t.Fatalf("want 1 policy, got %d", len(out))
	}
	got := out[0]
	if got.Method != "GET" || got.Path != "/v1/me/identity" {
		t.Errorf("method/path = %q %q", got.Method, got.Path)
	}
	if got.Service != ServiceGateway {
		t.Errorf("service = %q, want gateway", got.Service)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/me/identity", nil)
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("handler not wired: status %d", rec.Code)
	}
}

func TestRegistrar_GroupSharesPolicyCollector(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	var out []RoutePolicy
	root := NewRegistrar(engine, engine, ServiceCore, &out)

	v1 := root.Group("/v1")
	v1.Register("POST", "/things", RoutePolicy{
		AuthzKind:       AuthzPermission,
		TargetAuthzKind: AuthzPermission,
		ScopeKind:       ScopePlatform,
		ScopeSource:     ScopeStatic,
		Permission:      "things.create",
	}, func(c *gin.Context) { c.Status(http.StatusCreated) })

	if len(out) != 1 {
		t.Fatalf("want 1 policy, got %d", len(out))
	}
	if out[0].Path != "/v1/things" {
		t.Errorf("captured path = %q, want /v1/things (registrar joins the group's BasePath with the registered relative path)", out[0].Path)
	}
}

func TestAuthorizedRequestRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	want := AuthorizedRequest{
		Principal:  Principal{ID: 42, OrgID: 7, Type: PrincipalUser, Email: "alice@example.com"},
		Scope:      ScopeRef{Kind: ScopeTeam, ID: 99},
		Permission: "team.update",
	}
	SetAuthorizedRequest(c, want)
	got, ok := AuthorizedRequestFromContext(c)
	if !ok {
		t.Fatal("AuthorizedRequestFromContext returned ok=false")
	}
	if got != want {
		t.Errorf("round trip mismatch: got %+v want %+v", got, want)
	}
}
