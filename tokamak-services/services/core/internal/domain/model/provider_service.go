package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/contract/utils/crypto"
	"tokamak/contract/utils/idgen"
	"tokamak/contract/utils/platformerrors"
	"tokamak/contract/utils/ptr"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/utils/httpclients/chat"
)

// AuthServiceKeyMarker is the sentinel stored in Provider.EncryptedAPIKey to
// indicate the real key lives in the external auth service rather than as local
// ciphertext. It is the contract between the domain (which writes it) and the
// infra client (which resolves it) — defined here so the domain stays neutral.
const AuthServiceKeyMarker = "___auth_service_stored___"

// SystemOrgID scopes provider API keys in the auth service. Provider keys are
// global (not per-tenant) today, so a single system org is used for every call.
const SystemOrgID uint = 1

// ProviderAPIKeyManager abstracts provider API key storage and resolution so the
// domain depends on a port rather than the infra HTTP client (clean-architecture
// boundary: domain must not import infra).
type ProviderAPIKeyManager interface {
	StoreProviderAPIKey(ctx context.Context, orgID uint, providerID, apiKey string) error
	DeleteProviderAPIKey(ctx context.Context, orgID uint, providerID string) error
	ResolveAPIKey(ctx context.Context, storedKey, providerID string) (string, error)
}

type ProviderService struct {
	providerRepo         ProviderRepository
	providerModelService *ProviderModelService
	modelCatalogService  *ModelCatalogService
	providerAPIKeyClient ProviderAPIKeyManager
	// inbox is what inbox-mode sync writes through; its Mode picks the sync
	// mode.
	inbox InboxSync
}

// NewProviderService builds a service that syncs in legacy mode.
func NewProviderService(
	providerRepo ProviderRepository,
	providerModelService *ProviderModelService,
	modelCatalogService *ModelCatalogService,
	providerAPIKeyClient ProviderAPIKeyManager,
) *ProviderService {
	return &ProviderService{
		providerRepo:         providerRepo,
		providerModelService: providerModelService,
		modelCatalogService:  modelCatalogService,
		providerAPIKeyClient: providerAPIKeyClient,
	}
}

// NewProviderServiceWithSync builds a service whose sync mode and inbox-mode
// collaborators come from inbox (wired from TOKAMAK_CORE_CATALOG_SYNC_MODE).
func NewProviderServiceWithSync(
	providerRepo ProviderRepository,
	providerModelService *ProviderModelService,
	modelCatalogService *ModelCatalogService,
	providerAPIKeyClient ProviderAPIKeyManager,
	inbox InboxSync,
) *ProviderService {
	s := NewProviderService(providerRepo, providerModelService, modelCatalogService, providerAPIKeyClient)
	s.inbox = inbox
	return s
}

type RegisterProviderInput struct {
	Name      string
	Vendor    string
	Category  ProviderCategory // "llm" or "ocr"; defaults to "llm"
	BaseURL   string
	Endpoints EndpointList
	APIKey    string
	Metadata  map[string]string
	Active    bool
}

type UpdateProviderInput struct {
	Name      *string
	BaseURL   *string
	Endpoints *EndpointList
	APIKey    *string
	Metadata  *map[string]string
	Active    *bool
	Category  *ProviderCategory // Optional category update
}

type UpsertProviderInput struct {
	Name      string
	Vendor    string
	Category  ProviderCategory // "llm" or "ocr"; defaults to "llm"
	BaseURL   string
	Endpoints EndpointList
	APIKey    string
	Metadata  map[string]string
	Active    bool
}

func (s *ProviderService) BuildTransientProvider(ctx context.Context, input RegisterProviderInput) (*Provider, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider name is required", nil, "5f78ace8-c694-49e1-8125-6191804c2697")
	}

	endpoints, err := normalizeAndValidateEndpoints(input.Endpoints)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "invalid endpoints")
	}
	baseURL := strings.TrimSpace(input.BaseURL)
	if len(endpoints) == 0 {
		if baseURL == "" {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "base_url is required", nil, "184449fe-ff7f-4c89-a081-8db77bd78494")
		}
		if _, err := url.ParseRequestURI(baseURL); err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, fmt.Sprintf("invalid base_url format: %v", err), nil, "82e42520-bf3e-49fb-a1d0-2df6d3364a55")
		}
		baseURL = normalizeURL(baseURL)
		endpoints = EndpointList{{URL: baseURL, Weight: 1, Healthy: true}}
	}

	kind := ProviderKindFromVendor(input.Vendor)
	metadata := sanitizeMetadata(input.Metadata)
	if !IsWebSearchKind(kind) {
		metadata = setDefaultCapabilities(kind, metadata)
	}

	category := defaultProviderCategory(input.Category, kind)

	provider := &Provider{
		PublicID:        "provider-preview",
		DisplayName:     name,
		Kind:            kind,
		Category:        category,
		EncryptedAPIKey: "",
		APIKeyHint:      apiKeyHint(input.APIKey),
		IsModerated:     false,
		Active:          input.Active,
		Metadata:        metadata,
	}
	provider.SetEndpoints(endpoints)
	return provider, nil
}

