package models

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	requestmodels "tokamak/core/internal/requests/models"
	"tokamak/core/internal/responses"
	modelresponses "tokamak/core/internal/responses/model"
)

// catalogAdminService is what the catalog admin routes call;
// *catalogadmin.Service implements it.
type catalogAdminService interface {
	ListModels(ctx context.Context, f catalogadmin.ListFilter) ([]catalogadmin.ModelSummary, error)
	CreateModel(ctx context.Context, actorID string, in catalogadmin.CreateModelInput) (*domainmodel.ModelCatalog, error)
	GetModel(ctx context.Context, modelID uint) (*catalogadmin.ModelView, error)
	UpdateModel(ctx context.Context, actorID string, modelID uint, a catalogadmin.ModelAttributes, reason string) (*domainmodel.ModelCatalog, error)
	ChangeLifecycle(ctx context.Context, actorID string, modelID uint, to domainmodel.Lifecycle, reason string) (*domainmodel.ModelCatalog, []string, error)
	MapDiscovered(ctx context.Context, actorID string, modelID, discoveredID uint, active bool, reason string) (*domainmodel.ProviderModel, error)
	RemapDiscovered(ctx context.Context, actorID string, modelID, discoveredID, offeringID uint, reason string) (*domainmodel.ProviderModel, error)
	UpdateOffering(ctx context.Context, actorID string, offeringID uint, ch catalogadmin.OfferingChange, reason string) (*domainmodel.ProviderModel, error)
	Reorder(ctx context.Context, actorID string, modelID uint, offeringIDs []uint, reason string) (*catalogadmin.ReorderResult, error)
	SellPriceHistory(ctx context.Context, modelID uint) (*catalogadmin.SellHistory, error)
	AppendSellPriceIfOpen(ctx context.Context, actorID string, modelID uint, offeringID, expectedOpenVersionID *uint, expectedUpstream *string, price domainmodel.Pricing, reason string) (*domainmodel.SellPriceVersion, error)
	PreviewPrice(ctx context.Context, modelID uint, offeringID *uint, price domainmodel.Pricing) (*offeringprice.PreviewResult, []uint, error)
	CloseSellOverrideIfOpen(ctx context.Context, actorID string, offeringID uint, expectedOpenVersionID *uint, reason string) (*domainmodel.ProviderModel, error)
	SetUnlinkedOfferingPrice(ctx context.Context, actorID string, offeringID uint, expected domainmodel.Pricing, expectedUpstream *string, price domainmodel.Pricing, reason string) (*domainmodel.ProviderModel, error)
	CostHistory(ctx context.Context, offeringID uint) ([]domainmodel.CostVersion, error)
	AppendManualCost(ctx context.Context, actorID string, offeringID uint, price domainmodel.Pricing, reason string) (*domainmodel.CostVersion, error)
	RevertCostToSynced(ctx context.Context, actorID string, offeringID uint, reason string) (*domainmodel.ProviderModel, error)
	Discovery(ctx context.Context, view domainmodel.InboxView, providerID *uint) ([]domainmodel.InboxRow, error)
	IgnoreDiscovered(ctx context.Context, actorID string, discoveredID uint, reason string) (*domainmodel.DiscoveredModel, error)
	DecideCost(ctx context.Context, actorID string, discoveredID uint, accept bool, seen catalogadmin.SeenCosts, reason string) (*domainmodel.DiscoveredModel, error)
	OfferingViews(ctx context.Context, offerings []*domainmodel.ProviderModel) ([]catalogadmin.OfferingView, error)
}

var _ catalogAdminService = (*catalogadmin.Service)(nil)

// CatalogAdminHandler serves /v1/admin/models/manage: models, their
// provider offerings, sell prices, costs and the discovery inbox. Each route
// binds and validates its input, calls one service method and converts the
// result; the rules live in catalogadmin.
type CatalogAdminHandler struct {
	svc catalogAdminService
}

// NewCatalogAdminHandler builds the handler.
func NewCatalogAdminHandler(svc *catalogadmin.Service) *CatalogAdminHandler {
	return &CatalogAdminHandler{svc: svc}
}

