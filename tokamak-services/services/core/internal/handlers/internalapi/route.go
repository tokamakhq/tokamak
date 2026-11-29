package internalapi

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route binds the /v1/internal/* surface onto a router group. Mounted
// on core via the v1 router; only the gateway can reach it (plan §4.5)
// — enforced by AcceptGatewayJWT (step 1.4) + RequireCoreAccessPurpose
// (handler-level). Path-params follow scoped camelCase (:principalId,
// :sub, :domain) per the manifest invariants.
type Route struct {
	handler *Handler
}

// NewRoute wires the route. AuthGate is intentionally absent here:
// authentication for /v1/internal/* is the gateway-minted JWT, which
// AcceptGatewayJWT verifies before any handler runs.
func NewRoute(h *Handler) *Route {
	return &Route{handler: h}
}

// RegisterRouter mounts every internal endpoint under /v1/internal/.
//
// Each route registers via contract.Registrar with Service==ServiceCore
// + AuthzAuthOnly (the gateway-JWT is the auth; nothing else accepted).
// The handler-level RequireCoreAccessPurpose middleware enforces the
// purpose=core-access constraint plan §4.5 mandates for this prefix.
//
// @Tags internal
func (r *Route) RegisterRouter(router gin.IRouter) {
	group := router.Group("/internal")
	reg := contract.NewRegistrar(group, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	guard := RequireCoreAccessPurpose()

	reg.Register(http.MethodPost, "/principals/api-key", policy, r.handler.LookupAPIKey, guard)
	reg.Register(http.MethodGet, "/principals/by-subject/:sub", policy, r.handler.BySubject, guard)
	reg.Register(http.MethodPost, "/sessions/rotate", policy, r.handler.SessionsRotate, guard)
	reg.Register(http.MethodPost, "/sessions/sweep", policy, r.handler.SessionsSweep, guard)
	reg.Register(http.MethodGet, "/domain-mappings/:domain", policy, r.handler.DomainMapping, guard)
	reg.Register(http.MethodGet, "/runtime-config/:service", policy, r.handler.RuntimeConfig, guard)
	reg.Register(http.MethodPost, "/environment-report", policy, r.handler.EnvironmentReport, guard)
}
