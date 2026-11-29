package model

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"tokamak/core/internal/domain/query"
)

type ProviderKind string

const (
	ProviderJan         ProviderKind = "jan"
	ProviderOpenAI      ProviderKind = "openai"
	ProviderOpenRouter  ProviderKind = "openrouter"
	ProviderAnthropic   ProviderKind = "anthropic"
	ProviderGoogle      ProviderKind = "google"
	ProviderMistral     ProviderKind = "mistral"
	ProviderGroq        ProviderKind = "groq"
	ProviderCohere      ProviderKind = "cohere"
	ProviderOllama      ProviderKind = "ollama"
	ProviderReplicate   ProviderKind = "replicate"
	ProviderAzureOpenAI ProviderKind = "azure_openai"
	ProviderAWSBedrock  ProviderKind = "aws_bedrock"
	ProviderPerplexity  ProviderKind = "perplexity"
	ProviderTogetherAI  ProviderKind = "togetherai"
	ProviderHuggingFace ProviderKind = "huggingface"
	ProviderVercelAI    ProviderKind = "vercel_ai"
	ProviderDeepInfra   ProviderKind = "deepinfra"
	ProviderCustom      ProviderKind = "custom" // for any customer-provided API
	ProviderOCR         ProviderKind = "ocr"    // Document OCR providers (Docling-compatible)
	// ProviderJev is TypeSafe's Jev "System One" API (https://docs.typesafe.ai).
	// It is not a chat dialect: one POST /systemone evaluates a state against
	// typed questions and answers with probabilities. See jev.go.
	ProviderJev ProviderKind = "jev"
)

// ProviderCategory distinguishes between LLM and other provider types (e.g., image generation)
type ProviderCategory string

const (
	ProviderCategoryLLM       ProviderCategory = "llm"       // Default: Language model providers
	ProviderCategoryOCR       ProviderCategory = "ocr"       // Document OCR providers
	ProviderCategoryDocling   ProviderCategory = "docling"   // Legacy OCR category (Docling)
	ProviderCategoryEmbedding ProviderCategory = "embedding" // Embedding providers (TEI / OpenAI-compatible)
)

