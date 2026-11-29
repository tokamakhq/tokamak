package models

import (
	"context"
	"net/http"
	"strings"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/handlers/modelroute"
	middleware "tokamak/core/internal/middleware"
	"tokamak/core/internal/responses"
	modelresponses "tokamak/core/internal/responses/model"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

const HeaderIncludeProviderData = "X-PROVIDER-DATA"
const HeaderNativeClaudeRouting = "X-Tokamak-Native-Claude-Routing"

// accessibleModelSource is the narrow read surface ModelRoute needs to build
// the /v1/models listing. Production injects the concrete *ModelHandler; the
// listing tests inject a fake (see route_test.go).
type accessibleModelSource interface {
	BuildAccessibleProviderModels(ctx context.Context) (*domainmodel.AccessibleModels, error)
	MergeModels(providerModels []*domainmodel.ProviderModel, providerByID map[uint]*domainmodel.Provider) []*domainmodel.ProviderModel
}

type ModelRoute struct {
	modelHandler        accessibleModelSource
	modelCatalogHandler *ModelCatalogHandler
	modelProvider       *ModelProviderRoute
	authHandler         contract.AuthGate
	// autoModels lists `tokamak/auto` for organizations that may use it; nil
	// never lists it.
	autoModels autoModelSource
	// modelAliases renames listed ids and maps an aliased catalog request
	// home. Nil means "no aliases" (tests); an error from it degrades to the
	// un-aliased listing rather than failing /v1/models, because a listing
	// every OpenAI-compatible client depends on must not go down with a
	// presentation-layer table.
	modelAliases modelAliasSource
	// byokModels appends models only the caller org's own provider keys serve;
	// nil lists the platform's models alone.
	byokModels byokModelSource
}

func NewModelRoute(
	modelHandler *ModelHandler,
	modelCatalogHandler *ModelCatalogHandler,
	modelProvider *ModelProviderRoute,
	authHandler contract.AuthGate,
	modelRouter *modelrouter.Router,
	modelAliasService *domainmodel.ModelAliasService,
	byok *orgcredential.Service,
) *ModelRoute {
	route := &ModelRoute{
		modelHandler:        modelHandler,
		modelCatalogHandler: modelCatalogHandler,
		modelProvider:       modelProvider,
		authHandler:         authHandler,
	}
	if modelRouter != nil {
		route.autoModels = modelRouter
	}
	if modelAliasService != nil {
		route.modelAliases = modelAliasService
	}
	if byok != nil {
		route.byokModels = byok
	}
	return route
}

// catalogAliasTarget is the model id behind an aliased catalog request, or
// false when the request is not an alias or aliases are unavailable.
func (ModelRoute *ModelRoute) catalogAliasTarget(ctx context.Context, requested string) (string, bool) {
	if ModelRoute.modelAliases == nil {
		return "", false
	}
	target, ok, err := ModelRoute.modelAliases.Resolve(ctx, requested)
	if err != nil {
		// A catalog read stays a 404 on a miss, but an outage must be visible.
		log.Warn().Err(err).Str("requested", requested).Msg("[models] alias lookup failed; catalog lookup stays exact-only")
		return "", false
	}
	if !ok || target == "" {
		return "", false
	}
	return target, true
}

// aliasesByModel is the listing's rename map; empty when aliases are
// unconfigured or unavailable.
func (ModelRoute *ModelRoute) aliasesByModel(ctx context.Context) map[string]string {
	if ModelRoute.modelAliases == nil {
		return nil
	}
	aliases, err := ModelRoute.modelAliases.AliasesByModel(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("[models] alias lookup failed; listing without aliases")
		return nil
	}
	return aliases
}

// RegisterRouter mounts the /v1/models surface (core-owned, plan §4.2).
//
// /v1/models requires the app-user auth chain (the handler indirectly
// resolves caller-accessible providers).
//
// /v1/models/catalogs/*modelPublicId is registered without
// WithAppUserAuthChain — the parent group already runs the standard auth
// middleware, so the JWT-validated principal is present, but the handler
// does not need a fully-resolved DB user. Wildcard param name kept
// snake_case (`model_public_id`) for now because the same name appears
// on /v1/admin/models/catalogs/*modelPublicId and renaming requires
// touching both — tracked in legacy_param_grandfather.txt.
func (ModelRoute *ModelRoute) RegisterRouter(router *gin.RouterGroup) {
	reg := contract.NewRegistrar(router.Group("models"), nil, contract.ServiceCore, nil)
	authPolicy := contract.RoutePolicy{
		AuthzKind:       contract.AuthzAuthOnly,
		TargetAuthzKind: contract.AuthzAuthOnly,
		ScopeKind:       contract.ScopeOrg,
		ScopeSource:     contract.ScopeStatic,
	}
	reg.Register(http.MethodGet, "", authPolicy, ModelRoute.GetModels, ModelRoute.authHandler.RequireAuth())
	reg.Register(http.MethodGet, "/catalogs/*modelPublicId", authPolicy, ModelRoute.GetModelCatalog)

	ModelRoute.modelProvider.RegisterRouter(reg)
}

// ListModels
// @Summary List available models
// @Description Retrieves a list of available models that can be used for chat completions or other tasks. Returns either simple model list or detailed list with provider metadata based on X-PROVIDER-DATA header.
// @Tags Chat Completions API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param X-PROVIDER-DATA header string false "Set to 'true' to include provider metadata in response" Enums(true, false)
// @Success 200 {object} modelresponses.ModelResponseList "List of models (when X-PROVIDER-DATA header is not true)"
// @Success 200 {object} modelresponses.ModelWithProviderResponseList "List of models with provider metadata (when X-PROVIDER-DATA=true)"
// @Failure 500 {object} responses.ErrorResponse "Failed to retrieve models"
// @Router /v1/models [get]
//
// Sourced from the provider_models aggregation across active providers
// (ModelHandler.BuildAccessibleProviderModels). The full active catalog is
// returned; the X-PROVIDER-DATA variant emits one row per provider_model
// rather than one per merged model.
//
// An empty catalog is 200 with an empty list, not 404: a deployment with no
// providers configured yet is a normal state, and OpenAI-compatible clients
// treat a 404 here as a hard failure.
func (ModelRoute *ModelRoute) GetModels(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	includeProviderData := strings.EqualFold(reqCtx.GetHeader(HeaderIncludeProviderData), "true")

	accessibleModels, err := ModelRoute.modelHandler.BuildAccessibleProviderModels(ctx)
	if err != nil || accessibleModels == nil {
		responses.HandleError(reqCtx, err, "Failed to retrieve accessible models")
		return
	}

	providerByID := make(map[uint]*domainmodel.Provider, len(accessibleModels.Providers))
	// Advertise configuration support, not account entitlement or model access.
	// Older/unconfigured servers must not silently receive unpinned CLI runs.
	// This is an any-provider capability for this deployment, independent of
	// iteration order. Caller-organization Pool eligibility remains an inference
	// check; the signal does not expose which organization supplies discovery.
	reqCtx.Header(HeaderNativeClaudeRouting, "unconfigured")
	for _, provider := range accessibleModels.Providers {
		if provider == nil {
			continue
		}
		providerByID[provider.ID] = provider
		if provider.Active {
			if _, err := domainmodel.ParseNativeModelsConfig(provider); err == nil {
				reqCtx.Header(HeaderNativeClaudeRouting, "configured")
			}
		}
	}

	// `tokamak/auto` is listed, last, only where a request naming it would be
	// routed: the caller's organization has an enabled policy.
	autoPolicy := ModelRoute.autoModelPolicy(reqCtx)

	aliases := ModelRoute.aliasesByModel(ctx)
	if includeProviderData {
		// The provider-data rows keep the canonical id and carry the alias
		// beside it. Their consumers are admin forms (usage-limit policies
		// pick a model from them), and chat/responses admit and record
		// under the canonical id, so a policy saved on the alias would
		// never match.
		rows, err := offeringProviderRows(ctx, accessibleModels.ProviderModels)
		if err != nil {
			responses.HandleError(reqCtx, err, "Failed to read the model prices")
			return
		}
		items := modelresponses.BuildModelResponseListWithProvider(rows, providerByID, accessibleModels.Catalogs)
		for i := range items {
			items[i].Alias = aliases[items[i].ID]
		}
		// The virtual model is appended after the aliases apply: it is never
		// renamed, and an alias cannot take its id (domainmodel.ValidateAlias).
		if autoPolicy != nil {
			items = append(items, autoModelProviderRow(autoPolicy, accessibleModels.ProviderModels))
		}
		reqCtx.JSON(http.StatusOK, modelresponses.ModelWithProviderResponseList{
			Object: "list",
			Data:   items,
		})
		return
	}

	// Coding agents pick from this list, so voice-only models (Realtime,
	// transcription) stay off it: they answer only the voice routes. The
	// provider-data rows above keep them for admin forms.
	listed, err := offeringDisplayRows(ctx, textModels(accessibleModels.ProviderModels))
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to read the model prices")
		return
	}
	mergedProviderModels := ModelRoute.modelHandler.MergeModels(listed, providerByID)
	items := modelresponses.BuildModelResponseList(applyModelAliases(mergedProviderModels, aliases), providerByID, accessibleModels.Catalogs)
	items = ModelRoute.appendBYOKModels(reqCtx, items)
	if autoPolicy != nil {
		items = append(items, autoModelRow(autoPolicy, accessibleModels.ProviderModels))
	}
	reqCtx.JSON(http.StatusOK, modelresponses.ModelResponseList{
		Object: "list",
		Data:   items,
	})
}

