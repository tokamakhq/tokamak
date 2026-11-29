// Package orgcredential is "bring your own key" (BYOK): an organization's own
// provider credentials, the alias-template mapping from Tokamak model ids to
// the ids that credential's upstream expects, the internal prices the owner
// manages, and the per-request route that serves a model through that key.
//
// The money rule the package exists to keep: a request an organization's own
// key served is METERED (at the internal price, which analytics, Insights and
// budgets read) but NOT CHARGED — the upstream bills the organization directly.
// A request that fell back to Tokamak capacity after the org key failed is an
// ordinary platform request and is charged at list price.
//
// Secrets are request-scoped plaintext only on the way to one upstream call;
// at rest they are ciphertext under the Claude Pool cipher with an AAD that
// binds them to their organization and row, and no read path returns them.
package orgcredential

import (
	"context"
	"errors"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

// Provider kinds a key can be added for.
const (
	KindAnthropic = "anthropic"
	KindOpenAI    = "openai"
	KindGoogle    = "google"
)

// Credential statuses. invalid is set by the request path (a 401, an
// undecryptable secret) and cleared by a rotation; disabled is an admin's.
const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
	StatusInvalid  = "invalid"
)

// Model access, as discovery or the request path last saw it.
const (
	AccessVerified = "verified"
	AccessDenied   = "denied"
	AccessUnlisted = "unlisted"
	AccessUnknown  = "unknown"
)

// Routing precedence per organization.
const (
	// PrecedenceOrgFirst serves through the org key and falls back to Tokamak
	// capacity once, at list price, when the key cannot serve.
	PrecedenceOrgFirst = "org_first"
	// PrecedenceOrgOnly never falls back: a key that cannot serve is a 503.
	PrecedenceOrgOnly = "org_only"
	// PrecedencePlatformFirst serves through Tokamak and uses the org key only
	// for a model Tokamak has no route for.
	PrecedencePlatformFirst = "platform_first"
)

// Event kinds on a credential's feed.
const (
	EventCreated       = "created"
	EventTested        = "tested"
	EventRotated       = "rotated"
	EventEnabled       = "enabled"
	EventDisabled      = "disabled"
	EventAutoDisabled  = "auto_disabled"
	EventModelsUpdated = "models_updated"
	EventModelDenied   = "model_denied"
	EventUpdated       = "updated"
	EventDeleted       = "deleted"
)

// Dialect is the wire shape a request arrives in; a kind serves only the
// dialects its official API speaks.
type Dialect string

const (
	DialectMessages    Dialect = "messages"
	DialectCountTokens Dialect = "count_tokens"
	DialectChat        Dialect = "chat"
	DialectResponses   Dialect = "responses"
)

// Errors the handlers map onto HTTP answers.
var (
	ErrFeatureDisabled        = errors.New("orgcredential: bring your own key is not enabled for this organization")
	ErrNotFound               = errors.New("orgcredential: credential not found")
	ErrEncryptionUnconfigured = errors.New("orgcredential: no encryption key is configured for provider credentials")
	ErrKindNotAllowed         = errors.New("orgcredential: this provider kind is not enabled for the organization")
	ErrInvalidInput           = errors.New("orgcredential: invalid input")
	ErrKeyRejected            = errors.New("orgcredential: the provider rejected the key")
	// ErrNoServableKey: the organization's keys map the model but none can
	// serve it now, and its settings forbid serving it on Tokamak instead.
	ErrNoServableKey = errors.New("orgcredential: no organization key can serve this model and fallback is not allowed")
)

// InputError is a validation failure with a message safe to show the caller.
type InputError struct{ Message string }

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return ErrInvalidInput }

func invalid(msg string) error { return &InputError{Message: msg} }

