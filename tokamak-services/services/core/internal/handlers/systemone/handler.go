package systemone

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingroute"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/routingcost"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/creditgate"
	modelhandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	usagelimitguard "tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// Path is the dialect suffix appended to the provider's endpoint.
const Path = domainmodel.JevSystemOnePath

// providerResolver is the narrow resolution surface the handler needs. Tests
// inject a fake; production injects the concrete *ProviderHandler.
type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// Handler forwards POST /v1/systemone to the Jev provider serving the model.
//
// It is a router, not a rewriter: the body goes upstream byte-for-byte except
// for the provider's own model id (passthrough.RewriteBody), and the provider's
// answer — status, headers, JSON — comes back untouched plus the
// X-Tokamak-Execution-Id header. What the handler owns is the routing decision,
// the check that the selected provider actually speaks this dialect, admission
// and settlement through passthrough.Forward, and the usage row.
//
// Usage is read from the answer's top-level usage.input_tokens /
// usage.output_tokens, the same Anthropic-style pair the passthrough scanner
// already understands, so no dialect-specific metering exists here.
type Handler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service
	// creditGate is the billing admission seam. Nil means the pre-billing
	// behaviour — see the note on chat.ChatHandler.
	creditGate *creditgate.Gate
}

// NewHandler creates the handler.
func NewHandler(
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
) *Handler {
	return &Handler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
		usageTrackingSvc: usageTrackingSvc,
		usageLimitSvc:    usageLimitSvc,
		archiveService:   archiveService,
		creditGate:       creditGate,
	}
}

// Evaluate forwards POST /v1/systemone. When it returns nil the response has
// been written; a non-nil error has either been rendered here in the TypeSafe
// error envelope, or is an admission refusal the route renders.
func (h *Handler) Evaluate(ctx context.Context, c *gin.Context, userID uint) error {
	if middlewares.RawBodyTooLarge(c) {
		return h.writeError(c, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("request body must be at most %d bytes", middlewares.MaxRawBodyBytes), "")
	}
	raw, ok := middlewares.RawBody(c)
	if !ok || len(raw) == 0 {
		return h.writeError(c, http.StatusBadRequest, "invalid_request_error", "request body is required", "")
	}
	if !passthrough.IsJSONObjectRequest(c, raw) {
		return h.writeError(c, http.StatusBadRequest, "invalid_request_error", "request body must be a JSON object", "")
	}
	// One fact is read from the body, and nothing is decoded for any other
	// reason: the model, to route. State and questions are the provider's to
	// validate (it answers 422 naming the offending field).
	model := strings.TrimSpace(passthrough.ModelOfRequest(c, raw))
	if model == "" {
		return h.writeError(c, http.StatusBadRequest, "invalid_request_error", "model is required", "")
	}
	ctx = routingcost.WithRequest(ctx, raw)
	c.Request = c.Request.WithContext(ctx)

	providerModel, provider, err := h.resolve(ctx, c, model)
	// Only an unknown model is a 404; any other resolver error is ours.
	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", model).Msg("[systemone] model resolution failed")
		return h.writeError(c, http.StatusInternalServerError, "api_error", "Could not resolve the model", model)
	}
	if err != nil || providerModel == nil || provider == nil {
		unknownmodel.Note(c, model)
		return h.writeError(c, http.StatusNotFound, "not_found_error", fmt.Sprintf("Model not found: %s", model), model)
	}
	// Only a Jev provider speaks this dialect. A chat provider that happens to
	// serve a model of the same public id would answer 404 from its own
	// /systemone path, or worse, something that parses; refuse before spending.
	if provider.Kind != domainmodel.ProviderJev {
		return h.writeError(c, http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("model %s is served by a %s provider, not a Jev (System One) provider", model, provider.Kind), model)
	}
	// The public id the catalog is keyed on may have been normalised during
	// resolution ("jev-latest" → "jev/jev-latest"); providerModel carries it.
	if providerModel.ModelPublicID != "" {
		model = providerModel.ModelPublicID
	}
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, userID)
	classification := billingroute.MustLookup(http.MethodPost, "/v1/systemone")
	adm := passthrough.Admission{
		UpstreamModel:        upstream,
		Source:               "proxy",
		UserID:               userID,
		OrganizationID:       limitSubject.OrganizationID,
		ModelKey:             model,
		ProviderModel:        providerModel,
		Provider:             provider,
		EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
		Classification:       &classification,
		Gate:                 h.creditGate,
		Limits:               h.usageLimitSvc,
		Archive:              passthrough.ArchiveHook(h.archiveService, c, userID, model, provider.DisplayName, "systemone"),
	}
	record := func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
		return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
			provider.DisplayName, status, usage, ids)
	}

	handled, err := passthrough.Forward(ctx, c, h.forwarder, provider, Path, record, adm)
	if !handled {
		return h.writeError(c, http.StatusInternalServerError, "api_error", "request was not forwarded", model)
	}
	if err == nil {
		return nil
	}
	// Admission refusals are rendered by the ROUTE (creditgate.WriteAdmissionRefusal
	// checks first); a 402 rendered here would blame the provider for the
	// customer's balance.
	if creditgate.IsAdmissionRefusal(err) {
		return err
	}
	var forwardErr *passthrough.ForwardError
	if errors.As(err, &forwardErr) {
		// ClientMessage, not err.Error(): the latter wraps *url.Error, whose
		// string contains the provider's internal host.
		_ = h.writeError(c, http.StatusBadGateway, "api_error", forwardErr.ClientMessage(), model)
		return err
	}
	status := statusOf(err)
	_ = h.writeError(c, status, errorTypeFor(status), err.Error(), model)
	return err
}

