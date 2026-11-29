package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"tokamak/core/internal/domain/routingcost"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/domain/credentialsource"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/byokroute"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/modelroute"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	usagelimitguard "tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
	messagesrequests "tokamak/core/internal/requests/messages"
)

// providerResolver is the narrow resolution surface the handler needs. Tests
// inject a fake; production injects the concrete *ProviderHandler.
type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// MessagesHandler forwards the Anthropic dialect — POST /v1/messages and
// POST /v1/messages/count_tokens — to the provider that serves the requested
// model.
//
// It is a router, not a rewriter. The caller's body goes upstream byte-for-byte
// except for the provider's own model id (passthrough.RewriteBody); the
// provider's answer — status, headers, JSON or SSE — comes back untouched, plus
// the X-Tokamak-Execution-Id header. What the handler owns is the routing
// decision, the Claude Pool credential choice (with rotation to the next pooled
// token when the upstream rejects one before producing anything), admission and
// settlement through passthrough.Forward, and the usage row.
//
// Everything the previous handler did to the request — folding system-role
// messages, presenting non-Claude-Code callers as Claude Code, replacing
// server tools with its own web search, stripping thinking and cache_control
// for other upstreams, pre-checking the context window, retrying on another
// provider after a 429 — and to the response — reordering thinking blocks,
// dropping empty text blocks, rewriting the model id, merging a charge into the
// final SSE frame — was a transformation, and is gone on purpose. See
// docs/architecture/overview.md, "Request fidelity".
type MessagesHandler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service

	// creditGate is the billing admission seam. Nil is supported and means the
	// pre-billing behaviour — see the note on chat.ChatHandler.
	creditGate *creditgate.Gate
	// claudePool is the Claude Pool credential source (domain/claudepool). Nil
	// or platform-disabled means the provider key everywhere.
	claudePool *claudepool.Service
	// modelRouter serves `tokamak/auto` (handlers/modelroute); nil leaves it an
	// unknown id.
	modelRouter modelroute.Router
	// byok is the organization's own provider keys (domain/orgcredential),
	// tried before the platform route; nil means Tokamak serves everything.
	byok byokroute.Router
}

// NewMessagesHandler creates a new messages handler.
func NewMessagesHandler(
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
	claudePool *claudepool.Service,
	modelRouter *modelrouter.Router,
	byok *orgcredential.Service,
) *MessagesHandler {
	h := &MessagesHandler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
		usageTrackingSvc: usageTrackingSvc,
		usageLimitSvc:    usageLimitSvc,
		archiveService:   archiveService,
		creditGate:       creditGate,
		claudePool:       claudePool,
		modelRouter:      modelroute.Of(modelRouter),
	}
	if byok != nil {
		h.byok = byok
	}
	return h
}

// CreateMessage forwards POST /v1/messages. When it returns nil the response
// has been written; a non-nil error has either been rendered here in the
// Anthropic error envelope, or is an admission refusal the route renders.
func (h *MessagesHandler) CreateMessage(ctx context.Context, c *gin.Context, userID uint) error {
	return h.forward(ctx, c, userID, "/messages", true)
}

// CountTokens forwards POST /v1/messages/count_tokens. It is not a generation,
// so it is neither admitted nor metered; the provider's count is relayed as is.
func (h *MessagesHandler) CountTokens(ctx context.Context, c *gin.Context, userID uint) error {
	return h.forward(ctx, c, userID, "/messages/count_tokens", false)
}