// autoModelPolicy is the caller organization's enabled routing policy, or nil.
func (ModelRoute *ModelRoute) autoModelPolicy(reqCtx *gin.Context) *modelrouter.Policy {
	if ModelRoute.autoModels == nil {
		return nil
	}
	policy, ok := ModelRoute.autoModels.Enabled(reqCtx.Request.Context(), modelroute.OrganizationOf(reqCtx))
	if !ok {
		return nil
	}
	return policy
}

// GetModelCatalog
// @Summary Get a model catalog entry
// @Description Retrieves detailed information about a model catalog entry by its public ID (supports IDs with slashes like openrouter/nova-lite-v1)
// @Tags Model API
// @Security BearerAuth
// @Produce json
// @Param model_public_id path string true "Model Catalog Public ID (can contain slashes)"
// @Success 200 {object} modelresponses.ModelCatalogResponse "Model catalog details"
// @Failure 400 {object} responses.ErrorResponse "Invalid request"
// @Failure 404 {object} responses.ErrorResponse "Model catalog not found"
// @Failure 500 {object} responses.ErrorResponse "Internal server error"
// @Router /v1/models/catalogs/{model_public_id} [get]
func (route *ModelRoute) GetModelCatalog(reqCtx *gin.Context) {
	ctx := reqCtx.Request.Context()
	// Wildcard param includes leading slash, so trim it
	publicID := strings.TrimPrefix(reqCtx.Param("modelPublicId"), "/")
	catalog, err := route.modelCatalogHandler.GetCatalogForClient(ctx, publicID)
	// The listing may have handed the client an alias; the catalog row lives
	// under the model id. Exact id first, alias only on a miss (same rule as
	// request resolution), so an id is never shadowed.
	if err != nil && platformerrors.IsErrorType(err, platformerrors.ErrorTypeNotFound) {
		if target, ok := route.catalogAliasTarget(ctx, publicID); ok {
			catalog, err = route.modelCatalogHandler.GetCatalogForClient(ctx, target)
		}
	}
	if err != nil {
		responses.HandleError(reqCtx, err, "Failed to retrieve model catalog")
		return
	}

	// Enforce experimental access based on feature flag
	if shouldHideExperimental(reqCtx, catalog) {
		responses.HandleNewError(reqCtx, platformerrors.ErrorTypeNotFound, "model catalog not found", "c9abaf8c-f1a2-4f7a-8f04-7f0c83f3d987")
		return
	}

	reqCtx.JSON(http.StatusOK, catalog)
}

func shouldHideExperimental(c *gin.Context, catalog *modelresponses.ModelCatalogResponse) bool {
	if catalog == nil {
		return false
	}
	// Legacy experimental flag check
	if catalog.Experimental && !middleware.FeatureEnabled(c, "experimental_models") {
		return true
	}
	// New requires_feature_flag check
	if catalog.RequiresFeatureFlag != nil && *catalog.RequiresFeatureFlag != "" {
		if !middleware.FeatureEnabled(c, *catalog.RequiresFeatureFlag) {
			return true
		}
	}
	return false
}
