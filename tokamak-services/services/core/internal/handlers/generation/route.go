package generation

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// Route mounts the plan §4.6 generation surface.
type Route struct {
	handler *Handler
	auth    contract.AuthGate
}

// NewRoute wires the route.
func NewRoute(handler *Handler, auth contract.AuthGate) *Route {
	return &Route{handler: handler, auth: auth}
}

// RegisterRouter registers the two reads on the /v1 group.
//
// AuthzAuthOnly at ORG scope, deliberately, and NOT `org.billing.view`:
//
//   - PARITY REQUIRES THE INFERENCE CREDENTIAL TO WORK. OpenRouter's
//     `/v1/generation` is called with the same key that made the generation, and
//     that is the whole ergonomics of the surface — a client reads `execution_id`
//     off the response it just received and looks it up. An API key's delegation
//     does not generally carry `org.billing.view`, so gating on it would make the
//     endpoint unreachable from the only credential that has a reason to call it.
//   - IT DISCLOSES NOTHING NEW. The charge for a generation is already in the
//     `usage.cost` of the response that same credential just received (AT-30);
//     this endpoint is the durable, correctable copy of that one figure, scoped to
//     the caller's own organization. It exposes no wallet balance, no other
//     generation, and no org-wide aggregate — those live on `/v1/billing/credits`,
//     which IS `org.billing.view`.
//
// Org isolation is enforced in the repository's WHERE clause, so a foreign
// execution id is indistinguishable from a missing one and answers 404.
func (r *Route) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeOrg,
		ScopeSource:     contract.ScopeStatic,
	}
	mw := r.auth.RequireAuth()

	reg.Register(http.MethodGet, "/generation", policy, r.handler.GetGeneration, mw)
	// PLURAL, and a different path: the correlation value is non-unique (A0 EX-5),
	// so its answer is a list and must not share a shape with the singular read.
	reg.Register(http.MethodGet, "/generations", policy, r.handler.ListGenerations, mw)
}
