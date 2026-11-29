package requestmodels

import (
	domainmodel "tokamak/core/internal/domain/model"
)

// The requests of the catalog admin area, /v1/admin/models/manage.
// Every write carries a reason, recorded on the version it writes and in the
// audit log. Prices use the Pricing shape: {"lines": [{"unit",
// "amount_micro_usd", "currency"}]}.

// CatalogModelAttributes are a model's editable attributes. An absent field
// is left unchanged (on create, at its default).
type CatalogModelAttributes struct {
	DisplayName         *string `json:"display_name" binding:"omitempty,max=255"`
	Family              *string `json:"family" binding:"omitempty,max=128"`
	Description         *string `json:"description"`
	ContextLength       *int    `json:"context_length" binding:"omitempty,min=0"`
	MaxCompletionTokens *int    `json:"max_completion_tokens" binding:"omitempty,min=0"`
	SupportsImages      *bool   `json:"supports_images"`
	SupportsEmbeddings  *bool   `json:"supports_embeddings"`
	SupportsReasoning   *bool   `json:"supports_reasoning"`
	SupportsInstruct    *bool   `json:"supports_instruct"`
	SupportsAudio       *bool   `json:"supports_audio"`
	SupportsVideo       *bool   `json:"supports_video"`
	SupportsTools       *bool   `json:"supports_tools"`
	SupportsBrowser     *bool   `json:"supports_browser"`
	RequiresFeatureFlag *string `json:"requires_feature_flag" binding:"omitempty,max=50"`
}

// CreateCatalogModelRequest is POST /manage/models. The model starts as a
// draft. discovered_model_id prefills the attributes from that discovered
// row; the fields set here override it.
type CreateCatalogModelRequest struct {
	PublicID string `json:"public_id" binding:"required,max=64"`
	CatalogModelAttributes
	DiscoveredModelID *uint                `json:"discovered_model_id" binding:"omitempty,min=1"`
	DefaultPrice      *domainmodel.Pricing `json:"default_price"`
	Reason            string               `json:"reason" binding:"required"`
}

// UpdateCatalogModelRequest is PATCH /manage/models/:modelId. public_id may
// change only while the model is a draft.
type UpdateCatalogModelRequest struct {
	PublicID *string `json:"public_id" binding:"omitempty,max=64"`
	CatalogModelAttributes
	Reason string `json:"reason" binding:"required"`
}

// ChangeLifecycleRequest is POST /manage/models/:modelId/lifecycle.
type ChangeLifecycleRequest struct {
	To     string `json:"to" binding:"required,oneof=live retired"`
	Reason string `json:"reason" binding:"required"`
}

// MapDiscoveredRequest is POST /manage/models/:modelId/offerings.
// OfferingID, when set, maps the row onto that existing offering of the
// model instead of creating one: the offering's upstream id becomes the
// row's and everything else about it, active included, is kept.
type MapDiscoveredRequest struct {
	DiscoveredModelID uint   `json:"discovered_model_id" binding:"required,min=1"`
	Active            bool   `json:"active"`
	OfferingID        *uint  `json:"offering_id,omitempty" binding:"omitempty,min=1"`
	Reason            string `json:"reason" binding:"required"`
}

// UpdateOfferingRequest is PATCH /manage/offerings/:offeringId. At least one
// of active, paused and token_limits is set.
//
// expected_upstream_model_id, when sent, must equal the upstream id the
// offering forwards to (provider_original_model_id) when the write is
// applied, or the write is refused with 409 and nothing changes. The
// same field guards a sell price override and an unlinked offering's price.
type UpdateOfferingRequest struct {
	Active                  *bool                    `json:"active"`
	Paused                  *bool                    `json:"paused"`
	TokenLimits             *domainmodel.TokenLimits `json:"token_limits"`
	ExpectedUpstreamModelID *string                  `json:"expected_upstream_model_id"`
	Reason                  string                   `json:"reason" binding:"required"`
}

