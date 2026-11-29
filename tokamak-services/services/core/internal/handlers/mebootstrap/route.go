package mebootstrap

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

type Route struct {
	handler            *Handler
	orgFeaturesHandler *OrgFeaturesHandler
	authHandler        contract.AuthGate
}

func NewRoute(handler *Handler, orgFeaturesHandler *OrgFeaturesHandler, authHandler contract.AuthGate) *Route {
	return &Route{handler: handler, orgFeaturesHandler: orgFeaturesHandler, authHandler: authHandler}
}

func (r *Route) RegisterRouter(v1 gin.IRouter) {
	if r == nil || r.handler == nil {
		return
	}
	reg := contract.NewRegistrar(v1.Group("/me"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	reg.Register(http.MethodPost, "/bootstrap", policy, r.handler.Bootstrap, r.authHandler.RequireAuth())
	if r.orgFeaturesHandler != nil {
		reg.Register(http.MethodGet, "/org-features", policy, r.orgFeaturesHandler.OrgFeatures, r.authHandler.RequireAuth())
	}
}