func (s *ProviderService) RegisterProvider(ctx context.Context, input RegisterProviderInput) (*Provider, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider name is required", nil, "c86f2bc3-5ea3-41d3-b450-e86adb33352c")
	}

	endpoints, err := normalizeAndValidateEndpoints(input.Endpoints)
	if err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "invalid endpoints")
	}
	baseURL := strings.TrimSpace(input.BaseURL)
	if len(endpoints) == 0 {
		if baseURL == "" {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "base_url is required", nil, "c80a4867-6c8b-4adb-878d-41fe1b5e96ae")
		}
		if _, err := url.ParseRequestURI(baseURL); err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, fmt.Sprintf("invalid base_url format: %v", err), nil, "9e944ba1-c849-4959-957f-cb3de40e2eb1")
		}
		baseURL = normalizeURL(baseURL)
		endpoints = EndpointList{{URL: baseURL, Weight: 1, Healthy: true}}
	}

	kind := ProviderKindFromVendor(input.Vendor)

	// Allow multiple providers with the same kind.

	publicID, err := idgen.GenerateSecureID("prov", 16)
	if err != nil {
		return nil, err
	}

	plainAPIKey := strings.TrimSpace(input.APIKey)
	apiKeyHint := apiKeyHint(plainAPIKey)

	// Store API key in auth service if a key is present. A non-empty key with no
	// configured client is an error rather than a silent drop. The marker written to
	// EncryptedAPIKey tells the read path the real key lives in the auth service.
	//
	// Note: this is not atomic with the provider Create below. If the key stores
	// successfully but Create fails, the key is briefly orphaned in the auth service
	// (no provider row references it). Accepted as a small inconsistency window rather
	// than a cross-service transaction; a re-register with the same provider overwrites it.
	encryptedAPIKey := ""
	if plainAPIKey != "" {
		if s.providerAPIKeyClient == nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeInternal,
				"auth service client not configured for provider API key storage", nil, "provider-apikey-client-not-configured")
		}
		if err := s.providerAPIKeyClient.StoreProviderAPIKey(ctx, SystemOrgID, publicID, plainAPIKey); err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to store provider API key in auth service")
		}
		encryptedAPIKey = AuthServiceKeyMarker
	}

	metadata := sanitizeMetadata(input.Metadata)
	if !IsWebSearchKind(kind) {
		metadata = setDefaultCapabilities(kind, metadata)
	}

	// Default category to LLM if not specified.
	// Auto-detect category for known image/OCR providers.
	category := defaultProviderCategory(input.Category, kind)

	provider := &Provider{
		PublicID:        publicID,
		DisplayName:     name,
		Kind:            kind,
		Category:        category,
		EncryptedAPIKey: encryptedAPIKey,
		APIKeyHint:      apiKeyHint,
		IsModerated:     false,
		Active:          input.Active,
		Metadata:        metadata,
	}
	// SetEndpoints updates both Endpoints and BaseURL (for backward compat)
	provider.SetEndpoints(endpoints)
	if err := validateNativeProviderMetadata(ctx, provider); err != nil {
		return nil, err
	}
	if err := validateWebSearchProvider(ctx, provider); err != nil {
		return nil, err
	}

	if err := s.providerRepo.Create(ctx, provider); err != nil {
		return nil, err
	}
	if err := s.clearOtherWebSearchDefaults(ctx, provider); err != nil {
		return nil, err
	}

	return provider, nil
}

func (s *ProviderService) FindProviderByVendor(ctx context.Context, vendor string) (*Provider, error) {
	kind := ProviderKindFromVendor(vendor)
	filter := ProviderFilter{Kind: &kind}
	result, err := s.providerRepo.FindByFilter(ctx, filter, &query.Pagination{Limit: ptr.ToInt(1)})
	if err != nil {
		return nil, err
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result[0], nil
}

// defaultProviderCategory is the category a provider gets when none is sent:
// OCR and web search kinds have their own, everything else is an LLM.
func defaultProviderCategory(category ProviderCategory, kind ProviderKind) ProviderCategory {
	if category != "" {
		return category
	}
	switch {
	case kind == ProviderOCR:
		return ProviderCategoryOCR
	case IsWebSearchKind(kind):
		return ProviderCategoryWebSearch
	default:
		return ProviderCategoryLLM
	}
}

func ProviderKindFromVendor(vendor string) ProviderKind {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "jan":
		return ProviderJan
	case "openrouter":
		return ProviderOpenRouter
	case "openai":
		return ProviderOpenAI
	case "anthropic":
		return ProviderAnthropic
	case "gemini", "google", "googleai":
		return ProviderGoogle
	case "mistral":
		return ProviderMistral
	case "groq":
		return ProviderGroq
	case "cohere":
		return ProviderCohere
	case "ollama":
		return ProviderOllama
	case "replicate":
		return ProviderReplicate
	case "azure_openai", "azure-openai":
		return ProviderAzureOpenAI
	case "aws_bedrock", "bedrock":
		return ProviderAWSBedrock
	case "perplexity":
		return ProviderPerplexity
	case "togetherai", "together":
		return ProviderTogetherAI
	case "huggingface":
		return ProviderHuggingFace
	case "vercel_ai", "vercel-ai", "vercel":
		return ProviderVercelAI
	case "deepinfra":
		return ProviderDeepInfra
	case "ocr", "docling":
		return ProviderOCR
	case "jev", "typesafe", "typesafe.ai", "typesafe_ai", "typesafe-ai":
		return ProviderJev
	case "serper":
		return ProviderSerper
	case "exa":
		return ProviderExa
	case "deepseek_search", "deepseek-search":
		return ProviderDeepSeekSearch
	default:
		return ProviderCustom
	}
}

