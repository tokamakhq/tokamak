package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/idgen"
	"tokamak/contract/utils/platformerrors"
	"tokamak/contract/utils/ptr"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/utils/httpclients/chat"
)

type ProviderModelService struct {
	providerModelRepo ProviderModelRepository
	modelCatalogRepo  ModelCatalogRepository
	bareIDs           bareIDIndex
}

func NewProviderModelService(
	providerModelRepo ProviderModelRepository,
	modelCatalogRepo ModelCatalogRepository,
) *ProviderModelService {
	return &ProviderModelService{
		providerModelRepo: providerModelRepo,
		modelCatalogRepo:  modelCatalogRepo,
	}
}

// ListActiveProviderByIDs is the /v1/models source: the active provider-model
// rows under the given providers whose catalog is itself listable. Inference
// resolution (FindActiveByModelKey) applies the same catalog check.
//
// The row's own active flag is not enough. Deactivating a catalog through
// PATCH /v1/admin/models/catalogs/*modelPublicId does not cascade to its rows
// (only bulk-toggle does), and a soft-deleted catalog leaves its rows behind,
// so without this check the listing kept advertising both.
func (s *ProviderModelService) ListActiveProviderByIDs(ctx context.Context, providerIDs []uint) ([]*ProviderModel, error) {
	rows, _, err := s.ListActiveProviderByIDsWithCatalogs(ctx, providerIDs)
	return rows, err
}

// ListActiveProviderByIDsWithCatalogs is ListActiveProviderByIDs plus the
// listable catalog rows it already read to filter them, keyed by catalog ID.
// /v1/models publishes their capabilities (vision, tools, modalities) without
// a second read.
func (s *ProviderModelService) ListActiveProviderByIDsWithCatalogs(ctx context.Context, providerIDs []uint) ([]*ProviderModel, map[uint]*ModelCatalog, error) {
	if len(providerIDs) == 0 {
		return nil, nil, nil
	}
	ids := providerIDs
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ProviderIDs: &ids,
		Active:      ptr.ToBool(true),
	}, nil)
	if err != nil {
		return nil, nil, err
	}
	return s.filterListedCatalogs(ctx, dropPaused(rows))
}

// dropPaused drops paused offerings. A paused offering keeps its active flag
// so that resuming restores it, but takes no new traffic, so every active
// lookup drops it before the catalog check and the resolution cache.
// The IncludingInactive lookups keep it.
func dropPaused(rows []*ProviderModel) []*ProviderModel {
	out := make([]*ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm != nil && pm.PausedAt == nil {
			out = append(out, pm)
		}
	}
	return out
}

// dropUnlistedCatalogs drops rows whose catalog is inactive or deleted. A row
// with no catalog has nothing to be inactive and is kept.
func (s *ProviderModelService) dropUnlistedCatalogs(ctx context.Context, rows []*ProviderModel) ([]*ProviderModel, error) {
	out, _, err := s.filterListedCatalogs(ctx, rows)
	return out, err
}

// inferenceEligible is the inference eligibility predicate over rows read
// with Active set: it drops paused rows (dropPaused) and rows whose catalog
// is not listed (ModelCatalog.Listed: inactive, which every draft and
// retired model is, or deleted). Every active inference lookup applies it;
// the caller still drops rows of an inactive provider.
func (s *ProviderModelService) inferenceEligible(ctx context.Context, rows []*ProviderModel) ([]*ProviderModel, error) {
	return s.dropUnlistedCatalogs(ctx, dropPaused(rows))
}

// FindInferenceEligible returns every row inference can route to, provider
// state aside: the active rows that pass inferenceEligible, as every active
// inference lookup filters them. The billing readiness check counts these
// rows, so a draft's active offering, which inference hides, neither fails
// boot nor is deactivated by it.
func (s *ProviderModelService) FindInferenceEligible(ctx context.Context) ([]*ProviderModel, error) {
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{Active: ptr.ToBool(true)}, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find provider models")
	}
	return s.inferenceEligible(ctx, rows)
}

