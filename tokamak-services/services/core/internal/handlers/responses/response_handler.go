package responses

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
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/responseroute"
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
)

// providerResolver is the narrow resolution surface the handler needs. Tests
// inject a fake; production injects the concrete *ProviderHandler.
type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// providerLookup resolves a provider row by id, for requests that name a
// response id rather than a model.
type providerLookup interface {
	GetByID(ctx context.Context, providerID uint) (*domainmodel.Provider, error)
}

// ErrorResponse is the OpenAI-shaped error envelope this route writes for the
// failures it owns (unknown model, unknown response id, unreachable provider):
// `{"error":{"message","type","code"}}`, the object shape Responses clients
// decode. Provider errors are relayed as the provider sent them.
type ErrorResponse struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is the inner object of ErrorResponse.
type ErrorBody struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	Param   *string `json:"param"`
}

// writeError renders ErrorResponse with the dialect's type for the status.
func writeError(c *gin.Context, status int, message string, code string) {
	typ := "invalid_request_error"
	switch {
	case status == http.StatusUnauthorized:
		typ = "authentication_error"
	case status == http.StatusForbidden:
		typ = "permission_error"
	case status == http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case status >= 500:
		typ = "server_error"
	}
	var codePtr *string
	if code != "" {
		codePtr = &code
	}
	c.JSON(status, ErrorResponse{Error: ErrorBody{Message: message, Type: typ, Code: codePtr}})
}

// ResponseHandler forwards the Responses dialect.
//
// POST /v1/responses goes to the provider that serves the requested model,
// byte-for-byte except for the provider's own model id. The provider owns the
// state the dialect implies — previous_response_id chains, stored responses,
// input items — so retrieve / delete / cancel / input_items are forwarded to
// the provider that minted the response id, which core remembers in
// responseroute as it streams past. Nothing is emulated, stored or replayed.
type ResponseHandler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	providers        providerLookup
	routes           responseroute.Repository
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service
	creditGate       *creditgate.Gate
	// modelRouter serves `tokamak/auto` (handlers/modelroute); nil leaves it an
	// unknown id.
	modelRouter modelroute.Router
	// byok is the organization's own provider keys (domain/orgcredential),
	// tried before the platform route on create; nil means Tokamak serves
	// everything.
	byok byokroute.Router

	// forward is passthrough.Forward; nil means exactly that. A test sets it
	// to read the Admission, the one place the credit gate's and the limits'
	// model key is visible without a billing stack.
	forward forwardFunc
}

// forwardFunc is passthrough.Forward's signature.
type forwardFunc func(context.Context, *gin.Context, passthrough.Forwarder, *domainmodel.Provider, string, passthrough.UsageRecorder, passthrough.Admission) (bool, error)

func (h *ResponseHandler) forwardPassthrough() forwardFunc {
	if h.forward != nil {
		return h.forward
	}
	return passthrough.Forward
}

// NewResponseHandler creates the handler.
func NewResponseHandler(
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelhandler.ProviderHandler,
	providerService *domainmodel.ProviderService,
	routes responseroute.Repository,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
	modelRouter *modelrouter.Router,
	byok *orgcredential.Service,
) *ResponseHandler {
	h := &ResponseHandler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
		providers:        providerService,
		routes:           routes,
		usageTrackingSvc: usageTrackingSvc,
		usageLimitSvc:    usageLimitSvc,
		archiveService:   archiveService,
		creditGate:       creditGate,
		modelRouter:      modelroute.Of(modelRouter),
	}
	if byok != nil {
		h.byok = byok
	}
	return h
}