func apiKeyHint(apiKey string) *string {
	key := strings.TrimSpace(apiKey)
	if len(key) < 4 {
		return nil
	}
	hint := key[len(key)-4:]
	return ptr.ToString(hint)
}

func (s *ProviderService) GetByID(ctx context.Context, providerId uint) (*Provider, error) {
	provider, err := s.providerRepo.FindByID(ctx, providerId)
	if err != nil {
		return nil, err
	}
	return provider, nil
}

func (s *ProviderService) FindByPublicID(ctx context.Context, publicID string) (*Provider, error) {
	return s.providerRepo.FindByPublicID(ctx, publicID)
}

// ActiveForShare reads whether each provider is active, locking the rows
// for the caller's transaction (ProviderRepository.ActiveForShare). The
// catalog admin guard reads its providers' state with it, after the model
// lock.
func (s *ProviderService) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	return s.providerRepo.ActiveForShare(ctx, ids)
}

func (s *ProviderService) GetByIDs(ctx context.Context, ids []uint) (map[uint]*Provider, error) {
	if len(ids) == 0 {
		return make(map[uint]*Provider), nil
	}

	providers, err := s.providerRepo.FindByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	result := make(map[uint]*Provider, len(providers))
	for _, provider := range providers {
		result[provider.ID] = provider
	}

	return result, nil
}

func (s *ProviderService) FindAllProviders(ctx context.Context) ([]*Provider, error) {
	filter := ProviderFilter{}
	return s.providerRepo.FindByFilter(ctx, filter, nil)
}

func (s *ProviderService) FindProviders(ctx context.Context, filter ProviderFilter) ([]*Provider, error) {
	return s.providerRepo.FindByFilter(ctx, filter, nil)
}

func (s *ProviderService) FindAllActiveProviders(ctx context.Context) ([]*Provider, error) {
	filter := ProviderFilter{Active: ptr.ToBool(true)}
	return s.providerRepo.FindByFilter(ctx, filter, nil)
}

func (s *ProviderService) DeleteProviderByPublicID(ctx context.Context, publicID string) error {
	if strings.TrimSpace(publicID) == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider public ID is required", nil, "35b02081-5c0d-4d65-9841-c1d7a5300829")
	}

	provider, err := s.providerRepo.FindByPublicID(ctx, publicID)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find provider")
	}
	if provider == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeNotFound, "provider not found", nil, "9f6ec5ff-5ce1-4df6-9871-7dd89da8c548")
	}

	if err := s.providerModelService.DeleteByProviderID(ctx, provider.ID); err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to delete provider models")
	}

	if err := s.providerRepo.DeleteByID(ctx, provider.ID); err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to delete provider")
	}

	return nil
}

func (s *ProviderService) UpsertProvider(ctx context.Context, input UpsertProviderInput) (*Provider, error) {
	// Check if provider exists by display name (since Name field doesn't exist in filter)
	filter := ProviderFilter{}
	allProviders, err := s.providerRepo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, err
	}

	// Find existing provider by name
	var existing *Provider
	for _, p := range allProviders {
		if p.DisplayName == input.Name {
			existing = p
			break
		}
	}

	if existing != nil {
		// Update existing provider
		updateInput := UpdateProviderInput{
			BaseURL:   &input.BaseURL,
			Endpoints: &input.Endpoints,
			APIKey:    &input.APIKey,
			Metadata:  &input.Metadata,
			Active:    &input.Active,
		}
		// Only update category if explicitly provided
		if input.Category != "" {
			category := input.Category
			updateInput.Category = &category
		}
		return s.UpdateProvider(ctx, existing, updateInput)
	}

	// Register new provider
	return s.RegisterProvider(ctx, RegisterProviderInput(input))
}