// filterListedCatalogs is dropUnlistedCatalogs returning the listable catalogs
// too, keyed by ID.
func (s *ProviderModelService) filterListedCatalogs(ctx context.Context, rows []*ProviderModel) ([]*ProviderModel, map[uint]*ModelCatalog, error) {
	if s.modelCatalogRepo == nil {
		return rows, nil, nil
	}
	seen := map[uint]bool{}
	catalogIDs := []uint{}
	for _, pm := range rows {
		if pm != nil && pm.ModelCatalogID != nil && !seen[*pm.ModelCatalogID] {
			seen[*pm.ModelCatalogID] = true
			catalogIDs = append(catalogIDs, *pm.ModelCatalogID)
		}
	}
	if len(catalogIDs) == 0 {
		return rows, nil, nil
	}
	// A soft-deleted catalog is simply absent from this read.
	catalogs, err := s.modelCatalogRepo.FindByIDs(ctx, catalogIDs)
	if err != nil {
		return nil, nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check model catalog status")
	}
	listed := make(map[uint]*ModelCatalog, len(catalogs))
	for _, catalog := range catalogs {
		if catalog.Listed() {
			listed[catalog.ID] = catalog
		}
	}
	out := make([]*ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm == nil {
			continue
		}
		if pm.ModelCatalogID != nil && listed[*pm.ModelCatalogID] == nil {
			continue
		}
		out = append(out, pm)
	}
	return out, listed, nil
}

// FindActiveByModelKey is the inference resolution read: the active rows for a
// model key whose catalog is itself active and not deleted. It applies the
// same catalog check as the /v1/models listing, so a model the listing hides
// is not served by id either.
func (s *ProviderModelService) FindActiveByModelKey(ctx context.Context, modelPublicID string) ([]*ProviderModel, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil
	}
	key := strings.TrimSpace(modelPublicID)
	active := ptr.ToBool(true)
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ModelPublicID: &key,
		Active:        active,
	}, modelKeyOrder())
	if err != nil {
		return nil, err
	}
	return s.inferenceEligible(ctx, rows)
}

// modelKeyOrder orders a model-key lookup by id, ascending. Routing breaks a
// tie between equally priced rows by their order, so the order must be the
// same on every read: the exact-key and the bare-key lookups both use it,
// the catalog checks sort their candidates the same way (RoutedOffering),
// and the catalog backfill ranks rows in the same order.
func modelKeyOrder() *query.Pagination {
	return &query.Pagination{Order: "asc"}
}

// FindActiveByProviderOriginalModelID is FindActiveByModelKey keyed by the
// upstream's own model id, with the same catalog check.
func (s *ProviderModelService) FindActiveByProviderOriginalModelID(ctx context.Context, originalModelID string) ([]*ProviderModel, error) {
	if strings.TrimSpace(originalModelID) == "" {
		return nil, nil
	}
	key := strings.TrimSpace(originalModelID)
	active := ptr.ToBool(true)
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ProviderOriginalModelID: &key,
		Active:                  active,
	}, nil)
	if err != nil {
		return nil, err
	}
	return s.inferenceEligible(ctx, rows)
}

func (s *ProviderModelService) FindByModelKey(ctx context.Context, modelPublicID string) ([]*ProviderModel, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil
	}
	key := strings.TrimSpace(modelPublicID)
	// No order, as in the legacy lookup: the analytics estimator
	// (pricing.DBSource.resolve) prices at the first priced row in the
	// database's order, so ordering here would change the estimate. Only the
	// routing lookups order by id (modelKeyOrder); the model-wide rate
	// (ModelKeyRate) does not depend on the order.
	return s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ModelPublicID: &key,
	}, nil)
}

// FindByBareModelKey returns the rows of every catalog id that carries
// `bare`, an id sent without a vendor namespace, under exactly one:
// "gpt-6-astra" finds "openai/gpt-6-astra". Clients with a built-in model
// list send such ids; the Codex app's picker is one. Matching is
// case-insensitive. Nothing is returned for a namespaced or empty id.
//
// The rows may carry several ids. The caller decides, after its servable
// provider filter, whether exactly one remains: an ambiguous id is never
// guessed, and a row no provider can serve must not make it ambiguous.
//
// Like FindActiveByModelKey, only active rows whose catalog is listed count.
// There is no inactive variant: the bare step serves inference only.
func (s *ProviderModelService) FindByBareModelKey(ctx context.Context, bare string) ([]*ProviderModel, error) {
	ids, err := s.bareIDs.lookup(ctx, bare, time.Now(), s.providerModelRepo.ListModelPublicIDs)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	// In id order like the exact-key lookup (modelKeyOrder): routing breaks
	// a tie between equally priced rows by their order, and the catalog
	// checks judge the rows in id order (RoutedOffering), so a bare id must
	// select the offering the checks judged.
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ModelPublicIDs: &ids,
		Active:         ptr.ToBool(true),
	}, modelKeyOrder())
	if err != nil {
		return nil, err
	}
	matched := make([]*ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm != nil && slices.Contains(ids, pm.ModelPublicID) {
			matched = append(matched, pm)
		}
	}
	return s.inferenceEligible(ctx, matched)
}