func (h *MessagesHandler) forward(ctx context.Context, c *gin.Context, userID uint, path string, billable bool) error {
	if middlewares.RawBodyTooLarge(c) {
		return h.writeErrorResponse(c, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body must be at most %d bytes", middlewares.MaxRawBodyBytes), "")
	}
	raw, ok := middlewares.RawBody(c)
	if !ok || len(raw) == 0 {
		return h.writeErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "request body is required", "")
	}

	// Two facts are read from the body, and nothing is decoded for any other
	// reason: the model, to route; the first system block, so the Claude Pool
	// can tell a Claude Code request from any other.
	var req messagesrequests.AnthropicMessagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return h.writeErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "Invalid request body: "+err.Error(), "")
	}
	ctx = routingcost.WithRequest(ctx, raw)
	c.Request = c.Request.WithContext(ctx)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		return h.writeErrorResponse(c, http.StatusBadRequest, "invalid_request_error", "model is required", "")
	}
	// `tokamak/auto` becomes the catalog model the router chose; from here on
	// the request is exactly one that named it — including the Claude Pool,
	// whose affinity and Haiku rules read the model.
	// count_tokens generates nothing, so it reuses a classification of the
	// same turns but never pays for one.
	resolveStart := time.Now()
	routed, err := modelroute.Resolve(ctx, c, h.modelRouter, model, modelrouter.DialectMessages, userID,
		modelroute.Options{CacheOnly: !billable})
	if err != nil {
		passthrough.ObserveModelResolution(c, resolveStart, inferencemetrics.OutcomeRejected)
		inferencemetrics.ObserveReject(inferencemetrics.StageModel, inferencemetrics.CodeModelRoutingFailed)
		var routeErr *modelroute.Error
		if errors.As(err, &routeErr) {
			return h.writeErrorResponse(c, routeErr.Status, anthropicErrorType(routeErr.Status), routeErr.Message, model)
		}
		return h.writeErrorResponse(c, http.StatusServiceUnavailable, "api_error", err.Error(), model)
	}
	if routed != model {
		model, req.Model = routed, routed
	}

	providerModel, provider, err := h.resolve(ctx, c, model)
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, userID)
	// A Claude model not yet discovered is refreshed before the BYOK lookup, so
	// that lookup knows whether Tokamak can serve it (platform_first, and
	// fallback when the key fails). The refresh is throttled to once a minute.
	// Its failure answers only after BYOK has had its turn: a model the
	// organization's key serves needs no discovery.
	var discoveryErr error
	if (providerModel == nil || provider == nil) && (err == nil || platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound)) &&
		MayDiscoverModel(model) {
		if refresher, ok := h.resolver.(interface{ RefreshNativeModels(context.Context) error }); ok {
			discoveryErr = refresher.RefreshNativeModels(ctx)
			providerModel, provider, err = h.resolve(ctx, c, model)
		}
	}

	// Bring your own key: the organization's own key for this model is tried
	// before the platform route (domain/orgcredential). A key that cannot serve
	// hands the request back before anything is written, and the platform path
	// below then serves it as an ordinary, charged request.
	dialect := orgcredential.DialectMessages
	if !billable {
		dialect = orgcredential.DialectCountTokens
	}
	platformRoutable := err == nil && providerModel != nil && provider != nil
	passthrough.ObserveModelResolution(c, resolveStart, passthrough.ModelResolutionOutcome(err, platformRoutable))
	byokModel := byokroute.CatalogID(model, dialect)
	if platformRoutable && providerModel.ModelPublicID != "" {
		byokModel = providerModel.ModelPublicID
	}
	route, keyUnavailable := byokroute.Lookup(ctx, h.byok, c, limitSubject, byokModel, dialect, platformRoutable)
	if keyUnavailable {
		return h.writeErrorResponse(c, http.StatusServiceUnavailable, byokroute.ErrorType, byokroute.UnavailableMessage, byokModel)
	}
	if route != nil {
		handled, ferr := h.forwardOrgKey(ctx, c, userID, path, billable, byokModel, route, limitSubject)
		switch byokroute.After(c, route, ferr) {
		case byokroute.Served:
			return h.forwardResult(c, handled, ferr, byokModel)
		case byokroute.FallBack:
			// run the platform path below
		case byokroute.Unavailable:
			return h.writeErrorResponse(c, http.StatusServiceUnavailable, byokroute.ErrorType, byokroute.UnavailableMessage, byokModel)
		}
	}

	if (providerModel == nil || provider == nil) && discoveryErr != nil {
		return h.writeErrorResponse(c, http.StatusServiceUnavailable, "api_error",
			"Claude model discovery is temporarily unavailable; existing configured models remain usable", model)
	}
	// Only an unknown model is a 404; any other resolver error is ours.
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", model).Msg("[messages] model resolution failed")
		return h.writeErrorResponse(c, http.StatusInternalServerError, "api_error", "Could not resolve the model", model)
	}
	if err != nil || providerModel == nil || provider == nil {
		unknownmodel.Note(c, model)
		return h.writeErrorResponse(c, http.StatusNotFound, "not_found_error", fmt.Sprintf("Model not found: %s", model), model)
	}
	// The public id the catalog is keyed on may have been normalised during
	// resolution ("claude-x" → "anthropic/claude-x"); providerModel carries it.
	if providerModel.ModelPublicID != "" {
		model = providerModel.ModelPublicID
	}

	// Always handed to RewriteBody, which leaves an already-matching value alone;
	// comparing trimmed ids here would forward a padded model string untouched.
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)
	if domainmodel.NativeModelsEnabled(provider) && strings.HasPrefix(strings.TrimPrefix(model, "anthropic/"), "claude-") &&
		strings.TrimPrefix(model, "anthropic/") != upstream {
		return h.writeErrorResponse(c, http.StatusServiceUnavailable, "api_error",
			"Native Claude route points at a different model; correct the provider configuration", model)
	}

	sess := h.beginPool(ctx, c, provider, providerModel, req, userID, limitSubject)

	adm := passthrough.Admission{
		UpstreamModel:        upstream,
		Source:               "proxy",
		UserID:               userID,
		OrganizationID:       limitSubject.OrganizationID,
		ModelKey:             model,
		ProviderModel:        providerModel,
		Provider:             provider,
		EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
		Credential:           sess.Credential(),
	}
	if sess != nil {
		// Every upstream answer is observed exactly once. A rejection that goes
		// through RetryCredential is observed there (the pool needs it to choose
		// the next credential); when the pool declines to rotate, that same answer
		// is the one the client receives, and OnOutcome must not observe it again
		// — MarkInvalid/MarkRateLimited happen to be idempotent today, but the
		// contract is one observation per answer, not "twice is harmless".
		observedFinal := false
		adm.OnOutcome = func(status int, header http.Header, errorBody string) {
			if observedFinal {
				return
			}
			sess.Observe(ctx, claudepool.ObservationFromResponse(status, header, errorBody))
		}
		// The pool's rotation: an upstream 401/403/429 before anything was produced
		// moves the request to the next credential in the order, bounded by the
		// session's retry cap. The request bytes are re-sent unchanged.
		adm.RetryCredential = func(status int, header http.Header, errorBody string) (*credentialsource.Credential, bool) {
			obs := claudepool.ObservationFromResponse(status, header, errorBody)
			sess.Observe(ctx, obs)
			next, ok := sess.Next(ctx, obs)
			if !ok {
				observedFinal = true
			} else if !c.Writer.Written() {
				c.Header(credentialSourceHeader, string(credentialsource.SourceOf(next)))
			}
			return next, ok
		}
	}
	var record passthrough.UsageRecorder
	if billable {
		classification := billingroute.MustLookup("POST", "/v1/messages")
		adm.Classification = &classification
		adm.Gate = h.creditGate
		adm.Limits = h.usageLimitSvc
		adm.Archive = passthrough.ArchiveHook(h.archiveService, c, userID, model, provider.DisplayName, "messages")
		record = func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
				provider.DisplayName, status, usage, ids)
		}
	}

	handled, err := passthrough.Forward(ctx, c, h.forwarder, provider, path, record, adm)
	return h.forwardResult(c, handled, err, model)
}

