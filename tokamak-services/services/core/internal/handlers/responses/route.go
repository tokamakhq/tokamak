package responses

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// ResponseRoute handles response-related routes
type ResponseRoute struct {
	handler     *ResponseHandler
	authHandler contract.AuthGate
}

// NewResponseRoute creates a new ResponseRoute
func NewResponseRoute(
	handler *ResponseHandler,
	authHandler contract.AuthGate,
) *ResponseRoute {
	return &ResponseRoute{
		handler:     handler,
		authHandler: authHandler,
	}
}

// RegisterRouter registers /v1/responses* — FROZEN public API per plan §3.
// Wire contract is immutable: path, method, accepted auth shapes
// (Bearer JWT or Bearer sk_*). The :response_id param is intentionally NOT
// renamed to :responseId — frozen routes are exempt from plan §8
// standardization.
//
// Every route forwards to a provider: POST to the one serving the requested
// model, the id-addressed routes to the one that minted the id. The legacy
// "/:response_id/items" spelling is kept as an alias of the dialect's own
// "/:response_id/input_items".
func (r *ResponseRoute) RegisterRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router.Group("/responses"), nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAPIKeyOrJWT,
		TargetAuthzKind: contract.AuthzAPIKeyOrJWT,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
		Frozen:          true,
	}
	mw := r.authHandler.RequireAuth()

	reg.Register(http.MethodPost, "", policy, r.handler.CreateResponse, mw)
	// GET "" exists only to refuse a WebSocket upgrade with 426.
	// See WebSocketUpgradeRequired.
	reg.Register(http.MethodGet, "", policy, WebSocketUpgradeRequired, mw)
	reg.Register(http.MethodGet, "/:response_id", policy, r.handler.GetResponse, mw)
	reg.Register(http.MethodDelete, "/:response_id", policy, r.handler.DeleteResponse, mw)
	reg.Register(http.MethodPost, "/:response_id/cancel", policy, r.handler.CancelResponse, mw)
	reg.Register(http.MethodGet, "/:response_id/input_items", policy, r.handler.ListInputItems, mw)
	reg.Register(http.MethodGet, "/:response_id/items", policy, r.handler.ListInputItems, mw)
}