func (s *ProviderModelService) FindByProviderOriginalModelID(ctx context.Context, originalModelID string) ([]*ProviderModel, error) {
	if strings.TrimSpace(originalModelID) == "" {
		return nil, nil
	}
	key := strings.TrimSpace(originalModelID)
	return s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ProviderOriginalModelID: &key,
	}, nil)
}

func (s *ProviderModelService) FindActiveByProviderIDsAndKey(ctx context.Context, providerIDs []uint, modelPublicID string) ([]*ProviderModel, error) {
	if strings.TrimSpace(modelPublicID) == "" {
		return nil, nil
	}
	ids := providerIDs
	key := strings.TrimSpace(modelPublicID)
	active := ptr.ToBool(true)
	rows, err := s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		ProviderIDs:   &ids,
		ModelPublicID: &key,
		Active:        active,
	}, nil)
	if err != nil {
		return nil, err
	}
	return dropPaused(rows), nil
}

func (s *ProviderModelService) UpsertProviderModel(ctx context.Context, provider *Provider, catalog *ModelCatalog, model chat.Model) (*ProviderModel, error) {
	return s.UpsertProviderModelWithOptions(ctx, provider, catalog, model, false)
}

func (s *ProviderModelService) UpsertProviderModelWithOptions(ctx context.Context, provider *Provider, catalog *ModelCatalog, model chat.Model, autoEnableNewModels bool) (*ProviderModel, error) {
	originalModelID := strings.TrimSpace(model.ID)
	if originalModelID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "model identifier missing", nil, "aa85b5ad-cc4a-4b24-ae35-f260163768ff")
	}

	// Generate ModelPublicID using NormalizeModelKey which returns vendor/model format
	kind := ProviderKind(provider.Kind)
	modelPublicID := NormalizeModelKey(kind, originalModelID)

	filter := ProviderModelFilter{
		ProviderID:    ptr.ToUint(provider.ID),
		ModelPublicID: &modelPublicID,
	}
	existing, err := s.providerModelRepo.FindByFilter(ctx, filter, &query.Pagination{Limit: ptr.ToInt(1)})
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find existing provider model")
	}

	var catalogID *uint
	if catalog != nil {
		catalogID = &catalog.ID
	}

	if len(existing) > 0 {
		pm := existing[0]
		if NativeModelsEnabled(provider) && pm.ProviderOriginalModelID != originalModelID {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
				"native sync cannot change or reuse a model alias pointing at a different upstream model", nil, "015f8fb5-9bbc-4056-bc16-463fa43dbcb6")
		}
		updateProviderModelFromRaw(pm, provider, catalog, model)
		if err := pm.Validate(); err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), nil, "validation-failed")
		}
		if NativeModelsEnabled(provider) {
			updater, ok := s.providerModelRepo.(interface {
				UpdateDiscovered(context.Context, *ProviderModel) error
			})
			if !ok {
				return nil, fmt.Errorf("native model repository does not support discovery updates")
			}
			if err := updater.UpdateDiscovered(ctx, pm); err != nil {
				return nil, err
			}
			return pm, nil
		}
		// Legacy sync writes the listed price with native sync's conditional
		// write: only while the row is 'synced' at write time, and never the
		// pricing_source of this read. A listing without price lines
		// writes no price: pm's is then the rate this read saw, which a
		// newer synced rate may already have replaced.
		updater, ok := s.providerModelRepo.(interface {
			UpdateListed(context.Context, *ProviderModel, bool) error
		})
		if !ok {
			return nil, fmt.Errorf("provider model repository does not support listed updates")
		}
		priced := len(extractPricing(model.Raw["pricing"]).Lines) > 0
		if err := updater.UpdateListed(ctx, pm, priced); err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to update provider model")
		}
		return pm, nil
	}

	publicID, err := idgen.GenerateSecureID("pmdl", 16)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to generate provider model ID")
	}

	pm := buildProviderModelFromRaw(provider, catalogID, model)
	pm.PublicID = publicID

	pm.Active = autoEnableNewModels
	// Native discovery may create a route for a previously known catalog.
	// An operator's catalog disable must win over automatic activation.
	if NativeModelsEnabled(provider) && catalog != nil && catalog.Active != nil && !*catalog.Active {
		pm.Active = false
	}

	// Validate before creating
	if err := pm.Validate(); err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), nil, "validation-failed")
	}

	if err := s.providerModelRepo.Create(ctx, pm); err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to create provider model")
	}
	return pm, nil
}

func (s *ProviderModelService) FindByPublicID(ctx context.Context, publicID string) (*ProviderModel, error) {
	if publicID == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider model public ID is required", nil, "f7cdce27-bfed-48c2-a966-14549a666f6a")
	}

	return s.providerModelRepo.FindByPublicID(ctx, publicID)
}

