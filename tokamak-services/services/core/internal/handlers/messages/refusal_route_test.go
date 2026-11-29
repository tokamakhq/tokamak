package messages

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	domainmodel "tokamak/core/internal/domain/model"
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

// refusalEngine mounts the REAL MessagesRoute on /v1 behind a principal with
// an organization and no billing subject, so the real credit gate refuses the
// paid request with principal_provisioning.
func refusalEngine(h *MessagesHandler, mw ...gin.HandlerFunc) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{Principal: contract.Principal{
			ID: 7, OrgID: 42, Type: contract.PrincipalAPIKey, APIKeyID: "key_golden",
		}})
		c.Next()
	})
	v1 := engine.Group("/v1")
	v1.Use(mw...)
	NewMessagesRoute(h, refusalAuthGate{}, zerolog.Nop()).RegisterRouter(v1)
	return engine
}

func serveRefusedMessage(t *testing.T, mw ...gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	fwd := &recordingForwarder{}
	h := &MessagesHandler{
		forwarder: fwd,
		resolver: &fakeResolver{byModel: map[string]*domainmodel.ProviderModel{
			"anthropic/claude-x": {ID: 3, ModelPublicID: "anthropic/claude-x", ProviderOriginalModelID: "claude-x-20250901"},
		}},
		creditGate: refusalgolden.RefusingGate(),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"anthropic/claude-x","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	refusalEngine(h, mw...).ServeHTTP(rec, req)
	if fwd.got.Path != "" {
		t.Fatalf("a refused request reached the provider: %s", fwd.got.Path)
	}
	return rec
}

// TestCreateMessage_RefusalMatchesTheGoldenBody drives a real billing refusal
// through the real handler, the real passthrough admission and the real route
// writer, and pins the body the Messages route answers with.
func TestCreateMessage_RefusalMatchesTheGoldenBody(t *testing.T) {
	rec := serveRefusedMessage(t)
	refusalgolden.Compare(t, refusalgolden.RouteMessages, "billing_principal_provisioning", rec)
}

// TestCreateMessage_DialectRefusalMatchesTheGoldenBody is the same refusal with
// the Messages route switched to its own dialect (B3): the Anthropic error
// object Claude Code and omp read, with `billing` beside it.
func TestCreateMessage_DialectRefusalMatchesTheGoldenBody(t *testing.T) {
	rec := serveRefusedMessage(t, refusaldialect.Middleware(refusaldialect.Routes{Messages: true}))
	refusalgolden.Compare(t, refusalgolden.RouteMessages, "billing_principal_provisioning.dialect", rec)
}
