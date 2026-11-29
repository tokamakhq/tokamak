package model

import (
	"context"
	"strings"
	"time"

	"tokamak/core/internal/domain/query"
)

// Fields of this type carry swaggertype:"integer": without it swag reads the
// unexported jevInputMicroUSDPer1K constant (jev.go) as MicroUSD's only enum
// value, and the spec would reject every real price.
type MicroUSD int64

type PriceUnit string

const (
	Per1KPromptTokens        PriceUnit = "per_1k_prompt_tokens"         //nolint:gosec // G101: price unit identifier, not a credential
	Per1KCompletionTokens    PriceUnit = "per_1k_completion_tokens"     //nolint:gosec // G101: price unit identifier, not a credential
	Per1KCacheCreationTokens PriceUnit = "per_1k_cache_creation_tokens" //nolint:gosec // G101: price unit identifier, not a credential
	// Per1KCacheCreation1hTokens prices cache writes made with a one-hour TTL
	// (Anthropic's `cache_control.ttl: "1h"`), which upstreams list at a higher
	// rate than the default five-minute write. Per1KCacheCreationTokens keeps
	// pricing every other cache write. A catalog without this line prices 1h
	// writes at the Per1KCacheCreationTokens rate, never at zero (see
	// billingceiling.RateFromSnapshot).
	Per1KCacheCreation1hTokens PriceUnit = "per_1k_cache_creation_1h_tokens" //nolint:gosec // G101: price unit identifier, not a credential
	Per1KCacheReadTokens       PriceUnit = "per_1k_cache_read_tokens"        //nolint:gosec // G101: price unit identifier, not a credential
	PerRequest                 PriceUnit = "per_request"
	PerImage                   PriceUnit = "per_image"
	PerWebSearch               PriceUnit = "per_web_search"
	PerInternalReasoning       PriceUnit = "per_internal_reasoning"

	// The voice units (OpenAI Realtime and transcription). Realtime reports
	// each input and output class separately, so each has its own rate; text
	// tokens keep the Per1KPromptTokens / Per1KCompletionTokens /
	// Per1KCacheReadTokens lines above. A catalog without one of the cached
	// or image lines rates those tokens at the matching uncached input rate,
	// never at zero (billingceiling.RateFromSnapshot).
	Per1KAudioInputTokens     PriceUnit = "per_1k_audio_input_tokens"      //nolint:gosec // G101: price unit identifier, not a credential
	Per1KAudioOutputTokens    PriceUnit = "per_1k_audio_output_tokens"     //nolint:gosec // G101: price unit identifier, not a credential
	Per1KAudioCacheReadTokens PriceUnit = "per_1k_audio_cache_read_tokens" //nolint:gosec // G101: price unit identifier, not a credential
	Per1KImageInputTokens     PriceUnit = "per_1k_image_input_tokens"      //nolint:gosec // G101: price unit identifier, not a credential
	Per1KImageCacheReadTokens PriceUnit = "per_1k_image_cache_read_tokens" //nolint:gosec // G101: price unit identifier, not a credential
	// Per1KAudioInputSeconds prices duration-billed transcription
	// (gpt-transcribe, gpt-live-transcribe) per thousand seconds of input
	// audio, which keeps sub-micro-dollar per-second rates integral:
	// $0.000283/s is 283333 micro-USD per 1K seconds.
	Per1KAudioInputSeconds PriceUnit = "per_1k_audio_input_seconds"
)

// knownPriceUnits is the closed set this build can price. A catalog carrying
// anything else is refused rather than priced at zero for the part nobody
// understood (billingceiling, AZ-27).
//
// per_1k_cache_creation_1h_tokens joined the set with the 1h/5m metering
// split. A replica on an OLDER build still refuses a catalog
// that carries it, which is why the 1h catalog lines may only be added once
// every replica runs a build that knows the unit (docs/reference/billing.md).
var knownPriceUnits = map[PriceUnit]bool{
	Per1KPromptTokens: true, Per1KCompletionTokens: true, Per1KCacheCreationTokens: true,
	Per1KCacheCreation1hTokens: true, Per1KCacheReadTokens: true, PerRequest: true, PerImage: true,
	PerWebSearch: true, PerInternalReasoning: true, Per1KAudioInputTokens: true, Per1KAudioOutputTokens: true,
	Per1KAudioCacheReadTokens: true, Per1KImageInputTokens: true, Per1KImageCacheReadTokens: true,
	Per1KAudioInputSeconds: true,
}