// FindByID finds a provider model by its internal ID
func (s *ProviderModelService) FindByID(ctx context.Context, id uint) (*ProviderModel, error) {
	if id == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider model ID is required", nil, "8a1b2c3d-4e5f-6a7b-8c9d-0e1f2a3b4c5d")
	}

	return s.providerModelRepo.FindByID(ctx, id)
}

// FindByIDs finds provider models by their internal IDs
func (s *ProviderModelService) FindByIDs(ctx context.Context, ids []uint) ([]*ProviderModel, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	return s.providerModelRepo.FindByFilter(ctx, ProviderModelFilter{
		IDs: &ids,
	}, nil)
}

func (s *ProviderModelService) Update(ctx context.Context, providerModel *ProviderModel) (*ProviderModel, error) {
	if providerModel == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider model cannot be nil", nil, "45c19f50-e0d1-4745-b6c4-be6de6ce0ec0")
	}

	// Validate before updating
	if err := providerModel.Validate(); err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), nil, "validation-failed")
	}

	if providerModel.Active && providerModel.ModelCatalogID != nil {
		catalog, err := s.modelCatalogRepo.FindByID(ctx, *providerModel.ModelCatalogID)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to check catalog status")
		}

		if catalog != nil && catalog.Active != nil && !*catalog.Active {
			providerModel.Active = false
		}
	}

	if err := s.providerModelRepo.Update(ctx, providerModel); err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to update provider model")
	}

	return providerModel, nil
}

// UpdateEditableColumns validates the row and writes only the named columns,
// each one of ProviderModelEditableColumns.
func (s *ProviderModelService) UpdateEditableColumns(ctx context.Context, providerModel *ProviderModel, columns []string) error {
	if providerModel == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider model cannot be nil", nil, "eb43f8cd-bab4-4cb6-adb0-71572ecae636")
	}
	if err := providerModel.Validate(); err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, err.Error(), nil, "0bbf6473-5206-47e4-92e2-07c6b6c14661")
	}
	if err := s.providerModelRepo.UpdateEditableColumns(ctx, providerModel, columns); err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to update provider model")
	}
	return nil
}

func (s *ProviderModelService) FindByFilter(ctx context.Context, filter ProviderModelFilter) ([]*ProviderModel, error) {
	models, err := s.providerModelRepo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find provider models")
	}
	return models, nil
}

func (s *ProviderModelService) FindByFilterWithPagination(ctx context.Context, filter ProviderModelFilter, pagination *query.Pagination) ([]*ProviderModel, error) {
	models, err := s.providerModelRepo.FindByFilter(ctx, filter, pagination)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find provider models")
	}
	return models, nil
}

func (s *ProviderModelService) Count(ctx context.Context, filter ProviderModelFilter) (int64, error) {
	count, err := s.providerModelRepo.Count(ctx, filter)
	if err != nil {
		return 0, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to count provider models")
	}
	return count, nil
}

func (s *ProviderModelService) BatchUpdateActive(ctx context.Context, filter ProviderModelFilter, active bool) (int64, error) {
	rowsAffected, err := s.providerModelRepo.BatchUpdateActive(ctx, filter, active)
	if err != nil {
		return 0, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to batch update active status")
	}

	return rowsAffected, nil
}

// FindCatalogByID returns a model catalog by ID (used for applying defaults).
func (s *ProviderModelService) FindCatalogByID(ctx context.Context, id uint) (*ModelCatalog, error) {
	if id == 0 {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "model catalog ID is required", nil, "c9bde6a4-6bd1-4f8e-97df-e7b03c3f6f73")
	}

	catalog, err := s.modelCatalogRepo.FindByID(ctx, id)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find model catalog by ID")
	}
	return catalog, nil
}

func (s *ProviderModelService) BatchUpdateModelDisplayName(ctx context.Context, filter ProviderModelFilter, modelDisplayName string) (int64, error) {
	rowsAffected, err := s.providerModelRepo.BatchUpdateModelDisplayName(ctx, filter, modelDisplayName)
	if err != nil {
		return 0, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to batch update model display name")
	}
	return rowsAffected, nil
}

func (s *ProviderModelService) DeleteByProviderID(ctx context.Context, providerID uint) error {
	if providerID == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider_id is required", nil, "1d0c2ebe-1585-45e6-bfb4-0e6ec98e7e2b")
	}

	filter := ProviderModelFilter{
		ProviderID: &providerID,
	}
	models, err := s.providerModelRepo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find provider models for deletion")
	}

	for _, model := range models {
		if err := s.providerModelRepo.DeleteByID(ctx, model.ID); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, fmt.Sprintf("failed to delete provider model %d", model.ID))
		}
	}

	return nil
}