// forwardOrgKey serves the request through the organization's own key: the
// template endpoint, the mapped upstream id, metered at the internal price and
// charged nothing (byokroute.Configure). count_tokens is forwarded the same
// way and, as on the platform path, neither admitted nor metered.
func (h *MessagesHandler) forwardOrgKey(ctx context.Context, c *gin.Context, userID uint, path string, billable bool,
	model string, route *orgcredential.Route, subject usagelimits.Subject) (bool, error) {
	orgID := byokroute.OrgID(c, subject)
	adm := byokroute.Configure(ctx, c, h.byok, route, passthrough.Admission{
		Source:               "proxy",
		UserID:               userID,
		OrganizationID:       &orgID,
		ModelKey:             model,
		EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
	})
	var record passthrough.UsageRecorder
	if billable {
		classification := billingroute.MustLookup("POST", "/v1/messages")
		adm.Classification = &classification
		adm.Gate = h.creditGate
		adm.Limits = h.usageLimitSvc
		adm.Archive = passthrough.ArchiveHook(h.archiveService, c, userID, model, route.Alias, "messages")
		record = func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
				route.Alias, status, usage, ids)
		}
	}
	return passthrough.Forward(ctx, c, h.forwarder, adm.Provider, path, record, adm)
}

// forwardResult renders what passthrough.Forward left unsaid: nothing when the
// response was written, the Anthropic error envelope otherwise.
func (h *MessagesHandler) forwardResult(c *gin.Context, handled bool, err error, model string) error {
	if !handled {
		return h.writeErrorResponse(c, http.StatusInternalServerError, "api_error", "request was not forwarded", model)
	}
	if err == nil {
		return nil
	}
	// Admission refusals are rendered by the ROUTE (creditgate.WriteAdmissionRefusal
	// checks first); a 402 rendered here as api_error would blame the provider for
	// the customer's balance, and a usage-limit breach rendered here as a 400 would
	// be followed by the route's 429 envelope in the same body.
	if creditgate.IsAdmissionRefusal(err) {
		return err
	}
	// A forward that never obtained a status line from the provider. The message
	// is ForwardError.ClientMessage(), not err.Error(): the latter wraps
	// *url.Error, whose string contains the provider's internal host. The cause is
	// logged in passthrough.Forward.
	var forwardErr *passthrough.ForwardError
	if errors.As(err, &forwardErr) {
		clientMsg := forwardErr.ClientMessage()
		_ = h.writeErrorResponse(c, http.StatusBadGateway, "api_error", clientMsg, model)
		return err
	}
	// Anything else (a body RewriteBody could not read, a policy rejection) keeps
	// its own status.
	status := statusOf(err)
	_ = h.writeErrorResponse(c, status, anthropicErrorType(status), err.Error(), model)
	return err
}