// ReorderOfferingsRequest is PUT /manage/models/:modelId/offering-order:
// every offering of the model, first to serve first.
type ReorderOfferingsRequest struct {
	OfferingIDs []uint `json:"offering_ids" binding:"required,min=1,dive,min=1"`
	Reason      string `json:"reason" binding:"required"`
}

// AppendSellPriceRequest is POST /manage/models/:modelId/prices. Without
// offering_id it sets the model default; with it, that offering's override.
// expected_open_version_id, when sent, must equal the target's open sell
// version id (0: none open) or the write is refused with 409.
// expected_upstream_model_id, with offering_id only, must equal the upstream
// id that offering forwards to, as on UpdateOfferingRequest.
type AppendSellPriceRequest struct {
	OfferingID              *uint               `json:"offering_id" binding:"omitempty,min=1"`
	ExpectedOpenVersionID   *uint               `json:"expected_open_version_id"`
	ExpectedUpstreamModelID *string             `json:"expected_upstream_model_id"`
	Price                   domainmodel.Pricing `json:"price" binding:"required"`
	Reason                  string              `json:"reason" binding:"required"`
}

// PreviewSellPriceRequest is POST /manage/models/:modelId/prices/preview.
type PreviewSellPriceRequest struct {
	OfferingID *uint               `json:"offering_id" binding:"omitempty,min=1"`
	Price      domainmodel.Pricing `json:"price" binding:"required"`
}

// AppendCostRequest is POST /manage/offerings/:offeringId/costs; it writes a
// manual cost.
type AppendCostRequest struct {
	Price  domainmodel.Pricing `json:"price" binding:"required"`
	Reason string              `json:"reason" binding:"required"`
}

// CloseSellOverrideRequest is DELETE /manage/offerings/:offeringId/sell-override.
// expected_open_version_id is required: the id of the override the caller
// read. When the offering's open override is no longer that version (another
// administrator replaced or removed it), the close is refused with 409 and
// nothing changes.
type CloseSellOverrideRequest struct {
	ExpectedOpenVersionID *uint  `json:"expected_open_version_id" binding:"required"`
	Reason                string `json:"reason" binding:"required"`
}

// SetUnlinkedOfferingPriceRequest is PUT /manage/offerings/:offeringId/price,
// the price of an offering with no model. expected_price is required: the
// price the caller read (lines empty when it had none). When the offering's
// price is no longer that one, the write is refused with 409 and nothing
// changes. expected_upstream_model_id, when sent, guards the upstream
// id as on UpdateOfferingRequest.
type SetUnlinkedOfferingPriceRequest struct {
	ExpectedPrice           *domainmodel.Pricing `json:"expected_price" binding:"required"`
	ExpectedUpstreamModelID *string              `json:"expected_upstream_model_id"`
	Price                   domainmodel.Pricing  `json:"price" binding:"required"`
	Reason                  string               `json:"reason" binding:"required"`
}

// CatalogReasonRequest carries only a reason: DELETE
// /manage/offerings/:offeringId/costs/manual and POST
// /manage/discovery/:discoveredId/ignore.
type CatalogReasonRequest struct {
	Reason string `json:"reason" binding:"required"`
}

// CostDecisionRequest is POST /manage/discovery/:discoveredId/cost-decision.
// accept=true closes the manual cost so the synced one applies; false keeps
// the manual cost. Both record the change as seen. The optional seen ids bind
// the decision to the versions the admin was shown.
type CostDecisionRequest struct {
	Accept *bool  `json:"accept" binding:"required"`
	Reason string `json:"reason" binding:"required"`
	// The newest synced cost version id the admin saw; 409 if no longer newest.
	SeenSyncedCostID *uint `json:"seen_synced_cost_id"`
	// The cost-in-force version id the admin saw; 409 if no longer in force.
	SeenEffectiveCostID *uint `json:"seen_effective_cost_id"`
}
