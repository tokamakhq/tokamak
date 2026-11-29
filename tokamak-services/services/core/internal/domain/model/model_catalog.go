package model

import (
	"context"
	"time"

	"tokamak/core/internal/domain/query"

	decimal "github.com/shopspring/decimal"
)

type SupportedParameters struct {
	Names   []string                    `json:"names"`   // e.g., ["include_reasoning","max_tokens",...]
	Default map[string]*decimal.Decimal `json:"default"` // temperature/top_p/frequency_penalty, null allowed
}

// Architecture metadata.
type Architecture struct {
	Modality         string   `json:"modality"` // "text+image->text"
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
	Tokenizer        string   `json:"tokenizer"`     // "GPT" / "SentencePiece" / etc.
	InstructType     *string  `json:"instruct_type"` // nullable
}

type ModelCatalogStatus string

const (
	ModelCatalogStatusInit    ModelCatalogStatus = "init"    // default status when creating entry
	ModelCatalogStatusFilled  ModelCatalogStatus = "filled"  // may update from Provider like OpenRouter
	ModelCatalogStatusUpdated ModelCatalogStatus = "updated" // manually updated by admin (cannot be auto-updated anymore
)

// Lifecycle is a model's publication state. Only a live model is
// served and listed. Request paths read ModelCatalog.Active, which
// SetLifecycle keeps equal to Lifecycle == LifecycleLive.
type Lifecycle string

const (
	LifecycleDraft   Lifecycle = "draft"
	LifecycleLive    Lifecycle = "live"
	LifecycleRetired Lifecycle = "retired"
)

// Valid reports whether l is one of the three lifecycle states.
func (l Lifecycle) Valid() bool {
	switch l {
	case LifecycleDraft, LifecycleLive, LifecycleRetired:
		return true
	}
	return false
}

// CanTransition reports whether a model may move from one lifecycle state to
// another: draft to live, live to retired, and retired back to live. Nothing
// returns to draft, because a model's public id is fixed once it leaves draft.
func CanTransition(from, to Lifecycle) bool {
	switch {
	case from == LifecycleDraft && to == LifecycleLive,
		from == LifecycleLive && to == LifecycleRetired,
		from == LifecycleRetired && to == LifecycleLive:
		return true
	}
	return false
}