func buildProviderModelFromRaw(provider *Provider, catalogID *uint, model chat.Model) *ProviderModel {
	pricing := extractPricing(model.Raw["pricing"])
	tokenLimits := extractTokenLimits(model.Raw)
	reasoningMeta := extractReasoningMetadata(model)
	providerFlags := extractProviderFlags(model)

	supportsAuto := false
	if reasoningMeta.SupportsAutoMode != nil {
		supportsAuto = *reasoningMeta.SupportsAutoMode
	}
	supportsThinking := false
	if reasoningMeta.SupportsThinkingMode != nil {
		supportsThinking = *reasoningMeta.SupportsThinkingMode
	}

	modelDisplayName := getModelDisplayName(model)

	// Extract category and ordering
	category := extractCategoryFromModel(model)
	categoryOrder := extractCategoryOrder(model)
	modelOrder := extractModelOrder(model)

	// Log missing critical fields
	if model.DisplayName == "" && model.ID != "" {
		log.Warn().
			Str("model_id", model.ID).
			Str("provider", string(provider.Kind)).
			Msg("Model missing display_name")
	}
	if len(pricing.Lines) == 0 {
		log.Debug().
			Str("model_id", model.ID).
			Msg("Model missing pricing data")
	}

	// Generate ModelPublicID using NormalizeModelKey which returns canonical vendor/model format
	kind := ProviderKind(provider.Kind)
	modelPublicID := NormalizeModelKey(kind, model.ID)
	// if modelPublicID contains string "jan", set category to "jan"
	if strings.Contains(modelPublicID, "jan") {
		category = "jan"
	}

	pm := &ProviderModel{
		OrganizationID:          provider.OrganizationID,
		ProviderID:              provider.ID,
		Kind:                    kind,
		ModelCatalogID:          catalogID,
		ModelPublicID:           modelPublicID,
		ProviderOriginalModelID: model.ID,
		ModelDisplayName:        modelDisplayName,
		Category:                category,
		CategoryOrderNumber:     categoryOrder,
		ModelOrderNumber:        modelOrder,
		Pricing:                 pricing,
		TokenLimits:             tokenLimits,
		SupportsAutoMode:        supportsAuto,
		SupportsThinkingMode:    supportsThinking,
		Active:                  false,
	}
	applyReasoningMetadata(pm, reasoningMeta, false)
	pm.ProviderFlags = providerFlags
	return pm
}

func updateProviderModelFromRaw(pm *ProviderModel, provider *Provider, catalog *ModelCatalog, model chat.Model) {
	pm.Kind = ProviderKind(provider.Kind) // Update Kind field to match provider

	// Update catalog ID
	if catalog != nil {
		pm.ModelCatalogID = &catalog.ID
	} else {
		pm.ModelCatalogID = nil
	}

	// Only update ModelDisplayName if catalog hasn't been manually updated
	// If catalog.Status == "updated", preserve existing ModelDisplayName to respect admin changes
	if catalog == nil || catalog.Status != ModelCatalogStatusUpdated {
		pm.ModelDisplayName = getModelDisplayName(model)
	}
	// else: preserve existing pm.ModelDisplayName

	// Only update pricing if new data is available (preserve existing pricing)
	newPricing := extractPricing(model.Raw["pricing"])
	if len(newPricing.Lines) > 0 {
		pm.Pricing = newPricing
	}

	pm.TokenLimits = extractTokenLimits(model.Raw)
	reasoningMeta := extractReasoningMetadata(model)
	applyReasoningMetadata(pm, reasoningMeta, true)

	if !NativeModelsEnabled(provider) {
		pm.Category = extractCategoryFromModel(model)
		pm.CategoryOrderNumber = extractCategoryOrder(model)
		pm.ModelOrderNumber = extractModelOrder(model)
	}

	flags := extractProviderFlags(model)
	if len(flags) > 0 {
		pm.ProviderFlags = flags
	}

	// Don't update Active field - keep existing value for already-synced models
	pm.UpdatedAt = time.Now().UTC()
}

func extractPricing(value any) Pricing {
	if verified, ok := value.(Pricing); ok {
		return verified
	}
	pricing := Pricing{}
	pricingMap, ok := value.(map[string]any)
	if !ok {
		return pricing
	}

	if lines, ok := pricingMap["lines"].([]any); ok {
		for _, line := range lines {
			lineMap, ok := line.(map[string]any)
			if !ok {
				continue
			}
			unitStr, _ := getString(lineMap, "unit")
			amount, ok := floatFromAny(lineMap["amount"])
			if !ok {
				continue
			}
			pricing.Lines = append(pricing.Lines, PriceLine{
				Unit:     PriceUnit(strings.ToLower(strings.TrimSpace(unitStr))),
				Amount:   MicroUSD(int64(amount * 1_000_000)),
				Currency: "USD",
			})
		}
	}

	return pricing
}

