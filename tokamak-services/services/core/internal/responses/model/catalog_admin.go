package modelresponses

import (
	"time"

	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
)

// The responses of the catalog admin area, /v1/admin/models/manage.
// Ids are numeric. Money in a preview is a decimal string in USD; prices are
// the Pricing shape, in micro-USD.

// CatalogModelResponse is a model.
type CatalogModelResponse struct {
	ID                  uint    `json:"id"`
	PublicID            string  `json:"public_id"`
	DisplayName         string  `json:"display_name"`
	Family              string  `json:"family"`
	Description         *string `json:"description"`
	ContextLength       *int    `json:"context_length"`
	MaxCompletionTokens *int    `json:"max_completion_tokens"`
	SupportsImages      bool    `json:"supports_images"`
	SupportsEmbeddings  bool    `json:"supports_embeddings"`
	SupportsReasoning   bool    `json:"supports_reasoning"`
	SupportsInstruct    bool    `json:"supports_instruct"`
	SupportsAudio       bool    `json:"supports_audio"`
	SupportsVideo       bool    `json:"supports_video"`
	SupportsTools       bool    `json:"supports_tools"`
	SupportsBrowser     bool    `json:"supports_browser"`
	RequiresFeatureFlag *string `json:"requires_feature_flag"`
	// Lifecycle is draft, live or retired.
	Lifecycle string    `json:"lifecycle"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// BuildCatalogModelResponse converts a model.
func BuildCatalogModelResponse(m *domainmodel.ModelCatalog) CatalogModelResponse {
	r := CatalogModelResponse{
		ID: m.ID, PublicID: m.PublicID, DisplayName: m.ModelDisplayName, Family: m.Family,
		Description: m.Description, ContextLength: m.ContextLength,
		SupportsImages: m.SupportsImages, SupportsEmbeddings: m.SupportsEmbeddings,
		SupportsReasoning: m.SupportsReasoning, SupportsInstruct: m.SupportsInstruct,
		SupportsAudio: m.SupportsAudio, SupportsVideo: m.SupportsVideo,
		SupportsTools: m.SupportsTools, SupportsBrowser: m.SupportsBrowser,
		RequiresFeatureFlag: m.RequiresFeatureFlag, Lifecycle: string(m.Lifecycle),
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
	switch v := m.Extras[catalogadmin.MaxCompletionTokensExtra].(type) {
	case int:
		r.MaxCompletionTokens = &v
	case float64:
		n := int(v)
		r.MaxCompletionTokens = &n
	}
	return r
}

// UnitRangeResponse is the lowest and highest amount of one unit.
type UnitRangeResponse struct {
	Unit        string `json:"unit"`
	MinMicroUSD int64  `json:"min_amount_micro_usd"`
	MaxMicroUSD int64  `json:"max_amount_micro_usd"`
}

// CatalogModelSummaryResponse is one row of GET /manage/models.
type CatalogModelSummaryResponse struct {
	ID          uint   `json:"id"`
	PublicID    string `json:"public_id"`
	DisplayName string `json:"display_name"`
	Lifecycle   string `json:"lifecycle"`
	// DefaultSellPrice is null when the model has no default.
	DefaultSellPrice *domainmodel.Pricing `json:"default_sell_price"`
	// CostRange spans the costs in effect of the model's offerings, per unit.
	CostRange             []UnitRangeResponse `json:"cost_range"`
	OfferingCount         int                 `json:"offering_count"`
	EligibleOfferingCount int                 `json:"eligible_offering_count"`
}

// CatalogModelListResponse is GET /manage/models.
type CatalogModelListResponse struct {
	Data  []CatalogModelSummaryResponse `json:"data"`
	Total int                           `json:"total"`
}

// BuildCatalogModelList converts the model list.
func BuildCatalogModelList(rows []catalogadmin.ModelSummary) CatalogModelListResponse {
	out := CatalogModelListResponse{Data: make([]CatalogModelSummaryResponse, 0, len(rows)), Total: len(rows)}
	for _, s := range rows {
		r := CatalogModelSummaryResponse{
			ID: s.Model.ID, PublicID: s.Model.PublicID, DisplayName: s.Model.ModelDisplayName,
			Lifecycle: string(s.Model.Lifecycle), DefaultSellPrice: s.DefaultSell,
			CostRange: make([]UnitRangeResponse, 0, len(s.CostRange)), OfferingCount: s.OfferingCount,
			EligibleOfferingCount: s.EligibleOfferings,
		}
		for _, u := range s.CostRange {
			r.CostRange = append(r.CostRange, UnitRangeResponse{Unit: string(u.Unit), MinMicroUSD: int64(u.Min), MaxMicroUSD: int64(u.Max)})
		}
		out.Data = append(out.Data, r)
	}
	return out
}

// PriceInEffect is a resolved price and where it came from.
type PriceInEffect struct {
	// Price is null when Source is "none".
	Price *domainmodel.Pricing `json:"price"`
	// Source is "override", "default" or "none" for a sell price, and
	// "manual", "synced", "legacy" or "none" for a cost.
	Source    string `json:"source"`
	VersionID *uint  `json:"version_id"`
}

// CatalogOfferingResponse is an offering with its prices in effect.
type CatalogOfferingResponse struct {
	ID             uint   `json:"id"`
	PublicID       string `json:"public_id"`
	ModelID        *uint  `json:"model_id"`
	ProviderID     uint   `json:"provider_id"`
	ProviderName   string `json:"provider_name"`
	ProviderActive bool   `json:"provider_active"`
	// UpstreamModelID is what is sent upstream.
	UpstreamModelID string `json:"upstream_model_id"`
	Active          bool   `json:"active"`
	// Eligible: active, not paused, on an active provider.
	Eligible      bool                     `json:"eligible"`
	RoutePosition *int                     `json:"route_position"`
	PausedAt      *time.Time               `json:"paused_at"`
	PausedReason  *string                  `json:"paused_reason"`
	MissedSyncs   int                      `json:"missed_syncs"`
	TokenLimits   *domainmodel.TokenLimits `json:"token_limits"`
	Sell          PriceInEffect            `json:"sell"`
	Cost          PriceInEffect            `json:"cost"`
}

// BuildCatalogOfferingResponse converts an offering view.
func BuildCatalogOfferingResponse(v catalogadmin.OfferingView) CatalogOfferingResponse {
	pm := v.Offering
	r := CatalogOfferingResponse{
		ID: pm.ID, PublicID: pm.PublicID, ModelID: pm.ModelCatalogID, ProviderID: pm.ProviderID,
		UpstreamModelID: pm.ProviderOriginalModelID, Active: pm.Active, Eligible: v.Eligible,
		RoutePosition: pm.RoutePosition, PausedAt: pm.PausedAt, MissedSyncs: pm.MissedSyncs,
		TokenLimits: pm.TokenLimits,
		Sell:        PriceInEffect{Source: "none"},
		Cost:        PriceInEffect{Source: "none"},
	}
	if pm.PausedReason != "" {
		reason := pm.PausedReason
		r.PausedReason = &reason
	}
	if v.Provider != nil {
		r.ProviderName, r.ProviderActive = v.Provider.DisplayName, v.Provider.Active
	}
	if p := v.Price; p.SellPriced {
		price := p.Sell
		r.Sell = PriceInEffect{Price: &price, Source: "default", VersionID: p.SellVersionID}
		if p.SellOverride {
			r.Sell.Source = "override"
		}
	}
	if p := v.Price; p.CostPriced {
		price := p.Cost
		r.Cost = PriceInEffect{Price: &price, Source: string(p.CostSource), VersionID: p.CostVersionID}
	}
	return r
}

// BuildCatalogOfferingResponses converts offering views in order.
func BuildCatalogOfferingResponses(views []catalogadmin.OfferingView) []CatalogOfferingResponse {
	out := make([]CatalogOfferingResponse, 0, len(views))
	for _, v := range views {
		out = append(out, BuildCatalogOfferingResponse(v))
	}
	return out
}

// CatalogModelDetailResponse is GET /manage/models/:modelId.
type CatalogModelDetailResponse struct {
	Model CatalogModelResponse `json:"model"`
	// Offerings are in route order: first to serve first.
	Offerings []CatalogOfferingResponse `json:"offerings"`
}

// LifecycleResponse is POST /manage/models/:modelId/lifecycle.
type LifecycleResponse struct {
	Model CatalogModelResponse `json:"model"`
	// Warnings are go-live checks that did not block, such as a sell price
	// below cost.
	Warnings []string `json:"warnings"`
}

// GoLiveRefusalResponse is the 409 body when a model cannot go live.
type GoLiveRefusalResponse struct {
	Code     string   `json:"code"`
	Error    string   `json:"error"`
	Message  string   `json:"message"`
	Blocks   []string `json:"blocks"`
	Warnings []string `json:"warnings"`
}

// FirstOfferingResponse is the offering that serves first and its sell
// price.
type FirstOfferingResponse struct {
	OfferingID uint                 `json:"offering_id"`
	SellPrice  *domainmodel.Pricing `json:"sell_price"`
}

func buildFirst(f *catalogadmin.FirstOffering) *FirstOfferingResponse {
	if f == nil {
		return nil
	}
	r := &FirstOfferingResponse{OfferingID: f.OfferingID}
	if f.SellPriced {
		p := f.Sell
		r.SellPrice = &p
	}
	return r
}

// ReorderResponse is PUT /manage/models/:modelId/offering-order. Before and
// After are the first eligible offering; null when none is eligible.
type ReorderResponse struct {
	Offerings []CatalogOfferingResponse `json:"offerings"`
	Before    *FirstOfferingResponse    `json:"before"`
	After     *FirstOfferingResponse    `json:"after"`
}

// BuildReorderResponse converts a reorder.
func BuildReorderResponse(views []catalogadmin.OfferingView, res *catalogadmin.ReorderResult) ReorderResponse {
	return ReorderResponse{Offerings: BuildCatalogOfferingResponses(views), Before: buildFirst(res.Before), After: buildFirst(res.After)}
}

// SellPriceVersionResponse is one sell-price version. offering_id is null for
// the model default.
type SellPriceVersionResponse struct {
	ID            uint                `json:"id"`
	ModelID       uint                `json:"model_id"`
	OfferingID    *uint               `json:"offering_id"`
	Price         domainmodel.Pricing `json:"price"`
	EffectiveFrom time.Time           `json:"effective_from"`
	SupersededAt  *time.Time          `json:"superseded_at"`
	// Open is true for the version in effect.
	Open      bool   `json:"open"`
	CreatedBy *uint  `json:"created_by"`
	Reason    string `json:"reason"`
}

// BuildSellPriceVersionResponse converts a sell-price version.
func BuildSellPriceVersionResponse(v domainmodel.SellPriceVersion) SellPriceVersionResponse {
	return SellPriceVersionResponse{ID: v.ID, ModelID: v.ModelCatalogID, OfferingID: v.ProviderModelID, Price: v.Price,
		EffectiveFrom: v.EffectiveFrom, SupersededAt: v.SupersededAt, Open: v.SupersededAt == nil, CreatedBy: v.CreatedBy, Reason: v.Reason}
}

func buildSellVersions(vs []domainmodel.SellPriceVersion) []SellPriceVersionResponse {
	out := make([]SellPriceVersionResponse, 0, len(vs))
	for _, v := range vs {
		out = append(out, BuildSellPriceVersionResponse(v))
	}
	return out
}

// OverrideHistoryResponse is one offering's override history.
type OverrideHistoryResponse struct {
	OfferingID uint                       `json:"offering_id"`
	Versions   []SellPriceVersionResponse `json:"versions"`
}

// SellPriceHistoryResponse is GET /manage/models/:modelId/prices, newest
// first.
type SellPriceHistoryResponse struct {
	Default   []SellPriceVersionResponse `json:"default"`
	Overrides []OverrideHistoryResponse  `json:"overrides"`
}

// BuildSellPriceHistoryResponse converts a sell-price history; overrides are
// ordered by offering id.
func BuildSellPriceHistoryResponse(h *catalogadmin.SellHistory) SellPriceHistoryResponse {
	out := SellPriceHistoryResponse{Default: buildSellVersions(h.Default), Overrides: []OverrideHistoryResponse{}}
	ids := make([]uint, 0, len(h.Overrides))
	for id := range h.Overrides {
		ids = append(ids, id)
	}
	sortUints(ids)
	for _, id := range ids {
		out.Overrides = append(out.Overrides, OverrideHistoryResponse{OfferingID: id, Versions: buildSellVersions(h.Overrides[id])})
	}
	return out
}

func sortUints(xs []uint) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}

// CostVersionResponse is one cost version.
type CostVersionResponse struct {
	ID            uint                `json:"id"`
	OfferingID    uint                `json:"offering_id"`
	Price         domainmodel.Pricing `json:"price"`
	Source        string              `json:"source"`
	EffectiveFrom time.Time           `json:"effective_from"`
	SupersededAt  *time.Time          `json:"superseded_at"`
	Open          bool                `json:"open"`
	CreatedBy     *uint               `json:"created_by"`
	Reason        string              `json:"reason"`
}

// BuildCostVersionResponse converts a cost version.
func BuildCostVersionResponse(v domainmodel.CostVersion) CostVersionResponse {
	return CostVersionResponse{ID: v.ID, OfferingID: v.ProviderModelID, Price: v.Price, Source: string(v.Source),
		EffectiveFrom: v.EffectiveFrom, SupersededAt: v.SupersededAt, Open: v.SupersededAt == nil, CreatedBy: v.CreatedBy, Reason: v.Reason}
}

func buildCostPtr(v *domainmodel.CostVersion) *CostVersionResponse {
	if v == nil {
		return nil
	}
	r := BuildCostVersionResponse(*v)
	return &r
}

// CostHistoryResponse is GET /manage/offerings/:offeringId/costs, newest
// first.
type CostHistoryResponse struct {
	Data []CostVersionResponse `json:"data"`
}

// BuildCostHistoryResponse converts a cost history.
func BuildCostHistoryResponse(vs []domainmodel.CostVersion) CostHistoryResponse {
	out := CostHistoryResponse{Data: make([]CostVersionResponse, 0, len(vs))}
	for _, v := range vs {
		out.Data = append(out.Data, BuildCostVersionResponse(v))
	}
	return out
}

// PricePreviewResponse is POST /manage/models/:modelId/prices/preview: the
// last 30 days of the affected offerings' usage, re-rated at the price in
// effect and at the proposed one. Amounts are USD decimal strings.
type PricePreviewResponse struct {
	Since       time.Time `json:"since"`
	OfferingIDs []uint    `json:"offering_ids"`
	Requests    int       `json:"requests"`
	// ChargedUSD is the settled customer charge of those requests that carry
	// one (token_usage.settled_at set), SettledRequests of them.
	ChargedUSD      string `json:"charged_usd"`
	SettledRequests int    `json:"settled_requests"`
	// UnsettledEstimateUSD is the recorded estimated_cost_usd of the other
	// requests: an analytics estimate, not a charge (billing bypassed or not
	// enabled, a shadow or free settlement, or not settled yet).
	UnsettledEstimateUSD string `json:"unsettled_estimate_usd"`
	CurrentUSD           string `json:"current_usd"`
	ProposedUSD          string `json:"proposed_usd"`
	DifferenceUSD        string `json:"difference_usd"`
	Organizations        int    `json:"organizations"`
	// FallbackShare is the share of requests matched by model and provider
	// name because they carry no routing decision.
	FallbackShare float64 `json:"fallback_share"`
	// AmbiguousFallbackRows counts requests with no routing decision whose
	// provider serves several of the offerings at different prices, or
	// whose provider name several providers serving the model key share. No
	// one price applies, so they are left out of requests and every total,
	// and the preview is approximate.
	AmbiguousFallbackRows int `json:"ambiguous_fallback_rows"`
	// VoiceRows counts Realtime turns and speech requests. Their stored
	// token counts sum text, audio and image tokens without the split by
	// class, so they cannot be re-rated and are left out of requests and
	// every total.
	VoiceRows int `json:"voice_rows"`
	// UnrateableRows counts requests whose stored token counts the rater
	// refuses (for example more 1-hour cache writes than cache writes). They
	// are left out of requests and every total.
	UnrateableRows int `json:"unrateable_rows"`
	// UnreportedRows counts requests recorded without reported usage (an
	// upstream failure). Settlement charges them nothing, so they are left
	// out of requests and every total.
	UnreportedRows int `json:"unreported_rows"`
	// UnknownDialectRows counts requests whose recorded source names no
	// billing dialect, so which of their counts settlement charged cannot be
	// recovered. They are left out of requests and every total.
	UnknownDialectRows int `json:"unknown_dialect_rows"`
	// UnratedUnits are priced units stored usage cannot reconstruct; the
	// totals leave out what they cost.
	UnratedUnits []domainmodel.PriceUnit `json:"unrated_units"`
}

// BuildPricePreviewResponse converts a preview.
func BuildPricePreviewResponse(res *offeringprice.PreviewResult, offeringIDs []uint) PricePreviewResponse {
	if offeringIDs == nil {
		offeringIDs = []uint{}
	}
	return PricePreviewResponse{
		Since: res.Since, OfferingIDs: offeringIDs, Requests: res.Rows,
		ChargedUSD: res.ChargedTotal.String(), SettledRequests: res.SettledRows, UnsettledEstimateUSD: res.EstimatedTotal.String(),
		CurrentUSD: res.OldTotal.String(), ProposedUSD: res.NewTotal.String(),
		DifferenceUSD: res.Difference.String(), Organizations: res.Organizations, FallbackShare: res.FallbackShare,
		AmbiguousFallbackRows: res.AmbiguousFallbackRows, VoiceRows: res.VoiceRows, UnrateableRows: res.UnrateableRows,
		UnreportedRows: res.UnreportedRows, UnknownDialectRows: res.UnknownDialectRows,
		UnratedUnits: res.UnratedUnits,
	}
}

// DiscoveredModelResponse is a discovered upstream model with what the inbox
// shows next to it. The offering fields are set only once it is mapped.
type DiscoveredModelResponse struct {
	ID                        uint                     `json:"id"`
	ProviderID                uint                     `json:"provider_id"`
	UpstreamModelID           string                   `json:"upstream_model_id"`
	ReportedPrice             *domainmodel.Pricing     `json:"reported_price"`
	ReportedLimits            *domainmodel.TokenLimits `json:"reported_limits"`
	SuggestedModelPublicID    *string                  `json:"suggested_model_public_id"`
	OfferingID                *uint                    `json:"offering_id"`
	FirstSeenAt               time.Time                `json:"first_seen_at"`
	LastSeenAt                time.Time                `json:"last_seen_at"`
	IgnoredAt                 *time.Time               `json:"ignored_at"`
	AcknowledgedCostVersionID *uint                    `json:"acknowledged_cost_version_id"`
	MissedSyncs               int                      `json:"missed_syncs"`
	PausedAt                  *time.Time               `json:"paused_at"`
	EffectiveCost             *CostVersionResponse     `json:"effective_cost"`
	NewestSyncedCost          *CostVersionResponse     `json:"newest_synced_cost"`
}

// BuildDiscoveredModelResponse converts a discovered row.
func BuildDiscoveredModelResponse(d domainmodel.DiscoveredModel) DiscoveredModelResponse {
	return DiscoveredModelResponse{
		ID: d.ID, ProviderID: d.ProviderID, UpstreamModelID: d.UpstreamModelID, ReportedPrice: d.ReportedPrice,
		ReportedLimits: d.ReportedLimits, SuggestedModelPublicID: d.SuggestedModelPublicID, OfferingID: d.ProviderModelID,
		FirstSeenAt: d.FirstSeenAt, LastSeenAt: d.LastSeenAt, IgnoredAt: d.IgnoredAt,
		AcknowledgedCostVersionID: d.AcknowledgedCostVersionID,
	}
}

// DiscoveryListResponse is GET /manage/discovery.
type DiscoveryListResponse struct {
	Data []DiscoveredModelResponse `json:"data"`
}

// BuildDiscoveryListResponse converts an inbox view.
func BuildDiscoveryListResponse(rows []domainmodel.InboxRow) DiscoveryListResponse {
	out := DiscoveryListResponse{Data: make([]DiscoveredModelResponse, 0, len(rows))}
	for _, row := range rows {
		r := BuildDiscoveredModelResponse(row.DiscoveredModel)
		r.MissedSyncs, r.PausedAt = row.MissedSyncs, row.PausedAt
		r.EffectiveCost, r.NewestSyncedCost = buildCostPtr(row.EffectiveCost), buildCostPtr(row.NewestSyncedCost)
		out.Data = append(out.Data, r)
	}
	return out
}
