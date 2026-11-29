package chat

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
	"tokamak/core/internal/domain/routingcost"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/inferencemetrics"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/usagetracking"
	"tokamak/core/internal/handlers/byokroute"
	"tokamak/core/internal/handlers/creditgate"
	"tokamak/core/internal/handlers/modelroute"
	modelHandler "tokamak/core/internal/handlers/models"
	"tokamak/core/internal/handlers/passthrough"
	"tokamak/core/internal/handlers/unknownmodel"
	usagelimitguard "tokamak/core/internal/handlers/usagelimitguard"
	"tokamak/core/internal/infra/inference"
	middlewares "tokamak/core/internal/middleware"
)

// providerResolver is the narrow resolution surface the handler needs. Production
// injects the concrete *ProviderHandler; tests inject a fake so the forward can be
// asserted without a database.
type providerResolver interface {
	SelectProviderModelForModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ProviderModel, *domainmodel.Provider, error)
}

// ChatHandler forwards POST /v1/chat/completions to the provider that serves the
// requested model.
//
// It is a router, not a rewriter. The caller's body goes upstream byte-for-byte
// except for the two edits passthrough.RewriteBody documents (the provider's own
// model id, and stream_options.include_usage so a stream can be metered); the
// provider's response — status, headers, JSON or SSE — comes back untouched, plus
// the X-Tokamak-Execution-Id header. What the handler does own is the routing
// decision (which provider model serves the public id), admission and settlement
// (creditgate, through passthrough.Forward) and the usage row.
//
// Everything that used to live here — prompt orchestration, server-side
// conversations, document injection, the vision fallback, message trimming,
// outbound sanitizing, catalog parameter defaults, model swaps, the synthetic
// 200 on upstream failure — was a transformation of the customer's request or
// the provider's answer, and is gone on purpose. See
// docs/architecture/overview.md, "Request fidelity".
type ChatHandler struct {
	forwarder        passthrough.Forwarder
	resolver         providerResolver
	usageTrackingSvc *usagetracking.Service
	usageLimitSvc    *usagelimits.Service
	archiveService   *archive.Service

	// creditGate is the billing admission seam. Nil is a SUPPORTED state: every
	// creditgate.Gate method is nil-safe with the pre-billing behaviour, which is
	// what keeps handler tests free of a billing stack.
	creditGate *creditgate.Gate
	// modelRouter serves `tokamak/auto` (handlers/modelroute). Nil means the
	// virtual model is unknown here, like any other unconfigured id.
	modelRouter modelroute.Router

	// byok is the organization's own provider keys (domain/orgcredential),
	// tried before the platform route; nil means Tokamak serves everything.
	byok byokroute.Router

	// forward is passthrough.Forward; nil means exactly that. A test sets it
	// to read the Admission, the one place the credit gate's and the limits'
	// model key is visible without a billing stack.
	forward forwardFunc
}

// forwardFunc is passthrough.Forward's signature.
type forwardFunc func(context.Context, *gin.Context, passthrough.Forwarder, *domainmodel.Provider, string, passthrough.UsageRecorder, passthrough.Admission) (bool, error)

func (h *ChatHandler) forwardPassthrough() forwardFunc {
	if h.forward != nil {
		return h.forward
	}
	return passthrough.Forward
}