// CreateResponse handles POST /v1/responses.
// @Summary Create a response
// @Description Forwards an OpenAI Responses API request to the provider that serves the requested model and relays the provider's response unchanged (JSON or SSE). The body is sent byte-for-byte except that `model` is replaced by the provider's own model id. The settled generation id is returned in the `X-Tokamak-Execution-Id` header. `model` is required; requests whose output length cannot be bounded for billing are refused 422 for billed organizations.
// @Tags Responses API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Produce text/event-stream
// @Param request body object true "OpenAI Responses request; forwarded as sent"
// @Success 200 {object} object "The provider's response, unchanged"
// @Failure 400 {object} ErrorResponse "Missing body or model"
// @Failure 404 {object} ErrorResponse "Unknown model"
// @Failure 422 {object} ErrorResponse "The request cannot be bounded for billing"
// @Failure 502 {object} ErrorResponse "The provider could not be reached"
// @Router /v1/responses [post]
func (h *ResponseHandler) CreateResponse(c *gin.Context) {
	ctx := c.Request.Context()
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	middlewares.CaptureRawBody(c)
	raw, ok := middlewares.RawBody(c)
	if !ok {
		writeError(c, http.StatusBadRequest, fmt.Sprintf("request body is required and must be at most %d bytes", middlewares.MaxRawBodyBytes), "invalid_request")
		return
	}
	ctx = routingcost.WithRequest(ctx, raw)
	c.Request = c.Request.WithContext(ctx)
	model := strings.TrimSpace(passthrough.ModelOfRequest(c, raw))
	if model == "" {
		writeError(c, http.StatusBadRequest, "model is required", "invalid_request")
		return
	}
	// `tokamak/auto` becomes the catalog model the router chose; from here on
	// the request is exactly one that named it.
	resolveStart := time.Now()
	model, routeErr := modelroute.Resolve(ctx, c, h.modelRouter, model, modelrouter.DialectResponses, user.ID,
		modelroute.Options{Continuation: h.continuationOf(ctx, raw, model, user.ID)})
	if routeErr != nil {
		passthrough.ObserveModelResolution(c, resolveStart, inferencemetrics.OutcomeRejected)
		inferencemetrics.ObserveReject(inferencemetrics.StageModel, inferencemetrics.CodeModelRoutingFailed)
		var re *modelroute.Error
		if errors.As(routeErr, &re) {
			writeError(c, re.Status, re.Message, "model_routing_failed")
		} else {
			writeError(c, http.StatusServiceUnavailable, routeErr.Error(), "model_routing_failed")
		}
		return
	}

	// Only active models are served, whatever the principal.
	providerModel, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, model)
	// Only an unknown model is a 404. Any other resolver error (the alias table
	// unreachable, a database failure) is ours, and must not read as a caller
	// asking for a model that does not exist.
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, user.ID)

	// Bring your own key: the organization's own key for this model is tried
	// before the platform route (domain/orgcredential); see byokroute. The
	// response it mints lives in the org's upstream account: it is remembered
	// with that key, so follow-ups and continuations reach the same account.
	platformRoutable := err == nil && providerModel != nil && provider != nil
	passthrough.ObserveModelResolution(c, resolveStart, passthrough.ModelResolutionOutcome(err, platformRoutable))
	byokModel := model
	if platformRoutable {
		byokModel = passthrough.CanonicalModelKey(model, providerModel)
	}
	if prev := h.previousRoute(ctx, raw, user.ID); prev != nil && prev.OrgCredentialID != nil {
		byokroute.PreferCredential(c, *prev.OrgCredentialID)
	}
	route, keyUnavailable := byokroute.Lookup(ctx, h.byok, c, limitSubject, byokModel, orgcredential.DialectResponses, platformRoutable)
	if keyUnavailable {
		writeError(c, http.StatusServiceUnavailable, byokroute.UnavailableMessage, byokroute.ErrorType)
		return
	}
	if route != nil {
		handled, ferr := h.forwardOrgKey(ctx, c, user.ID, byokModel, route, limitSubject)
		switch byokroute.After(c, route, ferr) {
		case byokroute.Served:
			h.finish(c, handled, ferr)
			return
		case byokroute.FallBack:
			// run the platform path below
		case byokroute.Unavailable:
			writeError(c, http.StatusServiceUnavailable, byokroute.UnavailableMessage, byokroute.ErrorType)
			return
		}
	}

	if err != nil && !platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		log.Error().Err(err).Str("model", model).Msg("[responses] model resolution failed")
		writeError(c, http.StatusInternalServerError, "could not resolve the model", "internal_error")
		return
	}
	if err != nil || providerModel == nil || provider == nil {
		unknownmodel.Note(c, model)
		writeError(c, http.StatusNotFound, fmt.Sprintf("model not found: %s", model), "model_not_found")
		return
	}
	// Record and admit under the catalog id, not the caller's spelling (which
	// may be an alias); see passthrough.CanonicalModelKey.
	model = passthrough.CanonicalModelKey(model, providerModel)
	// Always handed to RewriteBody, which leaves an already-matching value alone.
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)

	classification := billingroute.MustLookup("POST", "/v1/responses")
	// No Claude Pool here, deliberately: pooled credentials are Anthropic
	// subscription tokens that only serve Claude Code's Messages-dialect
	// requests; the Responses dialect is OpenAI's and is always served by the
	// provider's own key.
	handled, err := h.forwardPassthrough()(ctx, c, h.forwarder, provider, "/responses",
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			h.remember(ctx, usage, provider, providerModel.ModelPublicID, user.ID, limitSubject.OrganizationID)
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, user.ID, model,
				provider.DisplayName, status, usage, ids)
		},
		passthrough.Admission{
			UpstreamModel:        upstream,
			Classification:       &classification,
			Source:               "proxy",
			Gate:                 h.creditGate,
			Limits:               h.usageLimitSvc,
			UserID:               user.ID,
			OrganizationID:       limitSubject.OrganizationID,
			ModelKey:             model,
			ProviderModel:        providerModel,
			Provider:             provider,
			EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
			Archive:              passthrough.ArchiveHook(h.archiveService, c, user.ID, model, provider.DisplayName, "responses"),
		})
	h.finish(c, handled, err)
}

