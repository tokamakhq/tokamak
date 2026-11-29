package chat

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/modelroute"
	"tokamak/core/internal/handlers/passthrough"
	middlewares "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
)

// ChatCompletionRoute mounts /v1/chat/completions and delegates to the chat handler.
type ChatCompletionRoute struct {
	chatHandler *ChatHandler
	authHandler contract.AuthGate
}

func NewChatCompletionRoute(
	chatHandler *ChatHandler,
	authHandler contract.AuthGate,
) *ChatCompletionRoute {
	return &ChatCompletionRoute{
		chatHandler: chatHandler,
		authHandler: authHandler,
	}
}

// RegisterRouter mounts /v1/chat/completions — FROZEN public API per
// plan §3. Wire contract is immutable: path, method, request/response
// shape, accepted Authorization headers (Bearer JWT or Bearer sk_*).
//
// Manifest:
//   - AuthzKind = TargetAuthzKind = AuthzAPIKeyOrJWT (the existing auth
//     middleware on the parent group accepts both shapes today).
//   - ScopeKind = ScopeNone, ScopeSource = ScopeNotApplicable.
//   - Frozen = true so the path-param standardization and other
//     migration lints leave it alone.
func (chatCompletionRoute *ChatCompletionRoute) RegisterRouter(parent *gin.RouterGroup) {
	reg := contract.NewRegistrar(parent, nil, contract.ServiceCore, nil)
	reg.Register(http.MethodPost, "/completions", contract.RoutePolicy{
		AuthzKind:       contract.AuthzAPIKeyOrJWT,
		TargetAuthzKind: contract.AuthzAPIKeyOrJWT,
		ScopeKind:       contract.ScopeNone,
		ScopeSource:     contract.ScopeNotApplicable,
		Frozen:          true,
	}, chatCompletionRoute.PostCompletion, chatCompletionRoute.authHandler.RequireAuth())
}

// PostCompletion
// @Summary Create a chat completion
// @Description Forwards an OpenAI-compatible chat completion request to the provider that serves the requested model and relays the provider's response unchanged (JSON or SSE).
// @Description
// @Description The request body is sent to the provider byte-for-byte with two exceptions: `model` is replaced by the provider's own model id, and for streaming requests `stream_options.include_usage` is set to true so usage can be metered. Nothing else is added, removed, trimmed or reordered. The settled generation id is returned in the `X-Tokamak-Execution-Id` response header.
// @Description
// @Description `model` is required. Requests whose output length cannot be bounded (no `max_tokens` in the body and no `max_completion_tokens` cap on the model catalog) are refused with 422 for billed organizations.
// @Tags Chat Completions API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Produce text/event-stream
// @Param request body object true "OpenAI chat completion request; forwarded to the provider as sent"
// @Success 200 {object} object "The provider's response, unchanged"
// @Success 200 {string} string "The provider's SSE stream, unchanged (when stream=true)"
// @Failure 400 {object} responses.ErrorResponse "Missing body or model, or a body that is not a JSON object"
// @Failure 401 {object} responses.ErrorResponse "Unauthorized - missing or invalid authentication"
// @Failure 404 {object} responses.ErrorResponse "Unknown model"
// @Failure 422 {object} responses.ErrorResponse "The request cannot be bounded for billing"
// @Failure 502 {object} responses.ErrorResponse "The provider could not be reached"
// @Router /v1/chat/completions [post]
func (chatCompletionRoute *ChatCompletionRoute) PostCompletion(reqCtx *gin.Context) {
	user, ok := contract.AppUserFromContext(reqCtx)
	if !ok {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeUnauthorized, "authentication required", "81b47b8b-ddaa-4819-a7b4-a29042c60100")
		return
	}

	// The raw bytes ARE the request: nothing is bound into a struct, so nothing
	// the caller sent can be lost on the way to the provider.
	middlewares.CaptureRawBody(reqCtx)

	err := chatCompletionRoute.chatHandler.Forward(reqCtx.Request.Context(), reqCtx, user.ID)
	if err == nil {
		return // the provider's response has been relayed
	}

	// Admission refusals first: both families (the billing refusal and the
	// usage-limit 429) render their own envelope.
	if creditgate.WriteAdmissionRefusal(reqCtx, err) {
		return
	}
	// `tokamak/auto` enabled but not routable: its own status (403/503).
	var routeErr *modelroute.Error
	if errors.As(err, &routeErr) {
		responses.HandleErrorWithStatus(reqCtx, routeErr.Status, err, routeErr.Message)
		return
	}
	// A forward that never obtained a status line from the provider. The generic
	// message is deliberate: the wrapped *url.Error embeds the provider's internal
	// host. The cause is logged in passthrough.Forward.
	var forwardErr *passthrough.ForwardError
	if errors.As(err, &forwardErr) {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeExternal, forwardErr.ClientMessage(), "0d9a5f31-6c7e-4b02-9f14-2a7c8e5b1d46")
		return
	}
	// Validation (no model, malformed body), not-found (unknown model), policy
	// rejections: each keeps its own status and its own message. The `error`
	// field is a fixed label rather than err.Error(): a wrapped resolver or
	// database failure must not narrate its internals to the caller.
	responses.HandleError(reqCtx, err, "chat completion request rejected")
}
