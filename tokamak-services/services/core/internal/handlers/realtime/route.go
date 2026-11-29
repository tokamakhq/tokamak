package realtime

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route registers the realtime routes.
type Route struct {
	handler     *Handler
	authHandler contract.AuthGate
}

// NewRoute is the DI constructor.
func NewRoute(handler *Handler, authHandler contract.AuthGate) *Route {
	return &Route{handler: handler, authHandler: authHandler}
}

// Handler exposes the handler for the runtime's drain and sweep hooks.
func (r *Route) Handler() *Handler { return r.handler }

// RegisterRouter registers the realtime routes. AuthzAuthOnly + ScopeNone,
// as for the other inference dialects; the gateway's inference key class
// covers /v1/realtime.
func (r *Route) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router.Group("/realtime"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	mw := r.authHandler.RequireAuth()
	reg.Register(http.MethodGet, "", policy, r.handler.Connect, mw)
	reg.Register(http.MethodPost, "/client_secrets", policy, r.handler.ClientSecrets, mw)
	reg.Register(http.MethodPost, "/calls", policy, r.handler.Calls, mw)
	reg.Register(http.MethodPost, "/calls/:callId/hangup", policy, r.handler.Hangup, mw)

	// Speech is read by a Realtime model, so it is served here; the
	// gateway's /v1/audio inference row covers it.
	audio := contract.NewRegistrar(router.Group("/audio"), nil, contract.ServiceCore, nil)
	audio.Register(http.MethodPost, "/speech", policy, r.handler.Speech, mw)
}