// forwardOrgKey serves a create through the organization's own key, metered at
// the internal price and charged nothing (byokroute.Configure).
func (h *ResponseHandler) forwardOrgKey(ctx context.Context, c *gin.Context, userID uint, model string,
	route *orgcredential.Route, subject usagelimits.Subject) (bool, error) {
	orgID := byokroute.OrgID(c, subject)
	classification := billingroute.MustLookup("POST", "/v1/responses")
	adm := byokroute.Configure(ctx, c, h.byok, route, passthrough.Admission{
		Classification:       &classification,
		Source:               "proxy",
		Gate:                 h.creditGate,
		Limits:               h.usageLimitSvc,
		UserID:               userID,
		OrganizationID:       &orgID,
		ModelKey:             model,
		EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
		Archive:              passthrough.ArchiveHook(h.archiveService, c, userID, model, route.Alias, "responses"),
	})
	return h.forwardPassthrough()(ctx, c, h.forwarder, adm.Provider, "/responses",
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			h.rememberOrgKey(ctx, usage, route.CredentialID, model, userID, &orgID)
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
				route.Alias, status, usage, ids)
		}, adm)
}

// remember records which provider minted the response id the upstream
// reported, so the follow-up routes below can find it. Best effort: a miss
// means a later retrieve answers 404, never a wrong provider.
func (h *ResponseHandler) remember(ctx context.Context, usage *inference.PassthroughUsage, provider *domainmodel.Provider, modelPublicID string, userID uint, orgID *uint) {
	if h.routes == nil || usage == nil || usage.ResponseID == "" || provider == nil {
		return
	}
	if err := h.routes.Save(ctx, responseroute.Route{
		ResponseID: usage.ResponseID, ProviderID: provider.ID, UserID: userID, OrganizationID: orgID,
		ModelPublicID: modelPublicID,
	}); err != nil {
		log.Warn().Err(err).Str("response_id", usage.ResponseID).Msg("[responses] could not record the response route")
	}
}

// rememberOrgKey is remember for a response an organization's own key minted:
// the route names the key, not a provider row.
func (h *ResponseHandler) rememberOrgKey(ctx context.Context, usage *inference.PassthroughUsage, credentialID int64, modelPublicID string, userID uint, orgID *uint) {
	if h.routes == nil || usage == nil || usage.ResponseID == "" || credentialID == 0 {
		return
	}
	if err := h.routes.Save(ctx, responseroute.Route{
		ResponseID: usage.ResponseID, OrgCredentialID: &credentialID, UserID: userID, OrganizationID: orgID,
		ModelPublicID: modelPublicID,
	}); err != nil {
		log.Warn().Err(err).Str("response_id", usage.ResponseID).Msg("[responses] could not record the org-key response route")
	}
}