// registerManageRoutes mounts the manage sub-group. Model public ids contain
// "/", so models are addressed by numeric id.
func (h *CatalogAdminHandler) registerManageRoutes(reg *contract.Registrar, policy contract.RoutePolicy) {
	m := reg.Group("manage")
	m.Register(http.MethodGet, "/models", policy, h.ListModels)
	m.Register(http.MethodPost, "/models", policy, h.CreateModel)
	m.Register(http.MethodGet, "/models/:modelId", policy, h.GetModel)
	m.Register(http.MethodPatch, "/models/:modelId", policy, h.UpdateModel)
	m.Register(http.MethodPost, "/models/:modelId/lifecycle", policy, h.ChangeLifecycle)
	m.Register(http.MethodPost, "/models/:modelId/offerings", policy, h.MapDiscovered)
	m.Register(http.MethodPut, "/models/:modelId/offering-order", policy, h.ReorderOfferings)
	m.Register(http.MethodGet, "/models/:modelId/prices", policy, h.ListSellPrices)
	m.Register(http.MethodPost, "/models/:modelId/prices", policy, h.AppendSellPrice)
	m.Register(http.MethodPost, "/models/:modelId/prices/preview", policy, h.PreviewSellPrice)
	m.Register(http.MethodPatch, "/offerings/:offeringId", policy, h.UpdateOffering)
	m.Register(http.MethodDelete, "/offerings/:offeringId/sell-override", policy, h.CloseSellOverride)
	m.Register(http.MethodPut, "/offerings/:offeringId/price", policy, h.SetUnlinkedOfferingPrice)
	m.Register(http.MethodGet, "/offerings/:offeringId/costs", policy, h.ListCosts)
	m.Register(http.MethodPost, "/offerings/:offeringId/costs", policy, h.AppendCost)
	m.Register(http.MethodDelete, "/offerings/:offeringId/costs/manual", policy, h.RevertCostToSynced)
	m.Register(http.MethodGet, "/discovery", policy, h.ListDiscovery)
	m.Register(http.MethodPost, "/discovery/:discoveredId/ignore", policy, h.IgnoreDiscovered)
	m.Register(http.MethodPost, "/discovery/:discoveredId/cost-decision", policy, h.DecideCost)
}

// ── helpers ─────────────────────────────────────────────────────────────────

func catalogActor(c *gin.Context) string {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		return strconv.FormatInt(ar.Principal.ID, 10)
	}
	return ""
}

func pathID(c *gin.Context, name string) (uint, bool) {
	v, err := strconv.ParseUint(c.Param(name), 10, 64)
	if err != nil || v == 0 {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			name+" must be a positive integer", err, "59d28ae1-45df-4a8c-8624-b68bf48ab73f"), "Invalid path parameter")
		return 0, false
	}
	return uint(v), true
}

func bindJSON(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
			"invalid request body: "+bindErrorMessage(dst, err), err, "d01bdf4b-5b13-40b8-9229-8f753f3c2003"), "Invalid request body")
		return false
	}
	return true
}

// bindErrorMessage says what is wrong with a request body in terms of its JSON
// fields. The validator's own text names Go structs, fields and tags, which
// are not the API.
func bindErrorMessage(dst any, err error) string {
	var verrs validator.ValidationErrors
	if errors.As(err, &verrs) && len(verrs) > 0 {
		msgs := make([]string, 0, len(verrs))
		for _, fe := range verrs {
			msgs = append(msgs, fieldRuleMessage(jsonPath(reflect.TypeOf(dst), fe.StructNamespace()), fe))
		}
		return strings.Join(msgs, "; ")
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return typeErrPath(reflect.TypeOf(dst), typeErr.Field) + " has the wrong type"
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the body is not valid JSON"
	}
	return "the body could not be read"
}

