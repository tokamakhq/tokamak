package chat

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/handlers/refusaldialect"
	"tokamak/core/internal/testhelpers/refusalgolden"
)

// refusalAuthGate stands in for the gateway auth chain: it resolves the app
// user the route reads and lets the request through.
type refusalAuthGate struct{}

func (refusalAuthGate) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		contract.SetAppUser(c, &contract.AppUser{ID: 7})
		c.Next()
	}
}

func (g refusalAuthGate) WithAppUserAuthChain(handlers ...gin.HandlerFunc) []gin.HandlerFunc {
	return append([]gin.HandlerFunc{g.RequireAuth()}, handlers...)
}

// serveRefusedCompletion mounts the REAL chat routes on /v1 behind a principal
// with an organization and no billing subject, so the real credit gate refuses
// the paid request with principal_provisioning, and returns what the route
// answered.
func serveRefusedCompletion(t *testing.T, mw ...gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pm, prov := plainProvider()
	fwd := &recordingForwarder{}
	h := &ChatHandler{forwarder: fwd, resolver: &fakeResolver{pm: pm, provider: prov},
		creditGate: refusalgolden.RefusingGate()}

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 42, Type: contract.PrincipalAPIKey, APIKeyID: "key_golden",
		}})
		c.Next()
	})
	v1 := engine.Group("/v1")
	v1.Use(mw...)
	NewChatRoute(NewChatCompletionRoute(h, refusalAuthGate{})).RegisterRouter(v1)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"acme/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if fwd.got.Path != "" {
		t.Fatalf("a refused request reached the provider: %s", fwd.got.Path)
	}
	return rec
}

// TestPostCompletion_RefusalMatchesTheGoldenBody drives a real billing refusal
// through the real handler, the real passthrough admission and the real route
// writer, and pins the body the Chat Completions route answers with.
func TestPostCompletion_RefusalMatchesTheGoldenBody(t *testing.T) {
	rec := serveRefusedCompletion(t)
	refusalgolden.Compare(t, refusalgolden.RouteChat, "billing_principal_provisioning", rec)
}

// TestPostCompletion_DialectRefusalMatchesTheGoldenBody is the same refusal with
// the Chat Completions route switched to its own dialect (B3): the OpenAI error
// object, with `billing` beside it.
func TestPostCompletion_DialectRefusalMatchesTheGoldenBody(t *testing.T) {
	rec := serveRefusedCompletion(t, refusaldialect.Middleware(refusaldialect.Routes{Chat: true}))
	refusalgolden.Compare(t, refusalgolden.RouteChat, "billing_principal_provisioning.dialect", rec)
}