type ModelCatalog struct {
	ID                  uint                `json:"id"`
	OrganizationID      uint                `json:"organization_id"` // owning org; enforced for tenant isolation
	PublicID            string              `json:"public_id"`
	ModelDisplayName    string              `json:"model_display_name,omitempty"`
	Description         *string             `json:"description,omitempty"`
	SupportedParameters SupportedParameters `json:"supported_parameters"`
	Architecture        Architecture        `json:"architecture"`
	Tags                []string            `json:"tags,omitempty"`
	Notes               *string             `json:"notes,omitempty"`
	ContextLength       *int                `json:"context_length,omitempty"`
	IsModerated         *bool               `json:"is_moderated,omitempty"`
	Active              *bool               `json:"active,omitempty"`
	Extras              map[string]any      `json:"extras,omitempty"`
	Status              ModelCatalogStatus  `json:"status"`
	Experimental        bool                `json:"experimental"`
	RequiresFeatureFlag *string             `json:"requires_feature_flag,omitempty"` // Feature flag key required to access this model
	// Capabilities (moved from provider_model)
	SupportsImages     bool   `json:"supports_images"`
	SupportsEmbeddings bool   `json:"supports_embeddings"`
	SupportsReasoning  bool   `json:"supports_reasoning"`
	SupportsInstruct   bool   `json:"supports_instruct"` // Model can use an instruct backup (shows backup dropdown in admin)
	SupportsAudio      bool   `json:"supports_audio"`
	SupportsVideo      bool   `json:"supports_video"`
	SupportsTools      bool   `json:"supports_tools"`
	SupportsBrowser    bool   `json:"supports_browser"` // Model supports browser/web browsing functionality
	Family             string `json:"family,omitempty"` // e.g., "gpt-4o", "llama-3.1"
	// Lifecycle is never written by Update; SetLifecycle changes it. Create
	// writes it when set (legacy sync creates live models), and otherwise
	// takes the column default, draft.
	Lifecycle    Lifecycle `json:"lifecycle"`
	LastSyncedAt *time.Time
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Listed reports whether inference and the /v1/models listing serve the
// model's offerings: the catalog row exists and is active (a NULL active
// flag counts as active). SetLifecycle writes active together with the
// lifecycle, active exactly when live, so a draft or retired model is never
// listed.
func (m *ModelCatalog) Listed() bool {
	return m != nil && (m.Active == nil || *m.Active)
}

type ModelCatalogFilter struct {
	IDs                 *[]uint
	PublicID            *string
	IsModerated         *bool
	Active              *bool
	Status              *ModelCatalogStatus
	LastSyncedAfter     *time.Time
	LastSyncedBefore    *time.Time
	Experimental        *bool
	RequiresFeatureFlag *string
	SupportsImages      *bool
	SupportsEmbeddings  *bool
	SupportsReasoning   *bool
	SupportsInstruct    *bool
	SupportsAudio       *bool
	SupportsVideo       *bool
	SupportsTools       *bool
	SupportsBrowser     *bool
	Family              *string
}

// The columns the old model-catalog PATCH may still write. Active and
// lifecycle belong to the Models area.
const (
	ModelCatalogColumnDisplayName         = "model_display_name"
	ModelCatalogColumnDescription         = "description"
	ModelCatalogColumnSupportedParameters = "supported_parameters"
	ModelCatalogColumnArchitecture        = "architecture"
	ModelCatalogColumnTags                = "tags"
	ModelCatalogColumnNotes               = "notes"
	ModelCatalogColumnContextLength       = "context_length"
	ModelCatalogColumnIsModerated         = "is_moderated"
	ModelCatalogColumnStatus              = "status"
	ModelCatalogColumnExtras              = "extras"
	ModelCatalogColumnExperimental        = "experimental"
	ModelCatalogColumnRequiresFeatureFlag = "requires_feature_flag"
	ModelCatalogColumnSupportsImages      = "supports_images"
	ModelCatalogColumnSupportsEmbeddings  = "supports_embeddings"
	ModelCatalogColumnSupportsReasoning   = "supports_reasoning"
	ModelCatalogColumnSupportsInstruct    = "supports_instruct"
	ModelCatalogColumnSupportsAudio       = "supports_audio"
	ModelCatalogColumnSupportsVideo       = "supports_video"
	ModelCatalogColumnSupportsTools       = "supports_tools"
	ModelCatalogColumnSupportsBrowser     = "supports_browser"
	ModelCatalogColumnFamily              = "family"
)

// ModelCatalogEditableColumns lists every column UpdateEditableColumns accepts.
var ModelCatalogEditableColumns = []string{
	ModelCatalogColumnDisplayName, ModelCatalogColumnDescription, ModelCatalogColumnSupportedParameters,
	ModelCatalogColumnArchitecture, ModelCatalogColumnTags, ModelCatalogColumnNotes, ModelCatalogColumnContextLength,
	ModelCatalogColumnIsModerated, ModelCatalogColumnStatus, ModelCatalogColumnExtras, ModelCatalogColumnExperimental,
	ModelCatalogColumnRequiresFeatureFlag, ModelCatalogColumnSupportsImages, ModelCatalogColumnSupportsEmbeddings,
	ModelCatalogColumnSupportsReasoning, ModelCatalogColumnSupportsInstruct, ModelCatalogColumnSupportsAudio,
	ModelCatalogColumnSupportsVideo, ModelCatalogColumnSupportsTools, ModelCatalogColumnSupportsBrowser,
	ModelCatalogColumnFamily,
}

type ModelCatalogRepository interface {
	Create(ctx context.Context, catalog *ModelCatalog) error
	// Update writes the catalog's fields but never active, lifecycle or
	// public_id, so a stale struct (legacy sync's refresh) cannot undo a
	// SetLifecycle or a SetPublicID.
	Update(ctx context.Context, catalog *ModelCatalog) error
	// SetPublicID writes the model's public id alone: a draft's rename,
	// under the model's row lock. It is the only writer of the column after
	// Create.
	SetPublicID(ctx context.Context, id uint, publicID string) error
	DeleteByID(ctx context.Context, id uint) error
	FindByID(ctx context.Context, id uint) (*ModelCatalog, error)
	FindByPublicID(ctx context.Context, publicID string) (*ModelCatalog, error)
	FindByFilter(ctx context.Context, filter ModelCatalogFilter, p *query.Pagination) ([]*ModelCatalog, error)
	Count(ctx context.Context, filter ModelCatalogFilter) (int64, error)
	BatchUpdateActive(ctx context.Context, filter ModelCatalogFilter, active bool) (int64, error)
	// UpdateEditableColumns writes only the named columns of the model, taking
	// their values from catalog; every name must be one of
	// ModelCatalogEditableColumns. Active and lifecycle are never written
	// here, so a stale struct cannot undo a SetLifecycle.
	UpdateEditableColumns(ctx context.Context, catalog *ModelCatalog, columns []string) error
	// Batch methods for optimization
	FindByIDs(ctx context.Context, ids []uint) ([]*ModelCatalog, error)
	FindByPublicIDs(ctx context.Context, publicIDs []string) ([]*ModelCatalog, error)
	// SetLifecycle writes lifecycle and active = (l == LifecycleLive) in one
	// statement. It does not check CanTransition; the caller does.
	SetLifecycle(ctx context.Context, id uint, l Lifecycle) error
	// LockForUpdate locks the model row (SELECT ... FOR UPDATE) for the rest
	// of the caller's transaction, so admin writes to one model and its
	// offerings run one at a time. It fails outside a transaction and
	// reports a missing model as not found.
	LockForUpdate(ctx context.Context, id uint) error
}
