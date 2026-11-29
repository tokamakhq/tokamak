package messages

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// MessagesRoute handles Anthropic Messages API endpoints
type MessagesRoute struct {
	messagesHandler *MessagesHandler
	authHandler     contract.AuthGate
	logger          zerolog.Logger
}

// NewMessagesRoute creates a new messages route
func NewMessagesRoute(
	messagesHandler *MessagesHandler,
	authHandler contract.AuthGate,
	logger zerolog.Logger,
) *MessagesRoute {
	return &MessagesRoute{
		messagesHandler: messagesHandler,
		authHandler:     authHandler,
		logger:          logger,
	}
}

// RegisterRouter mounts /v1/messages/* — FROZEN public API per plan §3.
// Wire contract is immutable: path, method, accepted Authorization
// shapes, request/response schema, and SSE event names
// (message_start, content_block_start, content_block_delta, ...).
//
// Manifest entries carry Frozen=true + AuthzAPIKeyOrJWT. Auth chain
// (WithAppUserAuthChain) and the existing DebugRequestResponse logging
// middleware are preserved verbatim so wire-level behavior is
// byte-identical to before this commit.
func (r *MessagesRoute) RegisterRouter(router gin.IRouter) {
	group := router.Group("/messages")
	group.Use(middlewares.DebugRequestResponse(r.logger))

	reg := contract.NewRegistrar(group, nil, contract.ServiceCore, nil)
	policy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAPIKeyOrJWT,
		TargetAuthzKind: contract.AuthzAPIKeyOrJWT,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
		Frozen:          true,
	}
	mw := r.authHandler.RequireAuth()
	reg.Register(http.MethodPost, "", policy, r.CreateMessage, mw)
	reg.Register(http.MethodPost, "/count_tokens", policy, r.CountTokens, mw)
}

func (r *MessagesRoute) CreateMessage(reqCtx *gin.Context) {
	user, ok := contract.AppUserFromContext(reqCtx)
	if !ok {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeUnauthorized, "authentication required", "msg-auth-001")
		return
	}
	// The raw bytes ARE the request: nothing is bound into a struct, so nothing
	// the caller sent can be lost on the way to the provider.
	middlewares.CaptureRawBody(reqCtx)
	if err := r.messagesHandler.CreateMessage(reqCtx.Request.Context(), reqCtx, user.ID); err != nil {
		// Admission refusals render their own envelope; every other error was
		// already written by the handler in the Anthropic error shape.
		creditgate.WriteAdmissionRefusal(reqCtx, err)
	}
}

// CountTokens
// @Summary Count tokens for a message
// @Description Forwards the count_tokens request to the provider that serves the requested model and relays its answer unchanged. Not a generation: nothing is admitted or metered.
// @Tags Anthropic Messages API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param request body object true "Anthropic count_tokens request; forwarded as sent"
// @Success 200 {object} object "The provider's count, unchanged"
// @Failure 400 {object} object "Missing body or model"
// @Failure 404 {object} object "Unknown model"
// @Router /v1/messages/count_tokens [post]
func (r *MessagesRoute) CountTokens(reqCtx *gin.Context) {
	user, ok := contract.AppUserFromContext(reqCtx)
	if !ok {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeUnauthorized, "authentication required", "msg-auth-002")
		return
	}
	middlewares.CaptureRawBody(reqCtx)
	_ = r.messagesHandler.CountTokens(reqCtx.Request.Context(), reqCtx, user.ID)
}