func (s *ProviderService) UpdateProvider(ctx context.Context, provider *Provider, input UpdateProviderInput) (*Provider, error) {
	if input.Name != nil {
		name := strings.TrimSpace(*input.Name)
		if name == "" {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider name is required", nil, "a5df830c-8084-4238-9e17-f44950764ca5")
		}
		provider.DisplayName = name
	}
	if input.Endpoints != nil {
		endpoints, err := normalizeAndValidateEndpoints(*input.Endpoints)
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "invalid endpoints")
		}
		// Always delegate to SetEndpoints to keep BaseURL in sync
		provider.SetEndpoints(endpoints)
	}
	if input.BaseURL != nil && (input.Endpoints == nil || len(*input.Endpoints) == 0) {
		baseURL := strings.TrimSpace(*input.BaseURL)
		if baseURL == "" {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "base_url is required", nil, "302ffb5e-243f-4112-99ec-e4f9bfbc331a")
		}
		if _, err := url.ParseRequestURI(baseURL); err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, fmt.Sprintf("invalid base_url format: %v", err), nil, "0037a0ec-1342-49e9-8479-cda7db9d1ce8")
		}
		normalized := normalizeURL(baseURL)
		provider.SetEndpoints(EndpointList{{URL: normalized, Weight: 1, Healthy: true}})
	}
	if input.APIKey != nil {
		// Note: the auth-service store/delete below is not atomic with the provider
		// Update at the end of this method. If the auth-service call succeeds but the
		// later Update fails, the DB and auth service can briefly disagree (an orphaned
		// key on store, or a marker pointing at a deleted key on clear). Accepted as a
		// small inconsistency window; a subsequent successful update reconciles it.
		key := strings.TrimSpace(*input.APIKey)
		if key == "" {
			// Clearing the key: remove it from the auth service first so we never leave
			// an orphaned key behind, then clear the local fields.
			if s.providerAPIKeyClient != nil {
				if err := s.providerAPIKeyClient.DeleteProviderAPIKey(ctx, SystemOrgID, provider.PublicID); err != nil {
					return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to delete provider API key from auth service")
				}
			}
			provider.EncryptedAPIKey = ""
			provider.APIKeyHint = nil
		} else {
			// Store in auth service instead of local encryption. Only write the marker
			// once the key is actually stored, so a missing client surfaces as an error
			// rather than silently discarding the key.
			if s.providerAPIKeyClient == nil {
				return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeInternal,
					"auth service client not configured for provider API key storage", nil, "provider-apikey-client-not-configured")
			}
			if err := s.providerAPIKeyClient.StoreProviderAPIKey(ctx, SystemOrgID, provider.PublicID, key); err != nil {
				return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to store provider API key in auth service")
			}
			// Core DB no longer stores the actual key; the marker indicates the key lives in the auth service.
			provider.EncryptedAPIKey = AuthServiceKeyMarker
			provider.APIKeyHint = apiKeyHint(key)
		}
	}
	if input.Metadata != nil {
		sanitized := sanitizeMetadata(*input.Metadata)
		// Apply default capabilities for missing keys (don't override user-provided values)
		if IsWebSearchKind(provider.Kind) {
			provider.Metadata = sanitized
		} else {
			provider.Metadata = setDefaultCapabilities(provider.Kind, sanitized)
		}
	}
	if input.Category != nil {
		provider.Category = *input.Category
	}
	shouldDisableProviderModels := false
	if input.Active != nil {
		shouldDisableProviderModels = provider.Active && !*input.Active
	}
	if input.Active != nil {
		provider.Active = *input.Active
	}
	if err := validateNativeProviderMetadata(ctx, provider); err != nil {
		return nil, err
	}
	if err := validateWebSearchProvider(ctx, provider); err != nil {
		return nil, err
	}
	if err := s.providerRepo.Update(ctx, provider); err != nil {
		return nil, err
	}
	if err := s.clearOtherWebSearchDefaults(ctx, provider); err != nil {
		return nil, err
	}

	if shouldDisableProviderModels {
		// Disable all provider models when the provider is disabled to keep routing consistent
		filter := ProviderModelFilter{
			ProviderID: ptr.ToUint(provider.ID),
		}
		if _, err := s.providerModelService.BatchUpdateActive(ctx, filter, false); err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to disable provider models")
		}
	}

	return provider, nil
}

func normalizeAndValidateEndpoints(endpoints EndpointList) (EndpointList, error) {
	if len(endpoints) == 0 {
		return endpoints, nil
	}

	normalized := make(EndpointList, 0, len(endpoints))
	for _, ep := range endpoints {
		urlStr := strings.TrimSpace(ep.URL)
		if urlStr == "" {
			continue
		}
		if _, err := url.ParseRequestURI(urlStr); err != nil {
			return nil, fmt.Errorf("invalid endpoint url %q: %w", urlStr, err)
		}
		if ep.Weight <= 0 {
			ep.Weight = 1
		}
		ep.URL = normalizeURL(urlStr)
		ep.Healthy = true
		normalized = append(normalized, ep)
	}
	return normalized, nil
}

