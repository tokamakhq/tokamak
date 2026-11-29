// Package systemone forwards TypeSafe's Jev "System One" dialect —
// POST /v1/systemone — to the Jev provider that serves the requested model.
//
// The dialect evaluates a `state` against a map of typed `questions` and
// answers each with a probability, a choice or a score (docs.typesafe.ai/api).
// It is not a chat dialect and is not one of the three frozen surfaces; it is
// forwarded the same way they are, byte-for-byte through handlers/passthrough,
// with only the provider's own model id substituted.
package systemone

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/handlers/creditgate"
	middlewares "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// Route mounts the System One dialect under /v1.
type Route struct {
	handler     *Handler
	authHandler contract.AuthGate
	logger      zerolog.Logger
}

// NewRoute creates the route.
func NewRoute(handler *Handler, authHandler contract.AuthGate, logger zerolog.Logger) *Route {
	return &Route{handler: handler, authHandler: authHandler, logger: logger}
}

// RegisterRouter mounts POST /v1/systemone. Same auth chain as the LLM
// dialects (Bearer JWT or Bearer sk_*), scope none — the caller is scoped by
// core's own auth chain and the gateway's inference key-class gate.
func (r *Route) RegisterRouter(router gin.IRouter) {
	group := router.Group("/systemone")
	group.Use(middlewares.DebugRequestResponse(r.logger))

	reg := contract.NewRegistrar(group, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAPIKeyOrJWT,
		TargetAuthzKind: contract.AuthzAPIKeyOrJWT,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
	}
	reg.Register(http.MethodPost, "", policy, r.Evaluate, r.authHandler.RequireAuth())
}

// Evaluate
// @Summary Evaluate a state against typed questions (TypeSafe Jev System One)
// @Description Forwards the request byte-for-byte to the Jev provider that serves the requested model and relays its answer unchanged. Only the provider's own model id is substituted. Metered on the response's usage.input_tokens / usage.output_tokens; the generation id is returned in X-Tokamak-Execution-Id.
// @Tags System One API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body object true "System One request: {state, model, questions}; forwarded as sent"
// @Success 200 {object} object "The provider's answers, unchanged"
// @Failure 400 {object} object "Missing body or model, or the model is not served by a Jev provider"
// @Failure 402 {object} object "Credit admission refused"
// @Failure 404 {object} object "Unknown model"
// @Failure 502 {object} object "Upstream unreachable"
// @Router /v1/systemone [post]
func (r *Route) Evaluate(reqCtx *gin.Context) {
	user, ok := contract.AppUserFromContext(reqCtx)
	if !ok {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeUnauthorized, "authentication required", "so-auth-001")
		return
	}
	// The raw bytes ARE the request: nothing is bound into a struct beyond the
	// model, so nothing the caller sent can be lost on the way to the provider.
	middlewares.CaptureRawBody(reqCtx)
	if err := r.handler.Evaluate(reqCtx.Request.Context(), reqCtx, user.ID); err != nil {
		// Admission refusals render their own envelope; every other error was
		// already written by the handler in the TypeSafe error shape.
		creditgate.WriteAdmissionRefusal(reqCtx, err)
	}
}
