package identity

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

// InternalKeyRoute handles internal API key routes authenticated via Keycloak.
type InternalKeyRoute struct {
	handler *Handler
}

// NewInternalKeyRoute creates a new internal key route.
func NewInternalKeyRoute(handler *Handler) *InternalKeyRoute {
	return &InternalKeyRoute{handler: handler}
}

// internalAPIKeysSunset is the RFC-1123 Sunset header for the deprecated
// /v1/internal/api-keys path. ≥ 6 months out per plan §4.4.
const internalAPIKeysSunset = "Tue, 10 Nov 2026 00:00:00 GMT" //nolint:gosec // G101: an HTTP date, not a credential

// internalAPIKeysRedirect serves the legacy /v1/internal/api-keys path as
// a 308 to the new /v1/admin/internal-keys location. 308 preserves the
// POST method and body so existing clients continue to function.
func internalAPIKeysRedirect(c *gin.Context) {
	c.Header("Deprecation", "true")
	c.Header("Sunset", internalAPIKeysSunset)
	c.Header("Link", `</v1/admin/internal-keys>; rel="successor-version"`)
	c.Redirect(http.StatusPermanentRedirect, "/v1/admin/internal-keys")
}

// RegisterPublicRouter registers the internal API key endpoint at both
// the new /v1/admin/internal-keys path and the deprecated
// /v1/internal/api-keys path (the latter as a 308 redirect). The endpoint
// uses its own Keycloak token validation today; plan §5.5 will hoist
// that into gateway middleware in Phase 2.
//
// Plan §4.1 marks this surface gateway-owned because it lives on the
// auth/identity side of the fence.
func (r *InternalKeyRoute) RegisterPublicRouter(router gin.IRouter) {
	if r.handler == nil {
		return // Keycloak disabled — skip registration
	}

	reg := contract.NewRegistrar(router, nil, contract.ServiceGateway, nil)

	// New canonical path. AuthzNone today because the handler still
	// terminates the Keycloak token internally; TargetAuthzKind is
	// AuthzAuthOnly once the gateway middleware takes over.
	reg.Register(http.MethodPost, "/admin/internal-keys", contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}, r.handler.Create)

	// Deprecated alias. 308 keeps POST + body intact.
	reg.Register(http.MethodPost, "/internal/api-keys", contract.RoutePolicy{
		AuthzKind:       contract.AuthzNone,
		TargetAuthzKind: contract.AuthzNone,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}, internalAPIKeysRedirect)
}