// ListingStart is the time a provider's model listing starts, on the clock
// inbox sync stamps sightings and misses with. A caller reads it BEFORE
// fetching the listing and passes it to SyncProviderModelsWithOptions or
// SyncProviderModelsWithSelection as listedAt: a listing's age is when the
// provider produced it, not when its response arrived, so a delayed older
// response is never taken for a newer one that already recorded a miss or
// pause.
func (s *ProviderService) ListingStart() time.Time { return s.inbox.now() }

func (s *ProviderService) SyncProviderModelsWithOptions(ctx context.Context, provider *Provider, listedAt time.Time, models []chat.Model, autoEnableNewModels bool) ([]*ProviderModel, error) {
	return s.SyncProviderModelsWithSelection(ctx, provider, listedAt, models, autoEnableNewModels, nil)
}

// SyncProviderModelsWithSelection syncs the provider's listing, fetched
// from listedAt (ListingStart, read before the fetch).
func (s *ProviderService) SyncProviderModelsWithSelection(ctx context.Context, provider *Provider, listedAt time.Time, models []chat.Model, autoEnableNewModels bool, selectedModelIDs *[]string) ([]*ProviderModel, error) {
	if NativeModelsEnabled(provider) {
		return s.syncNativeModels(ctx, provider, listedAt, models, autoEnableNewModels, selectedModelIDs)
	}
	models = ApplyProviderKindDefaults(provider, models)
	if s.CatalogSyncMode() == CatalogSyncInbox {
		return s.syncToInbox(ctx, provider, listedAt, models, selectedModelIDs, true)
	}
	// Snapshot every model_public_id the provider actually has upstream RIGHT
	// NOW, before selection filtering narrows `models` below. Selecting a
	// subset to sync must not be mistaken for those models having been
	// removed upstream — deactivateRemovedProviderModels compares against
	// this full snapshot, not the filtered list.
	kind := ProviderKind(provider.Kind)
	remotePublicIDs := make(map[string]bool, len(models))
	remoteUpstreamIDs := make(map[string]bool, len(models))
	for _, m := range models {
		originalID := strings.TrimSpace(m.ID)
		if originalID == "" {
			continue
		}
		remotePublicIDs[NormalizeModelKey(kind, originalID)] = true
		remoteUpstreamIDs[originalID] = true
	}

	models = filterModelsForSelection(provider.Kind, models, selectedModelIDs)

	// Batch upsert catalogs (eliminates N+1 queries).
	//
	// createdFlags gates autoEnableNewModels: a provider_model is auto-activated
	// only when its model_catalog row was genuinely new, not when the model is
	// already served by another provider.
	//
	// This gate is load-bearing again. It was removed while an external LLM proxy
	// owned model resolution, on the explicit reasoning that
	// provider_models.Active "has no effect on what a caller can actually
	// invoke". That is false now: /v1/models, /v1/chat/completions, /v1/messages
	// and /v1/responses all resolve through provider_models again
	// (ProviderHandler.SelectProviderModelForModelPublicID), so without the gate
	// a sync would silently expose every model an upstream advertises.
	catalogs, createdFlags, err := s.modelCatalogService.BatchUpsertCatalogs(ctx, provider, models)
	if err != nil {
		log.Error().
			Str("provider", provider.DisplayName).
			Err(err).
			Msg("failed to batch upsert catalogs")
		return nil, err
	}

	// Batch fetch existing provider models to check what already exists
	existingModels, err := s.providerModelService.FindByFilter(ctx, ProviderModelFilter{
		ProviderID: ptr.ToUint(provider.ID),
	})
	if err != nil {
		log.Error().
			Str("provider", provider.DisplayName).
			Err(err).
			Msg("failed to fetch existing provider models")
		return nil, err
	}

	// Build a map of existing modelPublicIDs for fast lookup
	existingModelPublicIDs := make(map[string]bool)
	for _, existingModel := range existingModels {
		existingModelPublicIDs[existingModel.ModelPublicID] = true
	}

	// Process provider models - only insert new ones
	results := make([]*ProviderModel, 0, len(models))
	skippedCount := 0

	for _, model := range models {
		// Get catalog from batch results
		publicID := catalogPublicID(provider.Kind, model.ID, model.CanonicalSlug)
		catalog, exists := catalogs[publicID]
		if !exists || catalog == nil {
			log.Warn().
				Str("model_id", model.ID).
				Str("public_id", publicID).
				Str("provider", provider.DisplayName).
				Msg("catalog not found in batch results")
			continue
		}

		// Generate ModelPublicID to check if it already exists
		modelPublicID := NormalizeModelKey(kind, model.ID)

		// Skip if model already exists in provider_models
		if existingModelPublicIDs[modelPublicID] {
			skippedCount++
			continue
		}

		// Only create new models, and auto-activate one only when its
		// model_catalog row was genuinely new — see the createdFlags note above
		// BatchUpsertCatalogs.
		shouldAutoEnable := shouldAutoEnableProviderModel(autoEnableNewModels, createdFlags, publicID)
		providerModel, err := s.providerModelService.UpsertProviderModelWithOptions(ctx, provider, catalog, model, shouldAutoEnable)
		if err != nil {
			log.Error().
				Str("model_id", model.ID).
				Str("provider", provider.DisplayName).
				Err(err).
				Msgf("failed to upsert provider model for '%s' from provider '%s'", model.ID, provider.DisplayName)
			continue
		}
		results = append(results, providerModel)
		existingModelPublicIDs[modelPublicID] = true
	}

	if skippedCount > 0 {
		log.Info().
			Str("provider", provider.DisplayName).
			Int("skipped", skippedCount).
			Int("created", len(results)).
			Msg("skipped existing models during sync")
	}

	if err := s.deactivateRemovedProviderModels(ctx, provider, remotePublicIDs, remoteUpstreamIDs); err != nil {
		log.Error().
			Str("provider", provider.DisplayName).
			Err(err).
			Msg("failed to deactivate provider models removed upstream")
	}

	// The sync is recorded in last_synced_at alone. The provider struct was
	// read before the listing, so writing it back would overwrite an
	// operator's edit committed meanwhile, such as turning auto-enable off.
	// Production wires Stamps in every sync mode (ProvideInboxSync);
	// a service built without it (tests) records no sync time.
	if s.inbox.Stamps != nil {
		if err := s.inbox.Stamps.Stamp(ctx, provider.ID); err != nil {
			return nil, err
		}
	}
	// Only so a caller that returns this provider shows the sync; never
	// persisted from here.
	now := time.Now().UTC()
	provider.LastSyncedAt = &now

	return results, nil
}