// KnownPriceUnit reports whether this build can price u. The billing ceiling
// refuses a price carrying any other unit, and the catalog checks judge a
// price the same way (PricesRequiredUnits), so both read this one set.
func KnownPriceUnit(u PriceUnit) bool {
	return knownPriceUnits[u]
}

// VoiceTokenUnits are the per-1K token units the voice dialects add.
func VoiceTokenUnits() []PriceUnit {
	return []PriceUnit{Per1KAudioInputTokens, Per1KAudioOutputTokens, Per1KAudioCacheReadTokens,
		Per1KImageInputTokens, Per1KImageCacheReadTokens}
}

// PriceLine is a single line item (e.g., prompt token price).
type PriceLine struct {
	Unit     PriceUnit `json:"unit"`
	Amount   MicroUSD  `json:"amount_micro_usd" swaggertype:"integer"` // e.g., 15000 -> $0.0150
	Currency string    `json:"currency"`                               // "USD" (fixed if you only bill in USD)
}

// Pricing groups price lines for a model.
type Pricing struct {
	Lines []PriceLine `json:"lines"` // flexible: add/remove units without schema churn
}

// TokenLimits for context and completion.
type TokenLimits struct {
	ContextLength       int `json:"context_length"`        // e.g., 400000
	MaxCompletionTokens int `json:"max_completion_tokens"` // e.g., 128000
}

// ReasoningModeOption describes a selectable reasoning/auto mode for UI hints.
type ReasoningModeOption struct {
	Name                string   `json:"name"`
	DisplayName         string   `json:"display_name"`
	Description         string   `json:"description,omitempty"`
	LatencyHintMs       *int     `json:"latency_hint_ms,omitempty"`
	PriceHintMultiplier *float64 `json:"price_hint_multiplier,omitempty"`
}

// ReasoningConfig contains all reasoning-related configuration for a model.
type ReasoningConfig struct {
	EffortLevels    []string              `json:"effort_levels,omitempty"`    // e.g., ["low","medium","high"]
	DefaultEffort   string                `json:"default_effort,omitempty"`   // Default effort level
	MaxTokens       *int                  `json:"max_tokens,omitempty"`       // Max tokens for reasoning output
	PriceMultiplier *float64              `json:"price_multiplier,omitempty"` // Price multiplier vs standard mode
	LatencyHintMs   *int                  `json:"latency_hint_ms,omitempty"`  // Estimated added latency
	ModeDisplay     []ReasoningModeOption `json:"mode_display,omitempty"`     // UI display options
}

// PricingSource says where a provider model's price came from. Sync (native or legacy)
// rewrites the price of a PricingSourceSynced row only; an administrator's edit
// switches the row to PricingSourceManual and sync leaves the price alone.
type PricingSource string

const (
	PricingSourceSynced PricingSource = "synced"
	PricingSourceManual PricingSource = "manual"
)

// NormalizePricingSource maps an empty or unknown value to PricingSourceSynced.
func NormalizePricingSource(s PricingSource) PricingSource {
	if s == PricingSourceManual {
		return PricingSourceManual
	}
	return PricingSourceSynced
}