// anthropicErrorType is the dialect's error type for a status core itself
// produces, so a client that switches on `error.type` sees the same names it
// would from Anthropic.
func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusNotFound:
		return "not_found_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

// resolve finds the active provider model for a public id, for every
// principal: an inactive model is off for API keys as well as sessions. A bare
// Anthropic id ("claude-x") is retried under the "anthropic/" prefix the
// catalog uses.
func (h *MessagesHandler) resolve(ctx context.Context, c *gin.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, model)
	if err == nil && pm != nil && provider != nil {
		return pm, provider, nil
	}
	if normalized := normalizeAnthropicModelID(model); normalized != model {
		log.Debug().Str("requested_model", model).Str("normalized_model", normalized).
			Msg("retrying model selection with Anthropic model normalization")
		return h.resolver.SelectProviderModelForModelPublicID(ctx, normalized)
	}
	return pm, provider, err
}

// ModelLookups is every id resolve tries for a requested model, in order: the
// id as sent, then its "anthropic/" form when that differs. The model gate
// (handlers/modelgate) resolves the same list before traffic-guard, so the
// two agree on which models are unknown.
func ModelLookups(model string) []string {
	if normalized := normalizeAnthropicModelID(model); normalized != model {
		return []string{model, normalized}
	}
	return []string{model}
}

// MayDiscoverModel reports a model the handler does not give up on after a
// miss: a Claude id, which it looks up again after refreshing the native
// Claude models. The model gate leaves such a request to the handler.
func MayDiscoverModel(model string) bool {
	return strings.HasPrefix(strings.TrimPrefix(model, "anthropic/"), "claude-")
}

// normalizeAnthropicModelID maps a bare Claude id onto the catalog's public id.
func normalizeAnthropicModelID(modelID string) string {
	trimmed := strings.TrimSpace(modelID)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "anthropic/") {
		return trimmed
	}
	if strings.HasPrefix(lower, "claude-") {
		return "anthropic/" + trimmed
	}
	return trimmed
}

// writeErrorResponse writes the Anthropic error envelope with the caller's
// real status and returns an error carrying the same message.
func (h *MessagesHandler) writeErrorResponse(c *gin.Context, statusCode int, errorType, message, model string) error {
	log.Error().
		Int("status_code", statusCode).
		Str("error_type", errorType).
		Str("message", message).
		Str("model", model).
		Str("path", c.FullPath()).
		Str("method", c.Request.Method).
		Str("client_ip", c.ClientIP()).
		Str("principal_type", principalTypeForLog(c)).
		Msg("[messages] returning error to client")
	if statusCode < 400 {
		statusCode = http.StatusInternalServerError
	}
	c.JSON(statusCode, gin.H{
		"type": "error",
		"error": gin.H{
			"type":    errorType,
			"message": message,
		},
	})
	return fmt.Errorf("%s: %s", errorType, message)
}

// statusOf maps a platform error to the status the envelope carries.
func statusOf(err error) int {
	switch {
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound):
		return http.StatusNotFound
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeForbidden):
		return http.StatusForbidden
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeUnauthorized):
		return http.StatusUnauthorized
	default:
		return http.StatusBadRequest
	}
}

func principalTypeForLog(c *gin.Context) string {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		return "unknown"
	}
	if ar.Principal.Type == contract.PrincipalAPIKey {
		return "api_key"
	}
	return string(ar.Principal.Type)
}