// deactivateRemovedProviderModels turns off any currently-active provider
// model the provider's live catalog no longer lists, by its stored upstream
// id (remoteUpstreamIDs), or by model key (remotePublicIDs) for a row with
// none (modelsRemovedUpstream) — the model was
// removed or renamed upstream, as opposed to merely excluded from this sync
// call's selection (selection is filtered out of both before this runs).
func (s *ProviderService) deactivateRemovedProviderModels(ctx context.Context, provider *Provider, remotePublicIDs, remoteUpstreamIDs map[string]bool) error {
	activeModels, err := s.providerModelService.FindByFilter(ctx, ProviderModelFilter{
		ProviderID: ptr.ToUint(provider.ID),
		Active:     ptr.ToBool(true),
	})
	if err != nil {
		return err
	}

	missing := modelsRemovedUpstream(activeModels, remotePublicIDs, remoteUpstreamIDs)
	if len(missing) == 0 {
		return nil
	}

	// Each row is deactivated only while it still is what was read: the
	// same row, still active, still under the model key and the upstream id
	// judged missing. One conditional UPDATE per row, so an administrator's
	// remap to a listed upstream id (or key) committed after the read leaves
	// the row running; one still being committed holds the row, and the
	// UPDATE rechecks its condition on the committed row once it gets it
	// (READ COMMITTED; under REPEATABLE READ or SERIALIZABLE it fails with a
	// serialization error instead, writing nothing).
	deactivated := int64(0)
	for _, pm := range missing {
		n, err := s.providerModelService.BatchUpdateActive(ctx, ProviderModelFilter{
			IDs:                     &[]uint{pm.ID},
			ProviderID:              ptr.ToUint(provider.ID),
			ModelPublicID:           ptr.ToString(pm.ModelPublicID),
			ProviderOriginalModelID: ptr.ToString(pm.ProviderOriginalModelID),
			Active:                  ptr.ToBool(true),
		}, false)
		if err != nil {
			return err
		}
		deactivated += n
	}

	log.Info().
		Str("provider", provider.DisplayName).
		Int64("deactivated", deactivated).
		Int("changed_since_read", len(missing)-int(deactivated)).
		Msg("deactivated provider models no longer present upstream")
	return nil
}

// shouldAutoEnableProviderModel decides whether a newly discovered
// provider_model starts out Active.
//
// Both conditions are required: the sync must have asked for auto-enable, AND
// the model's model_catalog row must be genuinely new. A model already in the
// catalog is already served by another provider, so silently activating a second
// route to it is a routing change nobody requested.
//
// Named rather than inlined because this gate has been deleted once already. It
// was dropped while an external LLM proxy owned model resolution, on the
// reasoning that provider_models.Active could not affect what a caller invokes.
// That reasoning no longer holds — every inference endpoint resolves through
// provider_models again — so removing it now silently exposes every model an
// upstream advertises.
func shouldAutoEnableProviderModel(autoEnableNewModels bool, createdFlags map[string]bool, catalogPublicID string) bool {
	return autoEnableNewModels && createdFlags[catalogPublicID]
}