func extractTokenLimits(raw map[string]any) *TokenLimits {
	if raw == nil {
		return nil
	}

	limitsMap := raw
	if nested, ok := raw["token_limits"].(map[string]any); ok {
		limitsMap = nested
	}

	hasContextLength := false
	hasMaxCompletion := false
	limits := TokenLimits{}

	if contextLen, ok := floatFromAny(limitsMap["context_length"]); ok {
		limits.ContextLength = int(contextLen)
		hasContextLength = true
	} else if contextLen, ok := floatFromAny(raw["context_length"]); ok {
		limits.ContextLength = int(contextLen)
		hasContextLength = true
	}
	if maxCompletion, ok := floatFromAny(limitsMap["max_completion_tokens"]); ok {
		limits.MaxCompletionTokens = int(maxCompletion)
		hasMaxCompletion = true
	} else if maxCompletion, ok := floatFromAny(raw["max_completion_tokens"]); ok {
		limits.MaxCompletionTokens = int(maxCompletion)
		hasMaxCompletion = true
	}

	// Return nil only if no token limit data exists at all
	if !hasContextLength && !hasMaxCompletion {
		return nil
	}
	return &limits
}

func (s *ProviderModelService) FindModelCountsByProviderIDs(ctx context.Context, providerIDs []uint) (map[uint]int64, error) {
	counts := make(map[uint]int64)

	for _, providerID := range providerIDs {
		filter := ProviderModelFilter{
			ProviderID: &providerID,
		}
		count, err := s.providerModelRepo.Count(ctx, filter)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, fmt.Sprintf("failed to count models for provider %d", providerID))
		}
		counts[providerID] = count
	}

	return counts, nil
}

func (s *ProviderModelService) FindActiveModelCountsByProviderIDs(ctx context.Context, providerIDs []uint) (map[uint]int64, error) {
	counts := make(map[uint]int64)

	for _, providerID := range providerIDs {
		active := true
		filter := ProviderModelFilter{
			ProviderID: &providerID,
			Active:     &active,
		}
		count, err := s.providerModelRepo.Count(ctx, filter)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, fmt.Sprintf("failed to count active models for provider %d", providerID))
		}
		counts[providerID] = count
	}

	return counts, nil
}

// getModelDisplayName returns the best available display name for a model
func getModelDisplayName(model chat.Model) string {
	if model.DisplayName != "" {
		return model.DisplayName
	}
	if model.Name != "" {
		return model.Name
	}
	if model.ID != "" {
		return model.ID
	}
	// Fallback to canonical slug or generate unique name
	if model.CanonicalSlug != "" {
		return model.CanonicalSlug
	}
	return "Unnamed Model"
}

// extractCategoryFromModel extracts category from provider API with legacy fallback
func extractCategoryFromModel(model chat.Model) string {
	// Priority 1: Use category from provider API if available
	if cat, ok := getString(model.Raw, "category"); ok && cat != "" {
		return cat
	}

	// Priority 2: Check for "top_provider" field (OpenRouter-specific)
	if topProvider, ok := model.Raw["top_provider"].(map[string]any); ok {
		if cat, ok := getString(topProvider, "category"); ok && cat != "" {
			return cat
		}
	}

	// Priority 3: Legacy fallback - infer from model properties
	return inferLegacyCategory(model)
}

// inferLegacyCategory infers category from model capabilities when provider doesn't supply it
func inferLegacyCategory(model chat.Model) string {

	// Check for reasoning models
	if containsString(extractStringSlice(model.Raw["supported_parameters"]), "include_reasoning") {
		return "Reasoning"
	}

	// Check for embedding models
	if detectEmbeddingSupport(model.ID, model.Raw) {
		return "Embedding"
	}

	inputModalities := extractStringSliceFromMap(model.Raw, "architecture", "input_modalities")
	outputModalities := extractStringSliceFromMap(model.Raw, "architecture", "output_modalities")

	// Check for image generation models
	if containsString(outputModalities, "image") {
		return "Image Generation"
	}

	// Check for vision models (input images but no output)
	if containsString(inputModalities, "image") && !containsString(outputModalities, "image") {
		return "Vision"
	}

	// Check for audio models
	if containsString(inputModalities, "audio") || containsString(outputModalities, "audio") {
		return "Audio"
	}

	// Check for video models
	if containsString(inputModalities, "video") || containsString(outputModalities, "video") {
		return "Video"
	}

	// Default to legacy for text-based models
	return "legacy"
}