type Provider struct {
	ID              uint              `json:"id"`
	OrganizationID  uint              `json:"organization_id"` // owning org; enforced for tenant isolation
	PublicID        string            `json:"public_id"`
	DisplayName     string            `json:"display_name"`
	Kind            ProviderKind      `json:"kind"`
	Category        ProviderCategory  `json:"category"`               // "llm" or "ocr" (defaults to "llm")
	BaseURL         string            `json:"base_url"`               // e.g., https://api.openai.com/v1
	Endpoints       EndpointList      `json:"endpoints,omitempty"`    // Optional: multiple endpoints for round robin
	EncryptedAPIKey string            `json:"-"`                      // encrypted at rest, decrypted in memory when needed
	APIKeyHint      *string           `json:"api_key_hint,omitempty"` // last4 or source name, not the secret
	IsModerated     bool              `json:"is_moderated"`           // whether provider enforces moderation upstream
	Active          bool              `json:"active"`
	Metadata        map[string]string `json:"metadata,omitempty"` // supports: image_input, file_attachment, description, etc.
	LastSyncedAt    *time.Time        `json:"last_synced_at,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// Metadata keys for provider capabilities
const (
	MetadataKeyImageInput       = "image_input"            // JSON string with ImageInputCapability
	MetadataKeyFileAttachment   = "file_attachment"        // JSON string with FileAttachmentCapability
	MetadataKeyDescription      = "description"            // Human-readable description
	MetadataKeyEnvironment      = "environment"            // e.g., "production", "staging", "local"
	MetadataKeyAutoEnableModels = "auto_enable_new_models" // "true" to auto-enable new models
	MetadataKeyToolSupport      = "tool_support"           // "true" if provider supports tools/tool_choice
	MetadataKeyEmbeddingModel   = "model"                  // Embedding model id (e.g., "Qwen3-Embedding-8B")
	MetadataKeyEmbeddingDim     = "dimension"              // Embedding dimension (e.g., "1536"); used for Matryoshka truncation
	// ProviderTier classifies a provider's pricing tier as descriptive metadata;
	// routing ignores it.
	// Values: "budget" (e.g. Groq, DeepInfra), "standard" (e.g. OpenAI, Anthropic), "premium" (e.g. Azure).
	MetadataKeyProviderTier = "provider_tier"
)

// ProviderTier classifies a provider's pricing tier as descriptive metadata.
// Routing ignores it: candidate order comes from prices, never from a tier.
type ProviderTier string

const (
	ProviderTierBudget   ProviderTier = "budget"   // e.g. Groq, DeepInfra
	ProviderTierStandard ProviderTier = "standard" // e.g. OpenAI, Anthropic
	ProviderTierPremium  ProviderTier = "premium"  // e.g. Azure
)

// NormalizeProviderTier maps a raw metadata string to a known tier, defaulting to
// ProviderTierStandard for empty or unrecognized values.
func NormalizeProviderTier(raw string) ProviderTier {
	switch ProviderTier(strings.ToLower(strings.TrimSpace(raw))) {
	case ProviderTierBudget:
		return ProviderTierBudget
	case ProviderTierPremium:
		return ProviderTierPremium
	default:
		return ProviderTierStandard
	}
}

// ImageInputCapability describes how a provider supports image input
type ImageInputCapability struct {
	Supported bool   `json:"supported"`
	URL       bool   `json:"url"`    // Supports image URLs (https://)
	Base64    bool   `json:"base64"` // Supports base64-encoded images
	Schema    string `json:"schema"` // Description of the schema/format
}

// FileAttachmentCapability describes how a provider supports file attachments
type FileAttachmentCapability struct {
	Supported  bool   `json:"supported"`
	URL        bool   `json:"url"`         // Supports file URLs (https://)
	Base64     bool   `json:"base64"`      // Supports base64-encoded files
	FileUpload bool   `json:"file_upload"` // Supports file upload API (file_id references)
	Schema     string `json:"schema"`      // Description of the schema/format
}

// GetImageInputCapability parses and returns the image input capability from metadata
func (p *Provider) GetImageInputCapability() (*ImageInputCapability, error) {
	if p.Metadata == nil {
		return &ImageInputCapability{Supported: false}, nil
	}

	val, ok := p.Metadata[MetadataKeyImageInput]
	if !ok || val == "" {
		return &ImageInputCapability{Supported: false}, nil
	}

	// Handle simple boolean strings for backward compatibility
	if val == "true" || val == "1" {
		return &ImageInputCapability{Supported: true, URL: true, Base64: true}, nil
	}
	if val == "false" || val == "0" {
		return &ImageInputCapability{Supported: false}, nil
	}

	// Parse JSON structure
	var cap ImageInputCapability
	if err := json.Unmarshal([]byte(val), &cap); err != nil {
		// If parsing fails, treat as unsupported
		return &ImageInputCapability{Supported: false}, nil
	}

	return &cap, nil
}

// GetFileAttachmentCapability parses and returns the file attachment capability from metadata
func (p *Provider) GetFileAttachmentCapability() (*FileAttachmentCapability, error) {
	if p.Metadata == nil {
		return &FileAttachmentCapability{Supported: false}, nil
	}

	val, ok := p.Metadata[MetadataKeyFileAttachment]
	if !ok || val == "" {
		return &FileAttachmentCapability{Supported: false}, nil
	}

	// Handle simple boolean strings for backward compatibility
	if val == "true" || val == "1" {
		return &FileAttachmentCapability{Supported: true, URL: true, Base64: true, FileUpload: true}, nil
	}
	if val == "false" || val == "0" {
		return &FileAttachmentCapability{Supported: false}, nil
	}

	// Parse JSON structure
	var cap FileAttachmentCapability
	if err := json.Unmarshal([]byte(val), &cap); err != nil {
		// If parsing fails, treat as unsupported
		return &FileAttachmentCapability{Supported: false}, nil
	}

	return &cap, nil
}

// SupportsImageInput returns true if the provider supports image input
func (p *Provider) SupportsImageInput() bool {
	cap, _ := p.GetImageInputCapability()
	return cap != nil && cap.Supported
}

// SupportsFileAttachment returns true if the provider supports file attachments
func (p *Provider) SupportsFileAttachment() bool {
	cap, _ := p.GetFileAttachmentCapability()
	return cap != nil && cap.Supported
}

// GetDescription returns the provider description from metadata
func (p *Provider) GetDescription() string {
	if p.Metadata == nil {
		return ""
	}
	return p.Metadata[MetadataKeyDescription]
}

// GetEnvironment returns the environment from metadata (e.g., "production", "staging")
func (p *Provider) GetEnvironment() string {
	if p.Metadata == nil {
		return ""
	}
	return p.Metadata[MetadataKeyEnvironment]
}

// GetProviderTier returns the provider's pricing tier from metadata, defaulting
// to ProviderTierStandard when unset or unrecognized.
func (p *Provider) GetProviderTier() ProviderTier {
	if p == nil || p.Metadata == nil {
		return ProviderTierStandard
	}
	return NormalizeProviderTier(p.Metadata[MetadataKeyProviderTier])
}

// SupportsTools returns true if provider metadata indicates tool support.
func (p *Provider) SupportsTools() bool {
	if p == nil || p.Metadata == nil {
		return false
	}
	val := strings.TrimSpace(strings.ToLower(p.Metadata[MetadataKeyToolSupport]))
	switch val {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// GetEndpoints returns configured endpoints with backward-compat fallback to BaseURL.
// Always returns a non-empty list if BaseURL is set.
func (p *Provider) GetEndpoints() EndpointList {
	if len(p.Endpoints) > 0 {
		return p.Endpoints
	}
	if p.BaseURL != "" {
		return EndpointList{{URL: p.BaseURL, Weight: 1, Healthy: true}}
	}
	return nil
}

// SetEndpoints updates endpoints and keeps BaseURL in sync (first endpoint).
func (p *Provider) SetEndpoints(endpoints EndpointList) {
	p.Endpoints = endpoints
	if len(endpoints) > 0 {
		p.BaseURL = endpoints[0].URL
	}
}

// HasMultipleEndpoints reports whether provider has more than one configured endpoint.
func (p *Provider) HasMultipleEndpoints() bool {
	return len(p.Endpoints) > 1
}

// ProviderFilter defines optional conditions for querying providers.
type ProviderFilter struct {
	IDs              *[]uint
	PublicID         *string
	Kind             *ProviderKind
	Category         *ProviderCategory // NEW: filter by category ("llm" or "image")
	Active           *bool
	IsModerated      *bool
	LastSyncedAfter  *time.Time
	LastSyncedBefore *time.Time
	SearchText       *string
}

type AccessibleModels struct {
	Providers      []*Provider      `json:"providers"`
	ProviderModels []*ProviderModel `json:"provider_models"`
	// Catalogs are the listable catalog rows of ProviderModels, keyed by
	// ProviderModel.ModelCatalogID. A row without a catalog has no entry.
	Catalogs map[uint]*ModelCatalog `json:"-"`
}

// ProviderRepository abstracts persistence for provider aggregate roots.
type ProviderRepository interface {
	Create(ctx context.Context, provider *Provider) error
	Update(ctx context.Context, provider *Provider) error
	DeleteByID(ctx context.Context, id uint) error
	FindByID(ctx context.Context, id uint) (*Provider, error)
	FindByPublicID(ctx context.Context, publicID string) (*Provider, error)
	FindByFilter(ctx context.Context, filter ProviderFilter, p *query.Pagination) ([]*Provider, error)
	Count(ctx context.Context, filter ProviderFilter) (int64, error)
	FindByIDs(ctx context.Context, ids []uint) ([]*Provider, error)
	// ActiveForShare reads whether each provider is active and locks the
	// rows (SELECT ... FOR SHARE, in id order) for the rest of the caller's
	// transaction, so a concurrent provider update waits for it. A deleted
	// provider is absent. It fails outside a transaction.
	ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error)
}