// modelsRemovedUpstream returns the active provider models the provider no
// longer advertises, i.e. renamed or deleted upstream.
// An offering is judged by what it forwards: its stored upstream id
// (ProviderOriginalModelID), exactly. It is present while that id is listed,
// so an offering mapped explicitly to a model whose public id differs from
// the normalized upstream key is still served, including after a switch
// from inbox back to legacy sync; and it is missing once that id is gone,
// even when another listing entry normalizes to its model key: the sync's
// creation loop skips an existing key, so that entry never replaces the
// upstream id requests are forwarded to. Only a row with no stored upstream
// id falls back to its model key (remotePublicIDs).
//
// remotePublicIDs must be the provider's FULL upstream catalog, snapshotted
// before any selection filtering. Passing a selection-narrowed list would read
// "the operator synced a subset" as "everything else was deleted upstream" and
// deactivate healthy models.
func modelsRemovedUpstream(activeModels []*ProviderModel, remotePublicIDs, remoteUpstreamIDs map[string]bool) []*ProviderModel {
	missing := make([]*ProviderModel, 0)
	for _, pm := range activeModels {
		if pm == nil {
			continue
		}
		if !offeringListed(pm,
			func(upstream string) bool { return remoteUpstreamIDs[upstream] },
			func(key string) bool { return remotePublicIDs[key] }) {
			missing = append(missing, pm)
		}
	}
	return missing
}

// offeringListed reports whether a provider's listing still names the model
// an offering forwards to. An offering with a stored upstream id
// (ProviderOriginalModelID) is listed exactly while that id is
// (upstreamListed); another entry normalizing to its model key does not
// keep it, since requests are forwarded to the stored id. Only a row with no
// stored upstream id falls back to its model key (keyListed). It is the one
// presence rule of inbox miss counting (planOfferingSync) and legacy
// removal (modelsRemovedUpstream).
func offeringListed(pm *ProviderModel, upstreamListed, keyListed func(string) bool) bool {
	if upstream := strings.TrimSpace(pm.ProviderOriginalModelID); upstream != "" {
		return upstreamListed(upstream)
	}
	return keyListed(pm.ModelPublicID)
}

func filterModelsForSelection(kind ProviderKind, models []chat.Model, selectedModelIDs *[]string) []chat.Model {
	if selectedModelIDs == nil {
		return models
	}

	selected := make(map[string]struct{}, len(*selectedModelIDs)*2)
	for _, id := range *selectedModelIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		selected[strings.ToLower(trimmed)] = struct{}{}
	}
	if len(selected) == 0 {
		return []chat.Model{}
	}

	filtered := make([]chat.Model, 0, len(models))
	seenPublicIDs := make(map[string]struct{}, len(models))
	for _, model := range models {
		originalID := strings.TrimSpace(model.ID)
		if originalID == "" {
			continue
		}
		modelPublicID := NormalizeModelKey(kind, originalID)
		catalogID := catalogPublicID(kind, originalID, model.CanonicalSlug)

		matches := false
		for _, candidate := range []string{originalID, modelPublicID, catalogID} {
			if candidate == "" {
				continue
			}
			if _, ok := selected[strings.ToLower(candidate)]; ok {
				matches = true
				break
			}
		}
		if !matches {
			continue
		}
		if _, exists := seenPublicIDs[modelPublicID]; exists {
			continue
		}
		seenPublicIDs[modelPublicID] = struct{}{}
		filtered = append(filtered, model)
	}
	return filtered
}

func (s *ProviderService) PreviewProviderModels(ctx context.Context, provider *Provider, models []chat.Model) ([]ProviderModelPreview, error) {
	if provider == nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation, "provider is required", nil, "d8f4fe2d-0d2c-4454-8fae-c7eaa447a1bc")
	}

	models = ApplyProviderKindDefaults(provider, models)
	existingByModelPublicID := make(map[string]*ProviderModel)
	if provider.ID != 0 {
		existingModels, err := s.providerModelService.FindByFilter(ctx, ProviderModelFilter{
			ProviderID: ptr.ToUint(provider.ID),
		})
		if err != nil {
			return nil, platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to find existing provider models")
		}
		for _, existing := range existingModels {
			if existing == nil {
				continue
			}
			existingByModelPublicID[existing.ModelPublicID] = existing
		}
	}

	previews := make([]ProviderModelPreview, 0, len(models))
	seenPublicIDs := make(map[string]struct{}, len(models))
	for _, rawModel := range models {
		originalID := strings.TrimSpace(rawModel.ID)
		if originalID == "" {
			continue
		}
		modelPublicID := NormalizeModelKey(provider.Kind, originalID)
		if modelPublicID == "" {
			continue
		}
		if _, exists := seenPublicIDs[modelPublicID]; exists {
			continue
		}
		seenPublicIDs[modelPublicID] = struct{}{}

		providerModel := buildProviderModelFromRaw(provider, nil, rawModel)
		catalog := buildModelCatalogFromModel(provider, rawModel)

		var family *string
		if catalog.Family != "" {
			family = ptr.ToString(catalog.Family)
		}

		preview := ProviderModelPreview{
			ModelPublicID:           providerModel.ModelPublicID,
			ProviderOriginalModelID: providerModel.ProviderOriginalModelID,
			ModelDisplayName:        providerModel.ModelDisplayName,
			Category:                providerModel.Category,
			CategoryOrderNumber:     providerModel.CategoryOrderNumber,
			ModelOrderNumber:        providerModel.ModelOrderNumber,
			Pricing:                 providerModel.Pricing,
			TokenLimits:             providerModel.TokenLimits,
			Family:                  family,
			SupportsImages:          catalog.SupportsImages,
			SupportsEmbeddings:      catalog.SupportsEmbeddings,
			SupportsReasoning:       catalog.SupportsReasoning,
			SupportsInstruct:        catalog.SupportsInstruct,
			SupportsAudio:           catalog.SupportsAudio,
			SupportsVideo:           catalog.SupportsVideo,
			SupportsTools:           catalog.SupportsTools,
			SupportsBrowser:         catalog.SupportsBrowser,
		}

		if existing := existingByModelPublicID[providerModel.ModelPublicID]; existing != nil {
			preview.AlreadySynced = true
			preview.Active = existing.Active
			preview.ProviderModelPublicID = ptr.ToString(existing.PublicID)
		}

		previews = append(previews, preview)
	}

	return previews, nil
}