// extractCategoryOrder extracts category ordering from provider API
func extractCategoryOrder(model chat.Model) int {
	// Try to get from provider API
	if order, ok := floatFromAny(model.Raw["category_order"]); ok {
		return int(order)
	}
	if order, ok := floatFromAny(model.Raw["category_order_number"]); ok {
		return int(order)
	}
	return 0
}

// extractModelOrder extracts model ordering from provider API
func extractModelOrder(model chat.Model) int {
	// Try to get from provider API
	if order, ok := floatFromAny(model.Raw["model_order"]); ok {
		return int(order)
	}
	if order, ok := floatFromAny(model.Raw["model_order_number"]); ok {
		return int(order)
	}
	return 0
}

type ReasoningMetadata struct {
	SupportsThinkingMode    *bool
	SupportsAutoMode        *bool
	DefaultConversationMode string
	ReasoningConfig         *ReasoningConfig
}

func extractReasoningMetadata(model chat.Model) ReasoningMetadata {
	meta := ReasoningMetadata{}
	rawReasoning, _ := model.Raw["reasoning"].(map[string]any)
	rawThinking, _ := model.Raw["thinking"].(map[string]any)
	supportedParams := extractStringSlice(model.Raw["supported_parameters"])

	setBool := func(target **bool, value any) {
		if b, ok := boolFromAny(value); ok {
			*target = ptr.ToBool(b)
		}
	}

	// Initialize reasoning config
	config := &ReasoningConfig{}
	hasReasoningConfig := false

	if rawReasoning != nil {
		setBool(&meta.SupportsAutoMode, rawReasoning["auto"])
		setBool(&meta.SupportsAutoMode, rawReasoning["supports_auto"])
		setBool(&meta.SupportsThinkingMode, rawReasoning["thinking"])
		setBool(&meta.SupportsThinkingMode, rawReasoning["supports_thinking"])

		if defaultMode, ok := getString(rawReasoning, "default_mode"); ok {
			meta.DefaultConversationMode = defaultMode
		} else if defaultMode, ok := getString(rawReasoning, "default_conversation_mode"); ok {
			meta.DefaultConversationMode = defaultMode
		}

		// Extract default effort
		if defEffort, ok := getString(rawReasoning, "default_effort"); ok {
			config.DefaultEffort = defEffort
			hasReasoningConfig = true
		}
		if defEffort, ok := getString(rawReasoning, "reasoning_default_effort"); ok && config.DefaultEffort == "" {
			config.DefaultEffort = defEffort
			hasReasoningConfig = true
		}

		// Extract effort levels
		if effortLevels := extractStringSlice(rawReasoning["effort_levels"]); len(effortLevels) > 0 {
			config.EffortLevels = effortLevels
			hasReasoningConfig = true
		}
		if len(config.EffortLevels) == 0 {
			if effortLevels := extractStringSlice(rawReasoning["reasoning_effort_levels"]); len(effortLevels) > 0 {
				config.EffortLevels = effortLevels
				hasReasoningConfig = true
			}
		}

		// Extract max tokens
		if maxTokens, ok := floatFromAny(rawReasoning["max_tokens"]); ok {
			mt := int(maxTokens)
			config.MaxTokens = &mt
			hasReasoningConfig = true
		}
		if maxTokens, ok := floatFromAny(rawReasoning["reasoning_max_tokens"]); ok && config.MaxTokens == nil {
			mt := int(maxTokens)
			config.MaxTokens = &mt
			hasReasoningConfig = true
		}

		// Extract latency hint
		if latency, ok := floatFromAny(rawReasoning["latency_hint_ms"]); ok {
			l := int(latency)
			config.LatencyHintMs = &l
			hasReasoningConfig = true
		}
		if latency, ok := floatFromAny(rawReasoning["latency_ms"]); ok && config.LatencyHintMs == nil {
			l := int(latency)
			config.LatencyHintMs = &l
			hasReasoningConfig = true
		}

		// Extract price multiplier
		if multiplier, ok := floatFromAny(rawReasoning["price_multiplier"]); ok {
			config.PriceMultiplier = &multiplier
			hasReasoningConfig = true
		} else if multiplier, ok := floatFromAny(rawReasoning["reasoning_price_multiplier"]); ok {
			config.PriceMultiplier = &multiplier
			hasReasoningConfig = true
		}

		// Extract mode display
		if modeDisplay := extractReasoningModeDisplay(rawReasoning["modes"]); len(modeDisplay) > 0 {
			config.ModeDisplay = modeDisplay
			hasReasoningConfig = true
		}
		if len(config.ModeDisplay) == 0 {
			if modeDisplay := extractReasoningModeDisplay(rawReasoning["mode_display"]); len(modeDisplay) > 0 {
				config.ModeDisplay = modeDisplay
				hasReasoningConfig = true
			}
		}
	}

	if rawThinking != nil {
		setBool(&meta.SupportsThinkingMode, rawThinking["enabled"])

		if maxTokens, ok := floatFromAny(rawThinking["max_tokens"]); ok && config.MaxTokens == nil {
			mt := int(maxTokens)
			config.MaxTokens = &mt
			hasReasoningConfig = true
		}
		if latency, ok := floatFromAny(rawThinking["latency_ms"]); ok && config.LatencyHintMs == nil {
			l := int(latency)
			config.LatencyHintMs = &l
			hasReasoningConfig = true
		}
	}

	if meta.SupportsThinkingMode == nil && containsString(supportedParams, "reasoning_effort") {
		meta.SupportsThinkingMode = ptr.ToBool(true)
	}
	if meta.SupportsAutoMode == nil && containsString(supportedParams, "auto") {
		meta.SupportsAutoMode = ptr.ToBool(true)
	}

	// Only set reasoning config if we extracted any data
	if hasReasoningConfig {
		meta.ReasoningConfig = config
	}

	return meta
}