// previousRoute is the caller's route for the request's previous_response_id,
// or nil.
func (h *ResponseHandler) previousRoute(ctx context.Context, raw []byte, userID uint) *responseroute.Route {
	if h.routes == nil {
		return nil
	}
	var body struct {
		PreviousResponseID string `json:"previous_response_id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || strings.TrimSpace(body.PreviousResponseID) == "" {
		return nil
	}
	route, err := h.routes.Find(ctx, strings.TrimSpace(body.PreviousResponseID), userID)
	if err != nil {
		return nil
	}
	return route
}

// continuationOf describes the conversation a `tokamak/auto` request
// continues through previous_response_id: the provider that minted that id
// holds the conversation, and the route remembers which model answered. nil
// for any other request, or when the caller has no route for the id.
func (h *ResponseHandler) continuationOf(ctx context.Context, raw []byte, requested string, userID uint) *modelrouter.Continuation {
	if h.routes == nil || !modelrouter.IsVirtualModel(requested) {
		return nil
	}
	var body struct {
		PreviousResponseID string `json:"previous_response_id"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || strings.TrimSpace(body.PreviousResponseID) == "" {
		return nil
	}
	route, err := h.routes.Find(ctx, strings.TrimSpace(body.PreviousResponseID), userID)
	if err != nil || route == nil {
		return nil
	}
	return &modelrouter.Continuation{Model: route.ModelPublicID, ProviderID: route.ProviderID}
}

// GetResponse handles GET /v1/responses/:response_id.
// @Summary Retrieve a response
// @Description Forwards the retrieve to the provider that produced the response id and relays its answer unchanged.
// @Tags Responses API
// @Security BearerAuth
// @Produce json
// @Param response_id path string true "Response ID"
// @Success 200 {object} object "The provider's response object, unchanged"
// @Failure 404 {object} ErrorResponse "Unknown response id"
// @Router /v1/responses/{response_id} [get]
func (h *ResponseHandler) GetResponse(c *gin.Context) {
	h.forwardByID(c, "")
}

// DeleteResponse handles DELETE /v1/responses/:response_id.
// @Summary Delete a response
// @Description Forwards the delete to the provider that produced the response id and relays its answer unchanged.
// @Tags Responses API
// @Security BearerAuth
// @Produce json
// @Param response_id path string true "Response ID"
// @Success 200 {object} object "The provider's answer, unchanged"
// @Failure 404 {object} ErrorResponse "Unknown response id"
// @Router /v1/responses/{response_id} [delete]
func (h *ResponseHandler) DeleteResponse(c *gin.Context) {
	h.forwardByID(c, "")
}

// CancelResponse handles POST /v1/responses/:response_id/cancel.
// @Summary Cancel a response
// @Description Forwards the cancel to the provider that produced the response id and relays its answer unchanged.
// @Tags Responses API
// @Security BearerAuth
// @Produce json
// @Param response_id path string true "Response ID"
// @Success 200 {object} object "The provider's answer, unchanged"
// @Failure 404 {object} ErrorResponse "Unknown response id"
// @Router /v1/responses/{response_id}/cancel [post]
func (h *ResponseHandler) CancelResponse(c *gin.Context) {
	h.forwardByID(c, "/cancel")
}

// ListInputItems handles GET /v1/responses/:response_id/input_items (and the
// legacy /items spelling).
// @Summary List a response's input items
// @Description Forwards the list to the provider that produced the response id and relays its answer unchanged.
// @Tags Responses API
// @Security BearerAuth
// @Produce json
// @Param response_id path string true "Response ID"
// @Success 200 {object} object "The provider's list, unchanged"
// @Failure 404 {object} ErrorResponse "Unknown response id"
// @Router /v1/responses/{response_id}/input_items [get]
func (h *ResponseHandler) ListInputItems(c *gin.Context) {
	h.forwardByID(c, "/input_items")
}

// forwardByID resolves the provider behind a response id and forwards the
// request to it. These are not generations: nothing is admitted, metered or
// archived, and the query string is forwarded with the path.
func (h *ResponseHandler) forwardByID(c *gin.Context, suffix string) {
	ctx := c.Request.Context()
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthorized", "")
		return
	}
	responseID := strings.TrimSpace(c.Param("response_id"))
	if responseID == "" || h.routes == nil || h.providers == nil {
		writeError(c, http.StatusNotFound, "response not found", "response_not_found")
		return
	}
	route, err := h.routes.Find(ctx, responseID, user.ID)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "could not resolve the response", "internal_error")
		return
	}
	// A response is visible to the credential that created it; an unknown id and
	// somebody else's id read the same, so nothing is disclosed.
	if route == nil || route.UserID != user.ID {
		writeError(c, http.StatusNotFound, "response not found", "response_not_found")
		return
	}
	if route.OrgCredentialID != nil {
		h.forwardByIDOrgKey(c, route, suffix)
		return
	}
	// A provider deleted after minting the id leaves its routes pointing at
	// nothing: those ids answer 404 from here on, deliberately — the stored
	// response lived on that provider's account and is not reachable through any
	// other, so there is nothing to reconcile to. The retention reaper removes
	// the rows in time.
	provider, err := h.providers.GetByID(ctx, route.ProviderID)
	if err != nil || provider == nil {
		writeError(c, http.StatusNotFound, "response not found", "response_not_found")
		return
	}

	middlewares.CaptureRawBody(c)
	// These routes usually carry no body, which AllowEmptyBody permits — but a
	// body that WAS sent and could not be captured must not be forwarded as if
	// it were empty.
	if middlewares.RawBodyTooLarge(c) {
		writeError(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body must be at most %d bytes", middlewares.MaxRawBodyBytes), "request_too_large")
		return
	}
	if _, ok := middlewares.RawBody(c); !ok && c.Request.ContentLength != 0 {
		writeError(c, http.StatusBadRequest, "request body could not be read", "invalid_request")
		return
	}
	path := "/responses/" + responseID + suffix
	if q := c.Request.URL.RawQuery; q != "" {
		path += "?" + q
	}
	handled, err := passthrough.Forward(ctx, c, h.forwarder, provider, path, nil, passthrough.Admission{
		AllowEmptyBody: true,
		Source:         "proxy",
		UserID:         user.ID,
		ModelKey:       responseID,
		Provider:       provider,
	})
	h.finish(c, handled, err)
}