// ProviderModel describes a specific model under a provider.
type ProviderModel struct {
	ID                      uint             `json:"id"`
	OrganizationID          uint             `json:"organization_id"` // owning org; inherited from provider
	PublicID                string           `json:"public_id"`
	ProviderID              uint             `json:"provider_id"`
	Kind                    ProviderKind     `json:"kind"`
	ModelCatalogID          *uint            `json:"model_catalog_id"`
	ModelPublicID           string           `json:"model_public_id"`            // Matches model_catalog.PublicID (canonical vendor/model format)
	ModelDisplayName        string           `json:"model_display_name"`         // User-friendly display name for the model (defaults to ModelPublicID)
	ProviderOriginalModelID string           `json:"provider_original_model_id"` // Original model ID from provider API (chat.Model.ID)
	Category                string           `json:"category"`                   // Category for grouping models (e.g., "Chat", "Embedding", "Image")
	CategoryOrderNumber     int              `json:"category_order_number"`      // Order number for sorting categories
	ModelOrderNumber        int              `json:"model_order_number"`         // Order number for sorting models within a category
	Pricing                 Pricing          `json:"pricing"`
	PricingSource           PricingSource    `json:"pricing_source"`
	TokenLimits             *TokenLimits     `json:"token_limits,omitempty"` // override provider top caps
	SupportsAutoMode        bool             `json:"supports_auto_mode"`
	SupportsThinkingMode    bool             `json:"supports_thinking_mode"`
	DefaultConversationMode string           `json:"default_conversation_mode,omitempty"`
	ReasoningConfig         *ReasoningConfig `json:"reasoning_config,omitempty"`
	ProviderFlags           map[string]any   `json:"provider_flags,omitempty"`
	Active                  bool             `json:"active"`
	// The offering fields below are read from the database but never written
	// by Create or Update; only the dedicated ProviderModelRepository methods
	// (SetRoutePositions, Pause, Resume, SetMissedSyncs) write them.
	//
	// RoutePosition is the admin's order among a model's offerings: lowest
	// first, nil after every number.
	RoutePosition *int `json:"route_position,omitempty"`
	// PausedAt and PausedReason are set together. A paused offering takes no
	// new traffic and keeps its Active value, so resuming restores it.
	PausedAt     *time.Time `json:"paused_at,omitempty"`
	PausedReason string     `json:"paused_reason,omitempty"`
	// MissedSyncs counts full syncs in a row that did not list the offering.
	MissedSyncs int `json:"missed_syncs"`
	// LastMissListedAt is the listing time of the last missed sync applied
	// to the offering (SetMissListedAt). A sync whose listing started before
	// it neither resets MissedSyncs nor resumes the offering.
	LastMissListedAt *time.Time `json:"-"`
	// Offering is what the offering price source resolved for this row on
	// the inference path (domain/pricesource): never stored, nil when the
	// price source is legacy or the row was not read for inference.
	Offering  *OfferingPricing `json:"-"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
}

// The reasons an offering can be paused.
const (
	// PausedReasonMissedSyncs is an automatic pause: the provider stopped
	// listing the model. A later sync that lists it again resumes it.
	PausedReasonMissedSyncs = "missed_syncs"
	// PausedReasonAdmin is an administrator's pause; only an administrator
	// resumes it.
	PausedReasonAdmin = "admin"
)

// ValidPausedReason reports whether reason is one an offering can be paused
// with.
func ValidPausedReason(reason string) bool {
	return reason == PausedReasonMissedSyncs || reason == PausedReasonAdmin
}

// Eligible reports whether the offering itself may take new traffic: it is
// active and not paused. Its provider and model have their own checks.
func (pm *ProviderModel) Eligible() bool {
	return pm != nil && pm.Active && pm.PausedAt == nil
}

// ServableRows keeps the rows whose provider was resolved (in providers)
// and is active: the provider half of inference's candidate set, applied
// before any selection so a dead provider's row never wins. Inference
// (handlers/models keepServableProviderModels) and bring your own key's
// list price both use it.
func ServableRows(rows []*ProviderModel, providers map[uint]*Provider) []*ProviderModel {
	servable := make([]*ProviderModel, 0, len(rows))
	for _, pm := range rows {
		if pm == nil {
			continue
		}
		provider, ok := providers[pm.ProviderID]
		if !ok || provider == nil || !provider.Active {
			continue
		}
		servable = append(servable, pm)
	}
	return servable
}

// LegacyBillable reports whether the offering has a legacy price of its own:
// admission prices a request it serves from provider_models.pricing when that
// carries any line, and from the model-wide rate of its key when it carries
// none, whatever its catalog sell price. Whether those lines price
// every unit a request needs is Billable.
func (pm *ProviderModel) LegacyBillable() bool {
	return pm != nil && len(pm.Pricing.Lines) > 0
}

// Billable reports whether the offering's legacy price carries every unit
// admission requires of a request in the dialect the offering serves
// (ServedDialect, PricesRequiredUnits).
func (pm *ProviderModel) Billable() bool {
	return pm != nil && PricesRequiredUnits(pm.ServedDialect(), pm.Pricing)
}

// ServedDialect is the request shape an offering is served for, which
// selects the units admission requires of its price.
type ServedDialect string

const (
	// ServedText is a chat, messages or responses request.
	ServedText ServedDialect = "text"
	// ServedImages is an Images API request.
	ServedImages ServedDialect = "images"
	// ServedTranscription is a duration-billed transcription.
	ServedTranscription ServedDialect = "transcription"
	// ServedRealtime is a Realtime turn or a speech request, which admission
	// prices as a Realtime turn.
	ServedRealtime ServedDialect = "realtime"
	// ServedWebTools is one web search or fetch call. No provider model is
	// classified as one; web search providers are priced elsewhere.
	ServedWebTools ServedDialect = "web_tools"
)

// RequiredUnits names, for a message, the units admission requires of a
// price in the dialect (PricesRequiredUnits).
func (d ServedDialect) RequiredUnits() string {
	switch d {
	case ServedImages:
		return "a per_image or per_request rate"
	case ServedTranscription:
		return "a per_1k_audio_input_seconds rate"
	case ServedRealtime:
		return "a prompt, a completion, an audio input and an audio output token rate"
	case ServedWebTools:
		return "a per_web_search or per_request rate"
	default:
		// values not listed above need no handling here
	}
	return "an input-token and a completion-token rate"
}

// ServedDialect is ServedDialectAt the offering's own legacy price.
func (pm *ProviderModel) ServedDialect() ServedDialect {
	if pm == nil {
		return ServedText
	}
	return pm.ServedDialectAt(pm.Pricing)
}

// ServedDialectAt classifies the offering by what it is and, for a model
// whose id names no dialect, by whether price bills audio by the second.
// A voice model id (IsVoiceModelID) is a transcription model when it
// names transcription (*whisper*, *transcribe*) and a Realtime model
// otherwise: gpt-realtime-whisper is a transcription-session default that
// Realtime admission probes for audio seconds (DialectTranscription), not
// a Realtime turn; a category naming images ("Image Generation", as discovery
// infers one from an image output modality) or an image model id
// (dall-e-*, gpt-image-*) is an image model; a model whose price carries a
// duration line (PricesAudioSeconds) is a transcription model, the one unit
// the transcription endpoint's admission prices whatever the model's id (a
// Deepgram nova-3 billed per second); anything else is a text model. A price
// missing a unit therefore cannot move a model out of the dialect that
// requires it. An offering is judged for that one dialect: a model that also
// answers another shape is refused by admission there unless its price
// carries that shape's units as well.
func (pm *ProviderModel) ServedDialectAt(price Pricing) ServedDialect {
	if pm == nil {
		return ServedText
	}
	for _, id := range []string{pm.ProviderOriginalModelID, pm.ModelPublicID} {
		if IsVoiceModelID(id) {
			if isTranscriptionModelID(id) {
				return ServedTranscription
			}
			return ServedRealtime
		}
	}
	if strings.Contains(strings.ToLower(pm.Category), "image") ||
		isImageModelID(pm.ProviderOriginalModelID) || isImageModelID(pm.ModelPublicID) {
		return ServedImages
	}
	if PricesAudioSeconds(price) {
		return ServedTranscription
	}
	return ServedText
}

// PricesAudioSeconds reports whether a price bills audio by the second
// (per_1k_audio_input_seconds), the unit transcription admission prices
// (billingceiling DialectTranscription). It is the one rule that marks a
// model a transcription model by its price, for ServedDialectAt and for the
// voice listing (IsVoiceModel) alike.
func PricesAudioSeconds(price Pricing) bool {
	for _, l := range price.Lines {
		if l.Unit == Per1KAudioInputSeconds {
			return true
		}
	}
	return false
}

// imageModelPrefixes name OpenAI's image generation models: dall-e-*,
// gpt-image-*.
var imageModelPrefixes = []string{"dall-e", "gpt-image"}

func isImageModelID(id string) bool {
	id = bareModelID(id)
	for _, p := range imageModelPrefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

func bareModelID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	return id
}

func isTranscriptionModelID(id string) bool {
	id = bareModelID(id)
	return strings.Contains(id, "whisper") || strings.Contains(id, "transcribe")
}

// PricesRequiredUnits reports whether a price carries every unit admission
// requires before it bounds a request of the dialect
// (billingceiling.missingRequiredUnits), so that no consumed unit is priced
// at zero by omission:
//   - text: an input-token rate (prompt or cache) and a completion rate;
//   - images: per_image or per_request;
//   - transcription: per_1k_audio_input_seconds;
//   - realtime: prompt, completion, audio input and audio output rates;
//   - web tools: per_web_search or per_request.
//
// A per_request line alone therefore prices an image model and no text
// model. A price carrying a line the ceiling refuses (PriceLineRefusal: a
// unit this build cannot price, or a negative amount) prices nothing,
// whatever else it carries: the ceiling refuses the whole price for it.
func PricesRequiredUnits(d ServedDialect, p Pricing) bool {
	has := map[PriceUnit]bool{}
	for _, l := range p.Lines {
		if PriceLineRefusal(l) != "" {
			return false
		}
		has[l.Unit] = true
	}
	switch d {
	case ServedImages:
		return has[PerImage] || has[PerRequest]
	case ServedTranscription:
		return has[Per1KAudioInputSeconds]
	case ServedRealtime:
		return has[Per1KPromptTokens] && has[Per1KCompletionTokens] && has[Per1KAudioInputTokens] && has[Per1KAudioOutputTokens]
	case ServedWebTools:
		return has[PerWebSearch] || has[PerRequest]
	default:
		// values not listed above need no handling here
	}
	input := has[Per1KPromptTokens] || has[Per1KCacheCreationTokens] || has[Per1KCacheCreation1hTokens] || has[Per1KCacheReadTokens]
	return input && has[Per1KCompletionTokens]
}

// ProviderModelPreview describes a discovered provider model before it is
// persisted. Admins use this to choose which models should be synced.
type ProviderModelPreview struct {
	ModelPublicID           string       `json:"model_public_id"`
	ProviderOriginalModelID string       `json:"provider_original_model_id"`
	ModelDisplayName        string       `json:"model_display_name"`
	Category                string       `json:"category"`
	CategoryOrderNumber     int          `json:"category_order_number"`
	ModelOrderNumber        int          `json:"model_order_number"`
	Pricing                 Pricing      `json:"pricing"`
	TokenLimits             *TokenLimits `json:"token_limits,omitempty"`
	Family                  *string      `json:"family,omitempty"`
	SupportsImages          bool         `json:"supports_images"`
	SupportsEmbeddings      bool         `json:"supports_embeddings"`
	SupportsReasoning       bool         `json:"supports_reasoning"`
	SupportsInstruct        bool         `json:"supports_instruct"`
	SupportsAudio           bool         `json:"supports_audio"`
	SupportsVideo           bool         `json:"supports_video"`
	SupportsTools           bool         `json:"supports_tools"`
	SupportsBrowser         bool         `json:"supports_browser"`
	AlreadySynced           bool         `json:"already_synced"`
	Active                  bool         `json:"active"`
	ProviderModelPublicID   *string      `json:"provider_model_public_id,omitempty"`
}

// Validate checks if the ProviderModel has all required fields populated
func (pm *ProviderModel) Validate() error {
	if pm.ProviderID == 0 {
		return &ValidationError{Field: "provider_id", Message: "provider_id is required"}
	}
	if pm.ModelPublicID == "" {
		return &ValidationError{Field: "model_public_id", Message: "model_public_id is required"}
	}
	if pm.ModelDisplayName == "" {
		return &ValidationError{Field: "model_display_name", Message: "model_display_name is required"}
	}
	if pm.ProviderOriginalModelID == "" {
		return &ValidationError{Field: "provider_original_model_id", Message: "provider_original_model_id is required"}
	}
	return nil
}

// ValidationError represents a validation error
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// ProviderModelFilter defines optional conditions for querying provider models.
type ProviderModelFilter struct {
	IDs                     *[]uint
	PublicID                *string
	ProviderIDs             *[]uint
	ProviderID              *uint
	ModelCatalogID          *uint
	ModelPublicID           *string
	ModelPublicIDs          *[]string
	ProviderOriginalModelID *string
	Active                  *bool
	SupportsImages          *bool
	SearchText              *string
}

// The columns the old provider-model PATCH may still write. Pricing,
// pricing_source, active and the offering columns belong to the Models area.
const (
	ProviderModelColumnDisplayName         = "model_display_name"
	ProviderModelColumnCategory            = "category"
	ProviderModelColumnCategoryOrderNumber = "category_order_number"
	ProviderModelColumnModelOrderNumber    = "model_order_number"
	ProviderModelColumnTokenLimits         = "token_limits"
)

// ProviderModelEditableColumns lists every column UpdateEditableColumns accepts.
var ProviderModelEditableColumns = []string{
	ProviderModelColumnDisplayName,
	ProviderModelColumnCategory,
	ProviderModelColumnCategoryOrderNumber,
	ProviderModelColumnModelOrderNumber,
	ProviderModelColumnTokenLimits,
}

// ProviderModelRepository abstracts persistence for provider models.
type ProviderModelRepository interface {
	Create(ctx context.Context, model *ProviderModel) error
	Update(ctx context.Context, model *ProviderModel) error
	DeleteByID(ctx context.Context, id uint) error
	FindByID(ctx context.Context, id uint) (*ProviderModel, error)
	FindByPublicID(ctx context.Context, publicID string) (*ProviderModel, error)
	FindByFilter(ctx context.Context, filter ProviderModelFilter, p *query.Pagination) ([]*ProviderModel, error)
	Count(ctx context.Context, filter ProviderModelFilter) (int64, error)
	// ListModelPublicIDs returns every distinct model_public_id, whatever the
	// state of the row or its provider.
	ListModelPublicIDs(ctx context.Context) ([]string, error)
	BatchUpdateActive(ctx context.Context, filter ProviderModelFilter, active bool) (int64, error)
	BatchUpdateModelDisplayName(ctx context.Context, filter ProviderModelFilter, modelDisplayName string) (int64, error)
	// UpdateEditableColumns writes only the named columns of the row, taking
	// their values from model; every name must be one of
	// ProviderModelEditableColumns. Price and activation are never written
	// here, so a stale struct cannot undo a Models-area write.
	UpdateEditableColumns(ctx context.Context, model *ProviderModel, columns []string) error

	// The methods below write only the columns they name, so NULL and 0 are
	// written too.

	// SetRoutePositions sets route_position per offering id; nil writes NULL.
	SetRoutePositions(ctx context.Context, positions map[uint]*int) error
	// Pause sets paused_at and paused_reason (PausedReasonMissedSyncs or
	// PausedReasonAdmin).
	Pause(ctx context.Context, id uint, reason string, at time.Time) error
	// Resume clears paused_at and paused_reason.
	Resume(ctx context.Context, id uint) error
	// SetActive sets active alone, so a stale struct cannot write back a
	// price another writer committed meanwhile.
	SetActive(ctx context.Context, id uint, active bool) error
	// SetMissedSyncs sets missed_syncs per offering id.
	SetMissedSyncs(ctx context.Context, counts map[uint]int) error
	// SetMissListedAt records at, the listing time of a missed sync applied
	// to the offerings ids, as their last_miss_listed_at. It never moves the
	// time backwards.
	SetMissListedAt(ctx context.Context, ids []uint, at time.Time) error
	// SetUpstreamModelID sets provider_original_model_id alone: the upstream
	// id an offering forwards, which an administrator replaces when the
	// provider renames the model.
	SetUpstreamModelID(ctx context.Context, id uint, upstream string) error
	// SetModelKey sets model_public_id alone on the offerings ids, the key
	// a draft's offerings follow when it is renamed, so a stale struct
	// cannot write back token limits or anything else another writer
	// committed meanwhile. Every id must name a live row.
	SetModelKey(ctx context.Context, ids []uint, modelPublicID string) error
	// SetPricingMirror writes pricing and marks it manual, so native sync
	// leaves it alone.
	SetPricingMirror(ctx context.Context, id uint, p Pricing) error
	// LockByModelKey locks a model's offerings (SELECT ... FOR UPDATE) for the
	// rest of the caller's transaction. It fails outside a transaction.
	LockByModelKey(ctx context.Context, modelPublicID string) error
	// HasDeletedOffering reports a soft-deleted offering of the provider with
	// this model key; it still holds the (provider, key) unique slot.
	HasDeletedOffering(ctx context.Context, providerID uint, modelPublicID string) (bool, error)
}