func applyReasoningMetadata(pm *ProviderModel, meta ReasoningMetadata, preserveExisting bool) {
	if preserveExisting {
		if meta.SupportsAutoMode != nil {
			pm.SupportsAutoMode = *meta.SupportsAutoMode
		}
		if meta.SupportsThinkingMode != nil {
			pm.SupportsThinkingMode = *meta.SupportsThinkingMode
		}
	} else {
		pm.SupportsAutoMode = boolOrDefault(meta.SupportsAutoMode, pm.SupportsAutoMode)
		pm.SupportsThinkingMode = boolOrDefault(meta.SupportsThinkingMode, pm.SupportsThinkingMode)
	}

	if meta.DefaultConversationMode != "" {
		pm.DefaultConversationMode = normalizeConversationMode(meta.DefaultConversationMode, pm.DefaultConversationMode)
	} else if !preserveExisting && pm.DefaultConversationMode == "" {
		pm.DefaultConversationMode = "standard"
	}

	// Apply reasoning config
	if meta.ReasoningConfig != nil {
		pm.ReasoningConfig = meta.ReasoningConfig
	} else if !preserveExisting {
		pm.ReasoningConfig = nil
	}

	if pm.DefaultConversationMode == "" {
		pm.DefaultConversationMode = normalizeConversationMode("", pm.DefaultConversationMode)
	}
}

func normalizeConversationMode(mode string, fallback string) string {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "auto", "automatic":
		return "auto"
	case "thinking", "reasoning", "long_thought":
		return "thinking"
	case "fast", "standard", "default", "":
		if fallback != "" {
			return fallback
		}
		return "standard"
	default:
		return m
	}
}

func extractReasoningModeDisplay(value any) []ReasoningModeOption {
	result := []ReasoningModeOption{}
	items, ok := value.([]any)
	if !ok {
		return result
	}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := getString(entry, "name")
		displayName, _ := getString(entry, "display_name")
		description, _ := getString(entry, "description")
		var latency *int
		if v, ok := floatFromAny(entry["latency_hint_ms"]); ok {
			val := int(v)
			latency = &val
		}
		var priceMultiplier *float64
		if v, ok := floatFromAny(entry["price_hint_multiplier"]); ok {
			val := v
			priceMultiplier = &val
		}
		if name == "" && displayName == "" {
			continue
		}
		result = append(result, ReasoningModeOption{
			Name:                name,
			DisplayName:         displayName,
			Description:         description,
			LatencyHintMs:       latency,
			PriceHintMultiplier: priceMultiplier,
		})
	}
	return result
}

func extractProviderFlags(model chat.Model) map[string]any {
	if flags, ok := model.Raw["provider_flags"].(map[string]any); ok {
		return flags
	}
	return nil
}

func boolOrDefault(value *bool, fallback bool) bool {
	if value != nil {
		return *value
	}
	return fallback
}

func boolFromAny(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		l := strings.ToLower(strings.TrimSpace(v))
		if l == "true" || l == "1" || l == "yes" {
			return true, true
		}
		if l == "false" || l == "0" || l == "no" {
			return false, true
		}
	case float64:
		return v != 0, true
	case int:
		return v != 0, true
	case int64:
		return v != 0, true
	}
	return false, false
}