// responseKeyRouter resolves the org key behind a stored response
// (orgcredential.Service).
type responseKeyRouter interface {
	RouteForResponse(ctx context.Context, orgID uint, credentialID int64) (*orgcredential.Route, error)
}

// forwardByIDOrgKey forwards a follow-up to the organization key that minted
// the response. The object lives only in that upstream account, so there is
// no fallback: a key that cannot serve now answers 503 byok_key_unavailable,
// and a deleted key reads as an unknown id.
func (h *ResponseHandler) forwardByIDOrgKey(c *gin.Context, route *responseroute.Route, suffix string) {
	ctx := c.Request.Context()
	var orgID uint
	if route.OrganizationID != nil {
		orgID = *route.OrganizationID
	}
	var key *orgcredential.Route
	var err error
	if r, ok := h.byok.(responseKeyRouter); ok {
		key, err = r.RouteForResponse(ctx, orgID, *route.OrgCredentialID)
	}
	if errors.Is(err, orgcredential.ErrNoServableKey) {
		writeError(c, http.StatusServiceUnavailable, byokroute.UnavailableMessage, byokroute.ErrorType)
		return
	}
	// A failed lookup is transient: the object still exists in the org's
	// account, so it is a retryable 503, never a 404 that says it is gone.
	if err != nil {
		log.Warn().Err(err).Uint("org_id", orgID).Msg("[responses] org key lookup for a stored response failed")
		writeError(c, http.StatusServiceUnavailable, "the organization's provider key could not be looked up; retry", "service_unavailable")
		return
	}
	if key == nil {
		writeError(c, http.StatusNotFound, "response not found", "response_not_found")
		return
	}
	middlewares.CaptureRawBody(c)
	// The same preconditions as the platform path (forwardByID): a body that
	// was sent and could not be captured is not forwarded as if it were empty,
	// least of all on the organization's own key.
	if middlewares.RawBodyTooLarge(c) {
		writeError(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body must be at most %d bytes", middlewares.MaxRawBodyBytes), "request_too_large")
		return
	}
	if _, ok := middlewares.RawBody(c); !ok && c.Request.ContentLength != 0 {
		writeError(c, http.StatusBadRequest, "request body could not be read", "invalid_request")
		return
	}
	path := "/responses/" + route.ResponseID + suffix
	if q := c.Request.URL.RawQuery; q != "" {
		path += "?" + q
	}
	provider := key.Provider()
	handled, ferr := passthrough.Forward(ctx, c, h.forwarder, provider, path, nil, passthrough.Admission{
		AllowEmptyBody: true,
		Source:         "proxy",
		UserID:         route.UserID,
		ModelKey:       route.ResponseID,
		Provider:       provider,
		Credential:     key.Credential(),
	})
	h.finish(c, handled, ferr)
}

// finish renders what Forward handed back. Success means the provider's
// response has already been relayed.
func (h *ResponseHandler) finish(c *gin.Context, handled bool, err error) {
	if !handled {
		writeError(c, http.StatusInternalServerError, "request was not forwarded", "internal_error")
		return
	}
	if err == nil {
		return
	}
	if creditgate.WriteAdmissionRefusal(c, err) {
		return
	}
	var forwardErr *passthrough.ForwardError
	if errors.As(err, &forwardErr) {
		writeError(c, http.StatusBadGateway, forwardErr.ClientMessage(), "upstream_error")
		return
	}
	status := http.StatusBadRequest
	switch {
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound):
		status = http.StatusNotFound
	case platformerrors.IsErrorType(err, platformerrors.ErrorTypeForbidden):
		status = http.StatusForbidden
	}
	writeError(c, status, err.Error(), "")
}