// typeErrPath drops the Go type names encoding/json puts in the path of a
// field that belongs to an embedded struct ("CatalogModelAttributes.display_name"
// becomes "display_name"). Segments that are real JSON names, including nested
// objects such as "token_limits.context_length", are kept.
func typeErrPath(t reflect.Type, field string) string {
	parts := strings.Split(field, ".")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		for t != nil && (t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			t = t.Elem()
		}
		if t == nil || t.Kind() != reflect.Struct {
			out = append(out, part)
			t = nil
			continue
		}
		if f, ok := t.FieldByName(part); ok && f.Anonymous && strings.Split(f.Tag.Get("json"), ",")[0] == "" {
			t = f.Type
			continue
		}
		var next reflect.Type
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if strings.Split(f.Tag.Get("json"), ",")[0] == part {
				next = f.Type
				break
			}
		}
		out = append(out, part)
		t = next
	}
	return strings.Join(out, ".")
}

// jsonPath turns a validator namespace such as
// "ReorderOfferingsRequest.OfferingIDs[1]" into "offering_ids[1]", following
// embedded structs and json tags.
func jsonPath(t reflect.Type, namespace string) string {
	parts := strings.Split(namespace, ".")
	if len(parts) > 1 {
		parts = parts[1:]
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		name, index := part, ""
		if i := strings.IndexByte(part, '['); i >= 0 {
			name, index = part[:i], part[i:]
		}
		for t != nil && (t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			t = t.Elem()
		}
		jsonName := name
		if t != nil && t.Kind() == reflect.Struct {
			if f, ok := t.FieldByName(name); ok {
				if f.Anonymous {
					// An embedded struct's fields sit at this level in JSON.
					t = f.Type
					continue
				}
				if tag := strings.Split(f.Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
					jsonName = tag
				}
				t = f.Type
			} else {
				t = nil
			}
		}
		out = append(out, jsonName+index)
	}
	return strings.Join(out, ".")
}

func fieldRuleMessage(field string, fe validator.FieldError) string {
	isText := fe.Kind() == reflect.String
	switch fe.Tag() {
	case "required":
		return field + " is required"
	case "max":
		if isText {
			return field + " must be at most " + fe.Param() + " characters"
		}
		if fe.Kind() == reflect.Slice || fe.Kind() == reflect.Array {
			return field + " must have at most " + fe.Param() + " items"
		}
		return field + " must be at most " + fe.Param()
	case "min":
		if isText {
			return field + " must be at least " + fe.Param() + " characters"
		}
		if fe.Kind() == reflect.Slice || fe.Kind() == reflect.Array {
			return field + " must have at least " + fe.Param() + " items"
		}
		return field + " must be at least " + fe.Param()
	case "oneof":
		return field + " must be one of: " + fe.Param()
	}
	return field + " is invalid"
}

func toAttributes(a requestmodels.CatalogModelAttributes) catalogadmin.ModelAttributes {
	return catalogadmin.ModelAttributes{
		DisplayName: a.DisplayName, Family: a.Family, Description: a.Description,
		ContextLength: a.ContextLength, MaxCompletionTokens: a.MaxCompletionTokens,
		SupportsImages: a.SupportsImages, SupportsEmbeddings: a.SupportsEmbeddings,
		SupportsReasoning: a.SupportsReasoning, SupportsInstruct: a.SupportsInstruct,
		SupportsAudio: a.SupportsAudio, SupportsVideo: a.SupportsVideo,
		SupportsTools: a.SupportsTools, SupportsBrowser: a.SupportsBrowser,
		RequiresFeatureFlag: a.RequiresFeatureFlag,
	}
}

func (h *CatalogAdminHandler) writeOffering(c *gin.Context, status int, pm *domainmodel.ProviderModel) {
	views, err := h.svc.OfferingViews(c.Request.Context(), []*domainmodel.ProviderModel{pm})
	if err != nil {
		responses.HandleError(c, err, "Failed to read the offering")
		return
	}
	c.JSON(status, modelresponses.BuildCatalogOfferingResponse(views[0]))
}

// ── models ──────────────────────────────────────────────────────────────────