// NewChatHandler creates a new chat handler.
func NewChatHandler(
	inferenceProvider *inference.InferenceProvider,
	providerHandler *modelHandler.ProviderHandler,
	usageTrackingSvc *usagetracking.Service,
	usageLimitSvc *usagelimits.Service,
	archiveService *archive.Service,
	creditGate *creditgate.Gate,
	modelRouter *modelrouter.Router,
	byok *orgcredential.Service,
) *ChatHandler {
	h := &ChatHandler{
		forwarder:        inferenceProvider,
		resolver:         providerHandler,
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

// Forward resolves the requested model and forwards the captured raw body to its
// provider. When it returns nil the response has already been written to c;
// when it returns an error nothing has been written and the route renders it.
func (h *ChatHandler) Forward(ctx context.Context, c *gin.Context, userID uint) error {
	raw, ok := middlewares.RawBody(c)
	if !ok || len(raw) == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			fmt.Sprintf("request body is required and must be at most %d bytes", middlewares.MaxRawBodyBytes),
			nil, "c9d0e1f2-a3b4-4c5d-6e7f-8a9b0c1d2e3f")
	}

	// The body must be one JSON object before anything is read from it: a
	// malformed body is the caller's mistake (400) even when the model it names
	// would not resolve, so resolution never turns "malformed" into "not found".
	if !passthrough.IsJSONObjectRequest(c, raw) {
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"request body must be a JSON object", nil, "3f6c1d2e-7a8b-4c9d-0e1f-2a3b4c5d6e7f")
	}

	// `model` is required. There is no server default: a router that picks a
	// model the caller did not ask for is answering a different question.
	ctx = routingcost.WithRequest(ctx, raw)
	c.Request = c.Request.WithContext(ctx)
	model := strings.TrimSpace(passthrough.ModelOfRequest(c, raw))
	if model == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"model is required", nil, "7a2b9c4d-1e3f-4a5b-8c6d-9e0f1a2b3c4d")
	}
	// `tokamak/auto` becomes the catalog model the router chose; from here on
	// the request is exactly one that named it.
	resolveStart := time.Now()
	model, err := modelroute.Resolve(ctx, c, h.modelRouter, model, modelrouter.DialectChat, userID, modelroute.Options{})
	if err != nil {
		passthrough.ObserveModelResolution(c, resolveStart, inferencemetrics.OutcomeRejected)
		inferencemetrics.ObserveReject(inferencemetrics.StageModel, inferencemetrics.CodeModelRoutingFailed)
		return err
	}

	// Only active models are served, whatever the principal: an inactive
	// model is off for API keys as well as sessions.
	providerModel, provider, err := h.resolver.SelectProviderModelForModelPublicID(ctx, model)
	limitSubject := usagelimitguard.ResolveSubject(ctx, c, h.usageLimitSvc, userID)

	// Bring your own key: the organization's own key for this model is tried
	// before the platform route (domain/orgcredential); see byokroute.
	platformRoutable := err == nil && providerModel != nil && provider != nil
	passthrough.ObserveModelResolution(c, resolveStart, passthrough.ModelResolutionOutcome(err, platformRoutable))
	byokModel := model
	if platformRoutable {
		byokModel = passthrough.CanonicalModelKey(model, providerModel)
	}
	route, keyUnavailable := byokroute.Lookup(ctx, h.byok, c, limitSubject, byokModel, orgcredential.DialectChat, platformRoutable)
	if keyUnavailable {
		writeKeyUnavailable(c)
		return nil
	}
	if route != nil {
		handled, ferr := h.forwardOrgKey(ctx, c, userID, byokModel, route, limitSubject)
		switch byokroute.After(c, route, ferr) {
		case byokroute.Served:
			if !handled {
				return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal,
					"chat completion was not forwarded", nil, "5b1e7c2a-8d3f-4e6a-9b0c-1d2e3f4a5b6c")
			}
			return ferr
		case byokroute.FallBack:
			// run the platform path below
		case byokroute.Unavailable:
			writeKeyUnavailable(c)
			return nil
		}
	}

	if err != nil {
		if platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
			unknownmodel.Note(c, model)
		}
		return platformerrors.AsError(ctx, platformerrors.LayerHandler, err, "failed to select provider model")
	}
	if providerModel == nil || provider == nil {
		unknownmodel.Note(c, model)
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeNotFound,
			fmt.Sprintf("model not found: %s", model), nil, "d0e1f2a3-b4c5-4d6e-7f8a-9b0c1d2e3f4a")
	}
	// From here on `model` is the catalog id, not the caller's spelling: the
	// request may have named an alias, and the usage row, the credit gate, the
	// limit reservation and the archive all key on model_public_id.
	model = passthrough.CanonicalModelKey(model, providerModel)

	// The provider's own id always goes to RewriteBody, which leaves a value that
	// already matches untouched. Comparing here against the TRIMMED public id
	// would let `" acme/model "` (resolved after trimming) reach the provider with
	// its whitespace when the two ids coincide.
	upstream := strings.TrimSpace(providerModel.ProviderOriginalModelID)

	classification := billingroute.MustLookup("POST", "/v1/chat/completions")

	handled, err := h.forwardPassthrough()(ctx, c, h.forwarder, provider, "/chat/completions",
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
				provider.DisplayName, status, usage, ids)
		},
		passthrough.Admission{
			UpstreamModel:     upstream,
			EnsureStreamUsage: true,
			Classification:    &classification,
			Source:            "proxy",

			Gate:                 h.creditGate,
			Limits:               h.usageLimitSvc,
			UserID:               userID,
			OrganizationID:       limitSubject.OrganizationID,
			ModelKey:             model,
			ProviderModel:        providerModel,
			Provider:             provider,
			EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
			Archive:              passthrough.ArchiveHook(h.archiveService, c, userID, model, provider.DisplayName, "chat"),
		})
	if !handled {
		// A captured body cannot decline; if it ever does, say
		// so rather than answering 200 with nothing.
		return platformerrors.NewError(ctx, platformerrors.LayerHandler, platformerrors.ErrorTypeInternal,
			"chat completion was not forwarded", nil, "e1f2a3b4-c5d6-4e7f-8a9b-0c1d2e3f4a5b")
	}
	return err
}

// forwardOrgKey serves the completion through the organization's own key,
// metered at the internal price and charged nothing (byokroute.Configure).
func (h *ChatHandler) forwardOrgKey(ctx context.Context, c *gin.Context, userID uint, model string,
	route *orgcredential.Route, subject usagelimits.Subject) (bool, error) {
	orgID := byokroute.OrgID(c, subject)
	classification := billingroute.MustLookup("POST", "/v1/chat/completions")
	adm := byokroute.Configure(ctx, c, h.byok, route, passthrough.Admission{
		EnsureStreamUsage:    true,
		Classification:       &classification,
		Source:               "proxy",
		Gate:                 h.creditGate,
		Limits:               h.usageLimitSvc,
		UserID:               userID,
		OrganizationID:       &orgID,
		ModelKey:             model,
		EstimatedInputTokens: passthrough.EstimateBodyTokens(c),
		Archive:              passthrough.ArchiveHook(h.archiveService, c, userID, model, route.Alias, "chat"),
	})
	return h.forwardPassthrough()(ctx, c, h.forwarder, adm.Provider, "/chat/completions",
		func(status int, usage *inference.PassthroughUsage, ids passthrough.UsageIdentity) bool {
			return passthrough.RecordUsage(c, h.usageTrackingSvc, h.usageLimitSvc, userID, model,
				route.Alias, status, usage, ids)
		}, adm)
}

// writeKeyUnavailable answers a request the org key could not serve when
// fallback is off, in the OpenAI error envelope.
func writeKeyUnavailable(c *gin.Context) {
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
		"message": byokroute.UnavailableMessage,
		"type":    byokroute.ErrorType,
		"code":    byokroute.ErrorType,
	}})
}