func sanitizeMetadata(metadata map[string]string) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	result := make(map[string]string, len(metadata))
	for key, value := range metadata {
		k := strings.TrimSpace(key)
		v := strings.TrimSpace(value)
		if k == "" || v == "" {
			continue
		}
		result[k] = v
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// setDefaultCapabilities sets default capability metadata based on provider kind
// if not already present in the metadata map
func setDefaultCapabilities(kind ProviderKind, metadata map[string]string) map[string]string {
	if metadata == nil {
		metadata = make(map[string]string)
	}

	// Get default capabilities from hardcoded defaults
	defaults := GetDefaultCapabilities(kind)

	// Set image_input capability if not already configured
	if _, exists := metadata[MetadataKeyImageInput]; !exists {
		if imageInputJSON, err := json.Marshal(defaults.ImageInput); err == nil {
			metadata[MetadataKeyImageInput] = string(imageInputJSON)
		}
	}

	// Set file_attachment capability if not already configured
	if _, exists := metadata[MetadataKeyFileAttachment]; !exists {
		if fileAttachmentJSON, err := json.Marshal(defaults.FileAttachment); err == nil {
			metadata[MetadataKeyFileAttachment] = string(fileAttachmentJSON)
		}
	}

	return metadata
}

// FindActiveEmbeddingProvider returns the first active embedding provider configured
// via the admin "embedding" category. Used by the embeddings client resolver so that
// base URL / API key / model / dimension can live in the DB rather than env vars.
func (s *ProviderService) FindActiveEmbeddingProvider(ctx context.Context) (*Provider, error) {
	category := ProviderCategoryEmbedding
	filter := ProviderFilter{
		Active:   ptr.ToBool(true),
		Category: &category,
	}
	providers, err := s.providerRepo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, nil
	}
	return providers[0], nil
}

// DecryptProviderAPIKey returns the plaintext API key for the given provider.
// It resolves the key the same way as the inference read path: auth-service-backed
// keys (marker) are fetched from the auth service, legacy ciphertext is decrypted
// locally. Returns empty string when no key is configured. ctx is propagated to the
// auth-service call so it honors the caller's cancellation/deadline.
func (s *ProviderService) DecryptProviderAPIKey(ctx context.Context, p *Provider) (string, error) {
	if p == nil || strings.TrimSpace(p.EncryptedAPIKey) == "" {
		return "", nil
	}
	if s.providerAPIKeyClient != nil {
		return s.providerAPIKeyClient.ResolveAPIKey(ctx, p.EncryptedAPIKey, p.PublicID)
	}
	// Fallback: legacy local decryption when no auth client is wired.
	secret := strings.TrimSpace(config.GetGlobal().ModelProviderSecret)
	if secret == "" {
		return "", fmt.Errorf("model provider secret is not configured")
	}
	return crypto.DecryptWithPrevious(secret, config.GetGlobal().ModelProviderSecretPrevious, p.EncryptedAPIKey)
}

// FindAllActiveProvidersByCategory returns all active providers of a specific category
func (s *ProviderService) FindAllActiveProvidersByCategory(ctx context.Context, category ProviderCategory) ([]*Provider, error) {
	filter := ProviderFilter{
		Active:   ptr.ToBool(true),
		Category: &category,
	}
	return s.providerRepo.FindByFilter(ctx, filter, nil)
}

// GetProvidersByCategory returns providers by category with count
func (s *ProviderService) GetProvidersByCategory(ctx context.Context, category ProviderCategory) ([]*Provider, int, error) {
	filter := ProviderFilter{
		Category: &category,
	}
	providers, err := s.providerRepo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, 0, err
	}
	return providers, len(providers), nil
}