// ListModels
// @Summary List models
// @Description Lists models with their default sell price, cost range and offering counts.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Produce json
// @Param lifecycle query string false "Filter by lifecycle: draft, live or retired"
// @Param q query string false "Substring of the public id or display name"
// @Param provider_id query int false "Only models the provider offers"
// @Success 200 {object} modelresponses.CatalogModelListResponse
// @Failure 400 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/models [get]
func (h *CatalogAdminHandler) ListModels(c *gin.Context) {
	f := catalogadmin.ListFilter{Lifecycle: domainmodel.Lifecycle(strings.TrimSpace(c.Query("lifecycle"))), Query: c.Query("q")}
	if raw := strings.TrimSpace(c.Query("provider_id")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || v == 0 {
			responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
				"provider_id must be a positive integer", err, "68e3f5a9-3f5d-4ead-97bd-dfa739db7feb"), "Invalid query parameter")
			return
		}
		id := uint(v)
		f.ProviderID = &id
	}
	rows, err := h.svc.ListModels(c.Request.Context(), f)
	if err != nil {
		responses.HandleError(c, err, "Failed to list models")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildCatalogModelList(rows))
}

// CreateModel
// @Summary Create a model
// @Description Creates a draft model, optionally prefilled from a discovered row and with a first default sell price.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param payload body requestmodels.CreateCatalogModelRequest true "Model"
// @Success 201 {object} modelresponses.CatalogModelResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse "Discovered model not found"
// @Failure 409 {object} responses.ErrorResponse "Public id is already a model or an alias"
// @Router /v1/admin/models/manage/models [post]
func (h *CatalogAdminHandler) CreateModel(c *gin.Context) {
	var req requestmodels.CreateCatalogModelRequest
	if !bindJSON(c, &req) {
		return
	}
	attrs := toAttributes(req.CatalogModelAttributes)
	publicID := req.PublicID
	attrs.PublicID = &publicID
	m, err := h.svc.CreateModel(c.Request.Context(), catalogActor(c), catalogadmin.CreateModelInput{
		ModelAttributes: attrs, DiscoveredModelID: req.DiscoveredModelID, DefaultPrice: req.DefaultPrice, Reason: req.Reason,
	})
	if err != nil {
		responses.HandleError(c, err, "Failed to create the model")
		return
	}
	c.JSON(http.StatusCreated, modelresponses.BuildCatalogModelResponse(m))
}

// GetModel
// @Summary Get a model
// @Description Returns a model and its offerings in route order, each with its sell price, cost, pause state and token limits.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Produce json
// @Param modelId path int true "Model id"
// @Success 200 {object} modelresponses.CatalogModelDetailResponse
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/models/{modelId} [get]
func (h *CatalogAdminHandler) GetModel(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	v, err := h.svc.GetModel(c.Request.Context(), id)
	if err != nil {
		responses.HandleError(c, err, "Failed to read the model")
		return
	}
	c.JSON(http.StatusOK, modelresponses.CatalogModelDetailResponse{
		Model: modelresponses.BuildCatalogModelResponse(v.Model), Offerings: modelresponses.BuildCatalogOfferingResponses(v.Offerings),
	})
}

