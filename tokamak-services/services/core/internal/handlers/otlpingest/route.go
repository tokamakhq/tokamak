package otlpingest

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/middleware"
)

// OTLPIngestRoute handles OTLP telemetry ingestion routes.
type OTLPIngestRoute struct {
	handler       *Handler
	apiKeyService *apikey.Service
	logger        zerolog.Logger
}

// NewOTLPIngestRoute creates a new OTLPIngestRoute.
func NewOTLPIngestRoute(handler *Handler, apiKeyService *apikey.Service, logger zerolog.Logger) *OTLPIngestRoute {
	return &OTLPIngestRoute{handler: handler, apiKeyService: apiKeyService, logger: logger}
}

// RegisterPublicRouter mounts /v1/metrics/:taskId/v1/logs and
// /v1/telemetry/users/:userId/v1/logs. Plan §4.2: core-owned.
//
// Plan §5.5 hoist (this commit): the AuthzOTLPAPIKey middleware
// terminates the API-key check on the gateway side, sets the
// validated principal id in context, and strips X-API-Key /
// Authorization before the handler runs. The handler reads only
// the typed principal id from context.
//
// Manifest: AuthzKind = TargetAuthzKind = AuthzOTLPAPIKey.
func (r *OTLPIngestRoute) RegisterPublicRouter(router gin.IRouter) {
	reg := contract.NewRegistrar(router, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzOTLPAPIKey,
		TargetAuthzKind: contract.AuthzOTLPAPIKey,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	otlpAuth := middlewares.OTLPAPIKey(r.apiKeyService, r.logger)
	reg.Register(http.MethodPost, "/metrics/:taskId/v1/logs", policy, r.handler.HandleLogs, otlpAuth)
	reg.Register(http.MethodPost, "/telemetry/users/:userId/v1/logs", policy, r.handler.HandleUserLogs, otlpAuth)
	// All signals use the same authenticated, nonbilling ingestion boundary.
	reg.Register(http.MethodPost, "/metrics/:taskId/v1/metrics", policy, r.handler.HandleMetrics, otlpAuth)
	reg.Register(http.MethodPost, "/telemetry/users/:userId/v1/metrics", policy, r.handler.HandleMetrics, otlpAuth)
	reg.Register(http.MethodPost, "/metrics/:taskId/v1/traces", policy, r.handler.HandleTraces, otlpAuth)
	reg.Register(http.MethodPost, "/telemetry/users/:userId/v1/traces", policy, r.handler.HandleTraces, otlpAuth)
}
