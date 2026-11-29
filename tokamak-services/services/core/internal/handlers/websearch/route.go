package websearch

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route registers POST /v1/web_search and POST /v1/web_fetch.
type Route struct {
	handler *Handler
	auth    contract.AuthGate
}

// NewRoute is the DI constructor.
func NewRoute(handler *Handler, auth contract.AuthGate) *Route {
	return &Route{handler: handler, auth: auth}
}

// RegisterRouter registers the routes. AuthzAuthOnly + ScopeNone, as for the
// inference dialects: the call is caller-scoped through the app user, and the
// gateway's inference key class covers both paths.
func (r *Route) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	mw := r.auth.RequireAuth()
	reg.Register(http.MethodPost, "/web_search", policy, r.handler.Search, mw)
	reg.Register(http.MethodPost, "/web_fetch", policy, r.handler.Fetch, mw)
}