// UpdateModel
// @Summary Update a model
// @Description Changes a model's attributes. The public id can change only while the model is a draft.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.UpdateCatalogModelRequest true "Changes"
// @Success 200 {object} modelresponses.CatalogModelResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "Public id locked or taken"
// @Router /v1/admin/models/manage/models/{modelId} [patch]
func (h *CatalogAdminHandler) UpdateModel(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.UpdateCatalogModelRequest
	if !bindJSON(c, &req) {
		return
	}
	attrs := toAttributes(req.CatalogModelAttributes)
	attrs.PublicID = req.PublicID
	m, err := h.svc.UpdateModel(c.Request.Context(), catalogActor(c), id, attrs, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to update the model")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildCatalogModelResponse(m))
}

// ChangeLifecycle
// @Summary Change a model's lifecycle
// @Description Moves a model to live or retired. Going live runs the go-live checklist; a failed check answers 409 with the list of blocks.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.ChangeLifecycleRequest true "Target lifecycle"
// @Success 200 {object} modelresponses.LifecycleResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} modelresponses.GoLiveRefusalResponse "Transition not allowed, or go-live checks failed"
// @Router /v1/admin/models/manage/models/{modelId}/lifecycle [post]
func (h *CatalogAdminHandler) ChangeLifecycle(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.ChangeLifecycleRequest
	if !bindJSON(c, &req) {
		return
	}
	m, warnings, err := h.svc.ChangeLifecycle(c.Request.Context(), catalogActor(c), id, domainmodel.Lifecycle(req.To), req.Reason)
	if err != nil {
		var gl *catalogadmin.GoLiveError
		var pe *platformerrors.PlatformError
		if errors.As(err, &gl) && errors.As(err, &pe) {
			c.AbortWithStatusJSON(http.StatusConflict, modelresponses.GoLiveRefusalResponse{
				Code: pe.GetUUID(), Error: "The model cannot go live", Message: pe.Message, Blocks: gl.Blocks, Warnings: nonNil(gl.Warnings),
			})
			return
		}
		responses.HandleError(c, err, "Failed to change the model's lifecycle")
		return
	}
	c.JSON(http.StatusOK, modelresponses.LifecycleResponse{Model: modelresponses.BuildCatalogModelResponse(m), Warnings: nonNil(warnings)})
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

// ── offerings ───────────────────────────────────────────────────────────────

// MapDiscovered
// @Summary Add an offering from a discovered model
// @Description Maps a discovered upstream model to a new offering of the model, placed last in the order. With offering_id it instead maps the row onto that existing offering of the model on the same provider, replacing the upstream id it forwards and keeping its public route, prices and state; active is then ignored and the answer is 200.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.MapDiscoveredRequest true "Discovered model"
// @Success 200 {object} modelresponses.CatalogOfferingResponse "Mapped onto the existing offering_id"
// @Success 201 {object} modelresponses.CatalogOfferingResponse
// @Failure 400 {object} responses.ErrorResponse "Invalid body, or offering_id is on another provider"
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "Already mapped, or the provider already offers this model"
// @Router /v1/admin/models/manage/models/{modelId}/offerings [post]
func (h *CatalogAdminHandler) MapDiscovered(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.MapDiscoveredRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.OfferingID != nil {
		pm, err := h.svc.RemapDiscovered(c.Request.Context(), catalogActor(c), id, req.DiscoveredModelID, *req.OfferingID, req.Reason)
		if err != nil {
			responses.HandleError(c, err, "Failed to map the discovered model onto the offering")
			return
		}
		h.writeOffering(c, http.StatusOK, pm)
		return
	}
	pm, err := h.svc.MapDiscovered(c.Request.Context(), catalogActor(c), id, req.DiscoveredModelID, req.Active, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to add the offering")
		return
	}
	h.writeOffering(c, http.StatusCreated, pm)
}

// UpdateOffering
// @Summary Update an offering
// @Description Activates, deactivates, pauses, resumes or sets the token limits of an offering.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param offeringId path int true "Offering id"
// @Param payload body requestmodels.UpdateOfferingRequest true "Changes"
// @Success 200 {object} modelresponses.CatalogOfferingResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "Would pause or deactivate the last eligible offering of a live model"
// @Router /v1/admin/models/manage/offerings/{offeringId} [patch]
func (h *CatalogAdminHandler) UpdateOffering(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	var req requestmodels.UpdateOfferingRequest
	if !bindJSON(c, &req) {
		return
	}
	pm, err := h.svc.UpdateOffering(c.Request.Context(), catalogActor(c), id,
		catalogadmin.OfferingChange{Active: req.Active, Paused: req.Paused, TokenLimits: req.TokenLimits,
			ExpectedUpstreamModelID: req.ExpectedUpstreamModelID}, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to update the offering")
		return
	}
	h.writeOffering(c, http.StatusOK, pm)
}

// ReorderOfferings
// @Summary Reorder a model's offerings
// @Description Sets the route order. offering_ids lists every offering of the model, first to serve first. Returns the first eligible offering's sell price before and after.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.ReorderOfferingsRequest true "Order"
// @Success 200 {object} modelresponses.ReorderResponse
// @Failure 400 {object} responses.ErrorResponse "Not a permutation of the model's offerings"
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/models/{modelId}/offering-order [put]
func (h *CatalogAdminHandler) ReorderOfferings(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.ReorderOfferingsRequest
	if !bindJSON(c, &req) {
		return
	}
	res, err := h.svc.Reorder(c.Request.Context(), catalogActor(c), id, req.OfferingIDs, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to reorder the offerings")
		return
	}
	views, err := h.svc.OfferingViews(c.Request.Context(), res.Offerings)
	if err != nil {
		responses.HandleError(c, err, "Failed to read the offerings")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildReorderResponse(views, res))
}

// ── prices ──────────────────────────────────────────────────────────────────

// ListSellPrices
// @Summary List a model's sell prices
// @Description Returns the default and override sell-price histories, newest first.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Produce json
// @Param modelId path int true "Model id"
// @Success 200 {object} modelresponses.SellPriceHistoryResponse
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/models/{modelId}/prices [get]
func (h *CatalogAdminHandler) ListSellPrices(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	hist, err := h.svc.SellPriceHistory(c.Request.Context(), id)
	if err != nil {
		responses.HandleError(c, err, "Failed to read the sell prices")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildSellPriceHistoryResponse(hist))
}

// AppendSellPrice
// @Summary Set a sell price
// @Description Writes a new sell-price version: the model default without offering_id, that offering's override with it. It takes effect at once. With expected_open_version_id the write is refused with 409 unless the target's open version still has that id (0: none open).
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.AppendSellPriceRequest true "Price"
// @Success 201 {object} modelresponses.SellPriceVersionResponse
// @Failure 400 {object} responses.ErrorResponse "Invalid price"
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "The open sell version is not expected_open_version_id"
// @Router /v1/admin/models/manage/models/{modelId}/prices [post]
func (h *CatalogAdminHandler) AppendSellPrice(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.AppendSellPriceRequest
	if !bindJSON(c, &req) {
		return
	}
	v, err := h.svc.AppendSellPriceIfOpen(c.Request.Context(), catalogActor(c), id, req.OfferingID, req.ExpectedOpenVersionID, req.ExpectedUpstreamModelID, req.Price, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to set the sell price")
		return
	}
	c.JSON(http.StatusCreated, modelresponses.BuildSellPriceVersionResponse(*v))
}

// PreviewSellPrice
// @Summary Preview a sell price
// @Description Re-rates the last 30 days of usage of the offerings the price would apply to, at the price in effect and at the proposed one.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param modelId path int true "Model id"
// @Param payload body requestmodels.PreviewSellPriceRequest true "Proposed price"
// @Success 200 {object} modelresponses.PricePreviewResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/models/{modelId}/prices/preview [post]
func (h *CatalogAdminHandler) PreviewSellPrice(c *gin.Context) {
	id, ok := pathID(c, "modelId")
	if !ok {
		return
	}
	var req requestmodels.PreviewSellPriceRequest
	if !bindJSON(c, &req) {
		return
	}
	res, ids, err := h.svc.PreviewPrice(c.Request.Context(), id, req.OfferingID, req.Price)
	if err != nil {
		responses.HandleError(c, err, "Failed to preview the price")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildPricePreviewResponse(res, ids))
}

// CloseSellOverride
// @Summary Remove an offering's sell price override
// @Description Closes the override, so the offering inherits the model default again. Refused with 409 unless the offering's open override is still expected_open_version_id.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param offeringId path int true "Offering id"
// @Param payload body requestmodels.CloseSellOverrideRequest true "The override read, and a reason"
// @Success 200 {object} modelresponses.CatalogOfferingResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "No override, or the open override is not expected_open_version_id"
// @Router /v1/admin/models/manage/offerings/{offeringId}/sell-override [delete]
func (h *CatalogAdminHandler) CloseSellOverride(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	var req requestmodels.CloseSellOverrideRequest
	if !bindJSON(c, &req) {
		return
	}
	pm, err := h.svc.CloseSellOverrideIfOpen(c.Request.Context(), catalogActor(c), id, req.ExpectedOpenVersionID, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to remove the override")
		return
	}
	h.writeOffering(c, http.StatusOK, pm)
}

// SetUnlinkedOfferingPrice
// @Summary Set the price of an offering with no model
// @Description Writes the price of an offering no model is linked to (for example a routing name longer than a model id, which the offerings backfill leaves unlinked); inference still routes it and charges that price. Refused with 409 for an offering of a model (use its sell price), when the offering's price is no longer expected_price, or when its key's routed offering would stop being billable.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param offeringId path int true "Offering id"
// @Param payload body requestmodels.SetUnlinkedOfferingPriceRequest true "The price read, the new price and a reason"
// @Success 200 {object} modelresponses.CatalogOfferingResponse
// @Failure 400 {object} responses.ErrorResponse "Invalid price"
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "The offering has a model, its price is not expected_price, or routing would become unbillable"
// @Router /v1/admin/models/manage/offerings/{offeringId}/price [put]
func (h *CatalogAdminHandler) SetUnlinkedOfferingPrice(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	var req requestmodels.SetUnlinkedOfferingPriceRequest
	if !bindJSON(c, &req) {
		return
	}
	pm, err := h.svc.SetUnlinkedOfferingPrice(c.Request.Context(), catalogActor(c), id, *req.ExpectedPrice, req.ExpectedUpstreamModelID, req.Price, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to set the offering's price")
		return
	}
	h.writeOffering(c, http.StatusOK, pm)
}

// ListCosts
// @Summary List an offering's costs
// @Description Returns the offering's cost versions, newest first.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Produce json
// @Param offeringId path int true "Offering id"
// @Success 200 {object} modelresponses.CostHistoryResponse
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/offerings/{offeringId}/costs [get]
func (h *CatalogAdminHandler) ListCosts(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	vs, err := h.svc.CostHistory(c.Request.Context(), id)
	if err != nil {
		responses.HandleError(c, err, "Failed to read the costs")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildCostHistoryResponse(vs))
}

// AppendCost
// @Summary Set an offering's cost
// @Description Writes a manual cost version. Refused with 409 until prices come from offerings (PRICE_SOURCE=offerings).
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param offeringId path int true "Offering id"
// @Param payload body requestmodels.AppendCostRequest true "Cost"
// @Success 201 {object} modelresponses.CostVersionResponse
// @Failure 400 {object} responses.ErrorResponse "Invalid price"
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "Before PRICE_SOURCE=offerings"
// @Router /v1/admin/models/manage/offerings/{offeringId}/costs [post]
func (h *CatalogAdminHandler) AppendCost(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	var req requestmodels.AppendCostRequest
	if !bindJSON(c, &req) {
		return
	}
	v, err := h.svc.AppendManualCost(c.Request.Context(), catalogActor(c), id, req.Price, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to set the cost")
		return
	}
	c.JSON(http.StatusCreated, modelresponses.BuildCostVersionResponse(*v))
}

// RevertCostToSynced
// @Summary Revert an offering's cost to the synced one
// @Description Closes the manual cost so the synced cost applies. Refused with 409 until PRICE_SOURCE=offerings.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param offeringId path int true "Offering id"
// @Param payload body requestmodels.CatalogReasonRequest true "Reason"
// @Success 200 {object} modelresponses.CatalogOfferingResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "No manual cost, or before PRICE_SOURCE=offerings"
// @Router /v1/admin/models/manage/offerings/{offeringId}/costs/manual [delete]
func (h *CatalogAdminHandler) RevertCostToSynced(c *gin.Context) {
	id, ok := pathID(c, "offeringId")
	if !ok {
		return
	}
	var req requestmodels.CatalogReasonRequest
	if !bindJSON(c, &req) {
		return
	}
	pm, err := h.svc.RevertCostToSynced(c.Request.Context(), catalogActor(c), id, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to revert the cost")
		return
	}
	h.writeOffering(c, http.StatusOK, pm)
}

// ── discovery ───────────────────────────────────────────────────────────────

// ListDiscovery
// @Summary List the discovery inbox
// @Description Returns one inbox view: new (neither mapped nor ignored), price_changed (a synced cost differs from the cost in effect) or gone (missed two full syncs).
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Produce json
// @Param view query string true "new, price_changed or gone"
// @Param provider_id query int false "Only this provider"
// @Success 200 {object} modelresponses.DiscoveryListResponse
// @Failure 400 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/discovery [get]
func (h *CatalogAdminHandler) ListDiscovery(c *gin.Context) {
	var providerID *uint
	if raw := strings.TrimSpace(c.Query("provider_id")); raw != "" {
		v, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || v == 0 {
			responses.HandleError(c, platformerrors.NewError(c.Request.Context(), platformerrors.LayerHandler, platformerrors.ErrorTypeValidation,
				"provider_id must be a positive integer", err, "27242818-1e13-4f8c-94a9-32d8f805e989"), "Invalid query parameter")
			return
		}
		id := uint(v)
		providerID = &id
	}
	rows, err := h.svc.Discovery(c.Request.Context(), domainmodel.InboxView(strings.TrimSpace(c.Query("view"))), providerID)
	if err != nil {
		responses.HandleError(c, err, "Failed to read the discovery inbox")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildDiscoveryListResponse(rows))
}

// IgnoreDiscovered
// @Summary Ignore a discovered model
// @Description Hides a discovered model from the new view.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param discoveredId path int true "Discovered model id"
// @Param payload body requestmodels.CatalogReasonRequest true "Reason"
// @Success 200 {object} modelresponses.DiscoveredModelResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Router /v1/admin/models/manage/discovery/{discoveredId}/ignore [post]
func (h *CatalogAdminHandler) IgnoreDiscovered(c *gin.Context) {
	id, ok := pathID(c, "discoveredId")
	if !ok {
		return
	}
	var req requestmodels.CatalogReasonRequest
	if !bindJSON(c, &req) {
		return
	}
	d, err := h.svc.IgnoreDiscovered(c.Request.Context(), catalogActor(c), id, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to ignore the discovered model")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildDiscoveredModelResponse(*d))
}

// DecideCost
// @Summary Decide on a synced price change
// @Description accept=true closes the manual cost so the synced one applies (409 until PRICE_SOURCE=offerings); accept=false keeps the manual cost. Both record the change as seen. seen_synced_cost_id and seen_effective_cost_id, when sent, must still be the row's newest synced cost and cost in force, else 409.
// @Tags Admin Model Catalog API
// @Security BearerAuth
// @Accept json
// @Produce json
// @Param discoveredId path int true "Discovered model id"
// @Param payload body requestmodels.CostDecisionRequest true "Decision"
// @Success 200 {object} modelresponses.DiscoveredModelResponse
// @Failure 400 {object} responses.ErrorResponse
// @Failure 404 {object} responses.ErrorResponse
// @Failure 409 {object} responses.ErrorResponse "Nothing to decide, or the prices changed since the row was read or since the versions sent (reload)"
// @Router /v1/admin/models/manage/discovery/{discoveredId}/cost-decision [post]
func (h *CatalogAdminHandler) DecideCost(c *gin.Context) {
	id, ok := pathID(c, "discoveredId")
	if !ok {
		return
	}
	var req requestmodels.CostDecisionRequest
	if !bindJSON(c, &req) {
		return
	}
	seen := catalogadmin.SeenCosts{SyncedCostID: req.SeenSyncedCostID, EffectiveCostID: req.SeenEffectiveCostID}
	d, err := h.svc.DecideCost(c.Request.Context(), catalogActor(c), id, *req.Accept, seen, req.Reason)
	if err != nil {
		responses.HandleError(c, err, "Failed to record the decision")
		return
	}
	c.JSON(http.StatusOK, modelresponses.BuildDiscoveredModelResponse(*d))
}