// Credential is one organization key. Ciphertext never leaves this package and
// the repository; the API projection carries SecretHint only.
type Credential struct {
	ID                 int64
	PublicID           string
	OrganizationID     uint
	Kind               string
	Alias              string
	Ciphertext         string
	KeyID              string
	SecretHint         string
	AccountFingerprint string
	AccountLabel       *string
	Status             string
	InvalidReason      *string
	LastErrorCode      *string
	LastErrorAt        *time.Time
	LastUsedAt         *time.Time
	Pinned             bool
	SortOrder          int
	TemplateVersion    *string
	CreatedBy          *uint
	UpdatedBy          *uint
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// Model is one alias-template mapping on a credential.
type Model struct {
	ID              int64
	CredentialID    int64
	OrganizationID  uint
	ModelPublicID   string
	UpstreamModelID string
	Enabled         bool
	Access          string
	AccessDetail    *string
	VerifiedAt      *time.Time
}

// Event is one entry on a credential's feed.
type Event struct {
	CredentialID   int64
	OrganizationID uint
	Kind           string
	Detail         string
	ActorUserID    *uint
	CreatedAt      time.Time
}

// Settings is the organization's BYOK configuration. The zero row (no
// settings saved) is DefaultSettings.
type Settings struct {
	OrganizationID uint
	Precedence     string
	FeeBPS         int
	AllowFallback  bool
	AllowedKinds   []string
	UpdatedBy      *uint
	UpdatedAt      time.Time
}

// DefaultSettings is what an organization without a settings row gets.
func DefaultSettings(orgID uint) Settings {
	return Settings{
		OrganizationID: orgID,
		Precedence:     PrecedenceOrgFirst,
		AllowFallback:  true,
		AllowedKinds:   []string{KindAnthropic, KindOpenAI},
	}
}

// KindAllowed reports whether keys of kind may be added and used.
func (s Settings) KindAllowed(kind string) bool {
	for _, k := range s.AllowedKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// ForbidsFallback reports whether the settings alone make the organization's
// keys the only way to serve the models they map: "Your key only", or the
// platform's fallback switch off. A pinned key does the same for its kind.
func (s Settings) ForbidsFallback() bool {
	return !s.AllowFallback || s.Precedence == PrecedenceOrgOnly
}

// BudgetSplitLine is one budget's current window, split by who served it.
type BudgetSplitLine struct {
	PolicyID       int64
	WindowStart    time.Time
	WindowEnd      time.Time
	UsedCostUSD    string
	OrgKeyCostUSD  string
	TokamakCostUSD string
}

// PriceOverride is the owner's internal price for one catalog model.
type PriceOverride struct {
	OrganizationID uint
	ModelPublicID  string
	Source         string // discount | custom
	DiscountBPS    *int
	Lines          domainmodel.Pricing
	Version        string
	EffectiveFrom  time.Time
	CreatedBy      *uint
}

// Price sources as the API names them; "list" is the absence of an override.
const (
	PriceSourceList     = "list"
	PriceSourceDiscount = "discount"
	PriceSourceCustom   = "custom"
)

// ListPrice is the platform's list price for a catalog model and its limits.
type ListPrice struct {
	ModelPublicID string
	Pricing       domainmodel.Pricing
	TokenLimits   *domainmodel.TokenLimits
}

// RouteCandidate is one key that could serve a model, with its mapping.
type RouteCandidate struct {
	Credential Credential
	Model      Model
}

// MemberUsageRow is one member's metered traffic in a window.
type MemberUsageRow struct {
	UserID         string
	Requests       int64
	ViaKeyRequests int64
	UsageCostUSD   string
	// Agent marks an organization's agent rather than a person;
	// AgentName is then its name (agents have no email).
	Agent     bool
	AgentName string
}

// UsageRow is one aggregate the usage split reads from token_usage.
type UsageRow struct {
	Source       string // tokamak | org_key | org_key_fallback
	CredentialID *int64
	Model        string
	Day          time.Time
	Requests     int64
	UsageCostUSD string
	ListCostUSD  string
	ChargedUSD   string
}

// OrgSummary is one organization's line in the platform console.
type OrgSummary struct {
	OrganizationID   uint
	Name             string
	BYOKEnabled      bool
	Keys             int
	InvalidKeys      int
	Requests7d       int64
	InternalValueUSD string
	FeeBPS           int
	FallbackUSD      string
}

// Repository persists the package on PostgreSQL (infra/database/repository/
// orgcredentialrepo).
type Repository interface {
	ListCredentials(ctx context.Context, orgID uint) ([]Credential, error)
	GetCredential(ctx context.Context, orgID uint, publicID string) (*Credential, error)
	CreateCredential(ctx context.Context, c *Credential, models []Model) error
	UpdateCredential(ctx context.Context, c *Credential) error
	SoftDeleteCredential(ctx context.Context, orgID uint, id int64) error
	// ListForRekey is up to limit stored keys sealed under a key id other than
	// current but one this server can still open.
	ListForRekey(ctx context.Context, current string, decryptable []string, limit int) ([]Credential, error)
	// UpdateCiphertext re-seals a key's secret.
	UpdateCiphertext(ctx context.Context, id int64, ciphertext, keyID string) error
	// ActiveCredentialsAfter is up to limit active keys, across organizations,
	// with an id above afterID, by id.
	ActiveCredentialsAfter(ctx context.Context, afterID int64, limit int) ([]Credential, error)
	// PlatformRoutable is the subset of ids an active Tokamak provider serves.
	PlatformRoutable(ctx context.Context, ids []string) (map[string]bool, error)
	// StrictOrganizations lists the organizations with BYOK on and a stored
	// key that must not fall back: precedence org_only, the platform's
	// fallback switch off, or a pinned key.
	StrictOrganizations(ctx context.Context) ([]uint, error)
	// BudgetSplit is, for each of the organization's shared organization and
	// team budgets, its current window and how much of its used cost the
	// organization's own keys served.
	BudgetSplit(ctx context.Context, orgID uint) ([]BudgetSplitLine, error)
	// CountCredentials counts the organization's stored (non-deleted) keys, whatever their status.
	CountCredentials(ctx context.Context, orgID uint) (int64, error)

	ListModels(ctx context.Context, credentialIDs []int64) ([]Model, error)
	ReplaceModels(ctx context.Context, credentialID int64, orgID uint, models []Model) error
	SetModelAccess(ctx context.Context, credentialID int64, modelPublicID, access, detail string) error
	// RouteCandidates is every stored key's enabled mapping for the model, whatever
	// the key's status, in routing order (sort_order, then id).
	RouteCandidates(ctx context.Context, orgID uint, modelPublicID string) ([]RouteCandidate, error)
	OrgModels(ctx context.Context, orgID uint) ([]RouteCandidate, error)

	MarkInvalid(ctx context.Context, credentialID int64, code, reason string) (bool, error)
	RecordError(ctx context.Context, credentialID int64, code string) error
	TouchUsed(ctx context.Context, credentialID int64, at time.Time) error

	AppendEvent(ctx context.Context, e Event) error
	ListEvents(ctx context.Context, credentialID int64, limit int) ([]Event, error)

	GetSettings(ctx context.Context, orgID uint) (Settings, error)
	UpsertSettings(ctx context.Context, s Settings) error

	CurrentPrices(ctx context.Context, orgID uint) ([]PriceOverride, error)
	CurrentPrice(ctx context.Context, orgID uint, modelPublicID string) (*PriceOverride, error)
	SetPrice(ctx context.Context, p PriceOverride) error
	ClearPrice(ctx context.Context, orgID uint, modelPublicID string) error

	ListPrices(ctx context.Context, modelPublicIDs []string) (map[string]ListPrice, error)
	CatalogIDs(ctx context.Context, ids []string) (map[string]bool, error)

	CredentialRequests(ctx context.Context, orgID uint, since time.Time) (map[int64]int64, error)
	ModelRequests(ctx context.Context, orgID uint, credentialID int64, since time.Time) (map[string]int64, error)
	UsageRows(ctx context.Context, orgID uint, since, until time.Time) ([]UsageRow, error)
	// MemberUsage is the organization's top members by metered cost in the
	// window, with how many of their requests its own keys served.
	MemberUsage(ctx context.Context, orgID uint, since, until time.Time, limit int) ([]MemberUsageRow, error)
	ModelCost(ctx context.Context, orgID uint, modelPublicID string, since time.Time) (requests int64, listUSD, internalUSD string, err error)

	UserEmails(ctx context.Context, ids []uint) (map[uint]string, error)
	OrgSummaries(ctx context.Context, since time.Time) ([]OrgSummary, error)
}

// Cipher is the at-rest cipher (infra/claudepool.Cipher satisfies it).
type Cipher interface {
	Encrypt(plaintext, aad string) (ciphertext, keyID string, err error)
	Decrypt(keyID, ciphertext, aad string) (string, error)
}

// FeatureChecker answers whether an organization has a feature on
// (organization.Service satisfies it).
type FeatureChecker interface {
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
}