// resolve finds the active provider model for a public id, for every
// principal: an inactive model is off for API keys as well as sessions. A bare
// Jev id ("jev-latest") is retried under the "jev/" prefix the catalog uses.
func (h *Handler) resolve(ctx context.Context, c *gin.Context, model string) (*domainmodel.ProviderModel, *domainmodel.Provider, error) {
	pm, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, model)
	if err == nil && pm != nil && provider != nil {
		return pm, provider, nil
	}
	if normalized := normalizeJevModelID(model); normalized != model {
		log.Debug().Str("requested_model", model).Str("normalized_model", normalized).
			Msg("retrying model selection with Jev model normalization")
		return h.resolver.SelectProviderModelForModelPublicID(ctx, normalized)
	}
	return pm, provider, err
}

// ModelLookups is every id resolve tries for a requested model, in order: the
// id as sent, then its "jev/" form when that differs. The model gate
// (handlers/modelgate) resolves the same list before traffic-guard.
func ModelLookups(model string) []string {
	if normalized := normalizeJevModelID(model); normalized != model {
		return []string{model, normalized}
	}
	return []string{model}
}

// normalizeJevModelID maps a bare Jev id onto the catalog's public id.
func normalizeJevModelID(modelID string) string {
	trimmed := strings.TrimSpace(modelID)
	lower := strings.ToLower(trimmed)
	if trimmed == "" || strings.HasPrefix(lower, "jev/") {
		return trimmed
	}
	if strings.HasPrefix(lower, "jev-") {
		return "jev/" + trimmed
	}
	return trimmed
}

// writeError writes the TypeSafe error envelope — {"detail":{"error_type",
// "message"}}, the shape api.typesafe.ai itself uses for 401/403 — with the
// caller's real status, and returns an error carrying the same message.
func (h *Handler) writeError(c *gin.Context, statusCode int, errorType, message, model string) error {
	log.Error().
		Int("status_code", statusCode).
		Str("error_type", errorType).
		Str("message", message).
		Str("model", model).
		Str("path", c.FullPath()).
		Str("method", c.Request.Method).
		Str("client_ip", c.ClientIP()).
		Msg("[systemone] returning error to client")
	if statusCode < 400 {
		statusCode = http.StatusInternalServerError
	}
	c.JSON(statusCode, gin.H{
		"detail": gin.H{
			"error_type": errorType,
			"message":    message,
		},
	})
	return fmt.Errorf("%s: %s", errorType, message)
}

// errorTypeFor names a status the way the upstream names its own errors.
func errorTypeFor(status int) string {
	switch {
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return "authentication_error"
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
