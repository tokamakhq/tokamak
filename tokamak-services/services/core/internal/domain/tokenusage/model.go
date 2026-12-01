package tokenusage

import (
	"time"

	"github.com/lib/pq"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
)

// TokenUsage represents a single token usage record
type TokenUsage struct {
	RunID *string `gorm:"column:run_id;type:uuid"`

	CostBasis       string  `gorm:"column:cost_basis;default:unknown"`
	PricingVersion  *string `gorm:"column:pricing_version"`
	RoutingDecision *string `gorm:"column:routing_decision;type:jsonb"`

	ID int64 `gorm:"primaryKey;autoIncrement"`
	// Inserted is a committed write receipt, never a persisted business field.
	Inserted bool `gorm:"-" json:"-"`

	// SettledAt marks a row that carries a SETTLED customer charge (AT-30).
	//
	// It is set only by the AT-17 settle transaction, and once set the database
	// refuses to change or delete the row: the resolution and its envelope record the
	// same charge, and reconciliation runs forward from a watermark — so a later
	// rewrite of the customer-facing copy would never be re-examined by anything.
	SettledAt *time.Time `gorm:"column:settled_at"`

	UserID         string  `gorm:"column:user_id;not null;index"`
	ProjectID      *string `gorm:"column:project_id;index"`
	OrganizationID *int64  `gorm:"column:organization_id;index"`
	// TeamID is the container the CREDENTIAL acts in, resolved at admission
	// from the signed tokamak.principal.team_id claim. NULL means the request
	// had no team context — a personal key with no default team, or a session
	// caller. It is never reconstructed by joining team_members: a user in two
	// teams has no determinate team for a past request.
	TeamID           *int64          `gorm:"column:team_id;index"`
	Model            string          `gorm:"column:model;not null;index"`
	Provider         string          `gorm:"column:provider;not null;index"`
	PromptTokens     int             `gorm:"column:prompt_tokens;not null;default:0"`
	CompletionTokens int             `gorm:"column:completion_tokens;not null;default:0"`
	TotalTokens      int             `gorm:"column:total_tokens;not null;default:0"`
	EstimatedCostUSD decimal.Decimal `gorm:"column:estimated_cost_usd;type:decimal(24,12)"`
	// ProviderCostUSD is the cost to serve: what the provider charged for this
	// request, from the provider model's catalog price lines at record time.
	// NULL when the model had no price line — "unpriced", which is
	// not "free". EstimatedCostUSD stays the price charged.
	ProviderCostUSD *decimal.Decimal `gorm:"column:provider_cost_usd;type:decimal(24,12)"`
	// ExecutionID is the A0 EX-1 canonical generation id: server-minted, one per
	// attempt, never caller-suppliable (EX-2), and the join key between this row
	// and the money half (EX-3). NULL on rows recorded before billing PR C0 and
	// on OTLP rows, which key on RequestID instead (EX-4).
	ExecutionID         *string `gorm:"column:execution_id;type:uuid"`
	RequestID           *string `gorm:"column:request_id"`
	Stream              bool    `gorm:"column:stream;default:false"`
	UserAgent           *string `gorm:"column:user_agent"`
	ClientName          *string `gorm:"column:client_name"`
	Source              string  `gorm:"column:source;size:20;default:proxy"`
	CacheReadTokens     int     `gorm:"column:cache_read_tokens;default:0"`
	CacheCreationTokens int     `gorm:"column:cache_creation_tokens;default:0"`
	// CacheCreation1hTokens is the part of CacheCreationTokens written with a
	// one-hour TTL. A SUBSET: the 5m part is
	// CacheCreationTokens minus this, and TotalTokens does not count it again.
	// Zero on rows written before the split, which were all metered as 5m.
	CacheCreation1hTokens        int     `gorm:"column:cache_creation_1h_tokens;default:0"`
	UsageLimitReservationGroupID *string `gorm:"column:usage_limit_reservation_group_id;type:uuid"`
	// RoutingTarget is the upstream/provider model id actually executed for this
	// request. It differs from Model (the requested/public model id) whenever
	// routing resolved a different provider model or a fallback was triggered
	// (e.g. Anthropic -> MiniMax). Empty when no routing was attributed.
	RoutingTarget string `gorm:"column:routing_target;size:255"`
	// Request-grade analytics dimensions. All nullable:
	// history predating the migration, and paths that cannot capture a value,
	// read NULL rather than a fake zero. APIKeyID is the auth-side
	// api_keys.id; on the gateway-fronted path it stays nil until the
	// delegation claim from billing A2a is consumed (analytics A5).
	APIKeyID *string `gorm:"column:api_key_id;type:uuid"`
	// AgentType / AgentID / AgentRevision are the key's manual agent
	// classification as admitted for this request:
	// claude_code | codex | opencode | custom, the stable grouping identity
	// (the type name, or custom:<16 hex>), and the assignment revision the
	// request observed. NULL on history, on unassigned keys and on session
	// traffic; never back-filled from the key's current assignment.
	AgentType          *string `gorm:"column:agent_type;size:16"`
	AgentID            *string `gorm:"column:agent_id;size:32"`
	AgentRevision      *int    `gorm:"column:agent_revision"`
	DurationMS         *int    `gorm:"column:duration_ms"`
	TimeToFirstTokenMS *int    `gorm:"column:time_to_first_token_ms"`
	// Status is what the client received; UpstreamStatus is what the provider
	// returned when the two differ (fallback responses mask upstream errors).
	Status         *int16  `gorm:"column:status"`
	UpstreamStatus *int16  `gorm:"column:upstream_status"`
	ErrorClass     *string `gorm:"column:error_class;size:64"`
	// UsageReported separates missing provider accounting from measured zeroes.
	// Nil leaves presence unspecified for producers that do not supply the flag.
	UsageReported *bool   `gorm:"column:usage_reported"`
	FinishReason  *string `gorm:"column:finish_reason;size:32"`
	// WorkloadClass is the caller-declared class of work this request was
	// (X-Tokamak-Workload-Class): lower-case, at most 64 characters,
	// open vocabulary until the Big-T taxonomy publishes its tiers. NULL when
	// the request carried none.
	WorkloadClass *string `gorm:"column:workload_class;size:64"`
	// LaunchID, ClientSessionID and UpstreamRequestID are what the CLIENT
	// attached to the request: the id `tokamak launch` minted for
	// its process (X-Tokamak-Launch-Id, shared with the OTLP exports), the
	// session id the agent put in its body or headers, and the request id the
	// client saw on the response. Insights joins client telemetry to this row by
	// them. Labels only — never authorization, pricing or quota inputs.
	LaunchID          *string `gorm:"column:launch_id;size:64"`
	ClientSessionID   *string `gorm:"column:client_session_id;size:64"`
	UpstreamRequestID *string `gorm:"column:upstream_request_id;size:128"`
	// Tags are the caller's X-Tokamak-Tag labels: lower-case, sorted,
	// at most 16 of at most 64 characters each. NULL when the request carried
	// none. Labels only — never authorization, pricing or quota inputs.
	Tags pq.StringArray `gorm:"column:tags;type:text[]"`
	// CredentialSource is which secret served the request: "provider_key" or
	// "pool" (domain/credentialsource). PoolCredentialID is the Claude Pool
	// credential when the source is the pool. Both nullable:
	// history reads NULL, and there is no FK so rows outlive a revoked credential
	// just as api_key_id outlives key deletion.
	CredentialSource *string `gorm:"column:credential_source;size:16"`
	PoolCredentialID *int64  `gorm:"column:pool_credential_id"`
	// OrgCredentialID is the organization's own key that served the row
	// (credential_source "org_key"). ListCostUSD is Tokamak's
	// list value of such a request: estimated_cost_usd then holds the org's
	// internal price, and nothing was charged.
	OrgCredentialID *int64           `gorm:"column:org_credential_id"`
	ListCostUSD     *decimal.Decimal `gorm:"column:list_cost_usd;type:decimal(24,12)"`
	CreatedAt       time.Time        `gorm:"column:created_at;autoCreateTime"`
}

// TableName returns the table name for TokenUsage
func (TokenUsage) TableName() string {
	return "token_usage"
}

// TokenUsageDaily represents aggregated daily token usage
type TokenUsageDaily struct {
	ID     int64     `gorm:"primaryKey;autoIncrement"`
	Date   time.Time `gorm:"column:date;not null;index"`
	UserID string    `gorm:"column:user_id;not null;index"`
	// OrganizationID is the owning org dimension of the rollup row; 0 means
	// the raw rows were never attributed (pre-backfill history only).
	OrganizationID int64 `gorm:"column:organization_id;not null;default:0"`
	// APIKeyID is the credential dimension of the rollup row; the all-zeros
	// UUID means unattributed (session traffic, pre-A5 history).
	APIKeyID              string          `gorm:"column:api_key_id;not null;default:'00000000-0000-0000-0000-000000000000'"`
	ProjectID             *string         `gorm:"column:project_id"`
	Model                 string          `gorm:"column:model;not null"`
	Provider              string          `gorm:"column:provider;not null"`
	TotalPromptTokens     int64           `gorm:"column:total_prompt_tokens;not null;default:0"`
	TotalCompletionTokens int64           `gorm:"column:total_completion_tokens;not null;default:0"`
	TotalTokens           int64           `gorm:"column:total_tokens;not null;default:0"`
	RequestCount          int             `gorm:"column:request_count;not null;default:0"`
	EstimatedCostUSD      decimal.Decimal `gorm:"column:estimated_cost_usd;type:decimal(24,12)"`
	CreatedAt             time.Time       `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt             time.Time       `gorm:"column:updated_at;autoUpdateTime"`
}

// TableName returns the table name for TokenUsageDaily
func (TokenUsageDaily) TableName() string {
	return "token_usage_daily"
}

// UsageSummary represents aggregated usage statistics
type UsageSummary struct {
	Model                 string          `json:"model"`
	Provider              string          `json:"provider"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	CacheReadTokens       int64           `json:"cache_read_tokens"`
	CacheCreationTokens   int64           `json:"cache_creation_tokens"`
	// CacheSavingsUSD is the estimated USD saved by cache reads versus paying the
	// full prompt rate, i.e. cache_read_tokens × (prompt_rate − cache_read_rate).
	// Populated for model-grained summaries (per-model and totals) and only when
	// the model has an explicit cache-read rate configured; otherwise zero.
	// No omitempty: decimal.Decimal is a struct, so encoding/json never treats it
	// as empty — the tag would be a silent no-op and is omitted for honesty.
	CacheSavingsUSD decimal.Decimal `json:"cache_savings_usd"`
}

// OrgUsageSummary aggregates platform usage for one organization.
//
// The bucket with OrganizationID 0 groups rows that carry no organization at
// all. Those are not history: the schema backfilled every NULL of its
// day, so anything in this bucket was written afterwards, by a principal that
// resolves to no single organization — a grandfathered API key that predates
// mandatory organization binding, or a user in several organizations with no
// active one. In a development environment that bucket grew large and surfaced as an
// id of 0 with an empty name, which reads like a rendering bug rather than
// what it is. It is labelled and flagged instead, so a dashboard can show it
// honestly and an operator can go bind the keys that produce it.
type OrgUsageSummary struct {
	OrganizationID   int64  `json:"organization_id"`
	OrganizationName string `json:"organization_name"`
	// Unattributed is true for the OrganizationID 0 bucket, so clients do not
	// have to know that zero is the sentinel.
	Unattributed          bool            `json:"unattributed"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	ActiveUsers           int64           `json:"active_users"`
}

// DailyAggregate represents daily aggregated usage
type DailyAggregate struct {
	Date                  time.Time       `json:"date"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
}

// UserUsage represents usage for a specific user
type UserUsage struct {
	UserID                string          `json:"user_id"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
}

// UsageFilter represents filter options for querying usage
type UsageFilter struct {
	UserID    string
	ProjectID string
	Model     string
	Provider  string
	StartDate time.Time
	EndDate   time.Time
}

// UserUsageDetail represents detailed usage for a specific user (admin view)
type UserUsageDetail struct {
	UserID                string          `json:"user_id"`
	Email                 string          `json:"email,omitempty"`
	Username              string          `json:"username,omitempty"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
	ByModel               []UsageSummary  `json:"by_model,omitempty" gorm:"-"`
	ByProvider            []UsageSummary  `json:"by_provider,omitempty" gorm:"-"`

	// Name is the principal's display name: a person's name, or an agent's
	// name when PrincipalKind is "agent" (agents have no email). Filled by
	// the scoped member listing only.
	Name          string `json:"name,omitempty"`
	PrincipalKind string `json:"principal_kind,omitempty"`
}

// ActivityBucket represents a 5-minute bucket of usage activity
type ActivityBucket struct {
	BucketTime            time.Time `json:"bucket_time"`
	TotalPromptTokens     int64     `json:"total_prompt_tokens"`
	TotalCompletionTokens int64     `json:"total_completion_tokens"`
	TotalTokens           int64     `json:"total_tokens"`
	RequestCount          int64     `json:"request_count"`
}

// TokenUsage5Min represents aggregated 5-minute token usage
type TokenUsage5Min struct {
	ID         int64     `gorm:"primaryKey;autoIncrement"`
	BucketTime time.Time `gorm:"column:bucket_time;not null;index"`
	UserID     string    `gorm:"column:user_id;not null;index"`
	// OrganizationID is the owning org dimension of the rollup row; 0 means
	// the raw rows were never attributed (pre-backfill history only).
	OrganizationID int64 `gorm:"column:organization_id;not null;default:0"`
	// APIKeyID is the credential dimension of the rollup row; the all-zeros
	// UUID means unattributed (session traffic, pre-A5 history).
	APIKeyID              string          `gorm:"column:api_key_id;not null;default:'00000000-0000-0000-0000-000000000000'"`
	ProjectID             string          `gorm:"column:project_id;not null;default:''"`
	Model                 string          `gorm:"column:model;not null"`
	Provider              string          `gorm:"column:provider;not null"`
	TotalPromptTokens     int64           `gorm:"column:total_prompt_tokens;not null;default:0"`
	TotalCompletionTokens int64           `gorm:"column:total_completion_tokens;not null;default:0"`
	TotalTokens           int64           `gorm:"column:total_tokens;not null;default:0"`
	RequestCount          int             `gorm:"column:request_count;not null;default:0"`
	EstimatedCostUSD      decimal.Decimal `gorm:"column:estimated_cost_usd;type:decimal(24,12)"`
	CreatedAt             time.Time       `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt             time.Time       `gorm:"column:updated_at;autoUpdateTime"`
}

// TableName returns the table name for TokenUsage5Min
func (TokenUsage5Min) TableName() string {
	return "token_usage_5min"
}

// ModelPrice is the per-token rate pair for one model, including
// cache-creation and cache-read pricing when the provider charges separately.
// All values are USD per single token (multiply by 1e6 for $/M).
//
// For Anthropic prompt-caching: cache-creation is billed at 1.25× the prompt rate,
// cache-read at 0.10× the prompt rate. We store these explicitly per model so a
// non-Anthropic provider with a different cache pricing model (or no cache at all)
// can opt out by leaving the cache fields zero.
type ModelPrice struct {
	PromptPrice        decimal.Decimal
	CompletionPrice    decimal.Decimal
	CacheCreationPrice decimal.Decimal
	CacheReadPrice     decimal.Decimal
	// CacheCreation1hPrice is the one-hour cache-write rate, nil when the catalog
	// carries no per_1k_cache_creation_1h_tokens line; 1h writes are then priced
	// at CacheCreationPrice. A pointer with omitempty so a price without the line
	// marshals exactly as it did before the field existed, which keeps the
	// estimate-v1 pricing_version hash of every existing model unchanged.
	CacheCreation1hPrice *decimal.Decimal `json:",omitempty"`
}

// CacheCreationSplit divides a cache-write total into its five-minute and
// one-hour parts. oneHour is a subset of total, so it is clamped to [0, total]:
// the parts always sum to the total and neither is negative, whatever a caller
// passes.
func CacheCreationSplit(total, oneHour int) (fiveMin, oneHourPart int) {
	if total <= 0 {
		return 0, 0
	}
	if oneHour < 0 {
		oneHour = 0
	}
	if oneHour > total {
		oneHour = total
	}
	return total - oneHour, oneHour
}

// Granularity represents the time granularity for aggregated queries
type Granularity string

const (
	GranularityMinutes Granularity = "minutes"
	GranularityHours   Granularity = "hours"
	GranularityDays    Granularity = "days"
)

// ParseGranularity converts a string to a Granularity value, defaulting to days
func ParseGranularity(s string) Granularity {
	switch s {
	case "minutes":
		return GranularityMinutes
	case "hours":
		return GranularityHours
	default:
		return GranularityDays
	}
}

// UsageStatistics represents min/mean/max statistics for usage
type UsageStatistics struct {
	Period            Period      `json:"period"`
	TotalDays         int         `json:"total_days"`
	TotalPeriods      int         `json:"total_periods"`
	Granularity       Granularity `json:"granularity"`
	TokensPerDay      StatRow     `json:"tokens_per_day"`
	RequestsPerDay    StatRow     `json:"requests_per_day"`
	ActiveUsersPerDay StatRow     `json:"active_users_per_day"`
}

// StatRow represents min/mean/max values
type StatRow struct {
	Min  int64   `json:"min"`
	Mean float64 `json:"mean"`
	Max  int64   `json:"max"`
}

// PlatformDailyTrend represents daily trend data for platform-wide charts
type PlatformDailyTrend struct {
	Date                  time.Time       `json:"date"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	ActiveUsers           int64           `json:"active_users"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
}

// LeaderboardEntry represents a single user entry in the leaderboard
type LeaderboardEntry struct {
	Rank                  int     `json:"rank"`
	UserID                string  `json:"user_id"`
	Email                 string  `json:"email,omitempty"`
	Username              string  `json:"username,omitempty"`
	TotalPromptTokens     int64   `json:"total_prompt_tokens"`
	TotalCompletionTokens int64   `json:"total_completion_tokens"`
	TotalTokens           int64   `json:"total_tokens"`
	RequestCount          int64   `json:"request_count"`
	DailyAvgTokens        float64 `json:"daily_avg_tokens"`
	// AvgTokensPerRequest = total_tokens / request_count. The honest name for
	// what was previously called "performance".
	AvgTokensPerRequest float64 `json:"avg_tokens_per_request"`
	// Deprecated: alias for AvgTokensPerRequest. Drop after v2.6 (target: 2026-09-01),
	// once every FE client has migrated.
	Performance      float64          `json:"performance"`
	EstimatedCostUSD decimal.Decimal  `json:"estimated_cost_usd"`
	DailyUsage       []UserDailyUsage `json:"daily_usage,omitempty"`
}

// UserDailyUsage represents a single day's usage for a user (for mini charts)
type UserDailyUsage struct {
	Date        time.Time `json:"date"`
	TotalTokens int64     `json:"total_tokens"`
}

// LeaderboardResponse represents the paginated leaderboard response
type LeaderboardResponse struct {
	Period  Period             `json:"period"`
	Entries []LeaderboardEntry `json:"entries"`
	Total   int64              `json:"total"`
	Limit   int                `json:"limit"`
	Offset  int                `json:"offset"`
}

// LeaderboardFilter represents filter/sort options for the leaderboard
type LeaderboardFilter struct {
	StartDate    time.Time
	EndDate      time.Time
	SortBy       string // "tokens", "requests", "daily_avg", "performance"
	Limit        int
	Offset       int
	InternalOnly bool   // Filter to INTERNAL_EMAIL domains or approved invites
	Provider     string // Filter by provider (e.g. "anthropic", "minimax", "research")
}

// PlatformStats represents aggregated platform statistics for stats cards
type PlatformStats struct {
	Period        Period `json:"period"`
	TotalUsers    int64  `json:"total_users"`
	TotalTokens   int64  `json:"total_tokens"`
	TotalRequests int64  `json:"total_requests"`
	TopUserTokens int64  `json:"top_user_tokens"`
	TopUserID     string `json:"top_user_id"`
	TopUserEmail  string `json:"top_user_email,omitempty"`
}

// UserUsageDetailEnhanced represents enhanced detailed usage for a specific user (admin view)
type UserUsageDetailEnhanced struct {
	UserID                string             `json:"user_id"`
	Email                 string             `json:"email,omitempty"`
	Username              string             `json:"username,omitempty"`
	JoinedDate            *time.Time         `json:"joined_date,omitempty"`
	TotalPromptTokens     int64              `json:"total_prompt_tokens"`
	TotalCompletionTokens int64              `json:"total_completion_tokens"`
	TotalTokens           int64              `json:"total_tokens"`
	RequestCount          int64              `json:"request_count"`
	DaysActive            int                `json:"days_active"`
	GlobalRank            int                `json:"global_rank"`
	DailyAvgTokens        float64            `json:"daily_avg_tokens"`
	PeakUsageDay          *DailyUsageDetail  `json:"peak_usage_day,omitempty"`
	MostUsedModel         string             `json:"most_used_model,omitempty"`
	LastUpdated           time.Time          `json:"last_updated"`
	ByModel               []UsageSummary     `json:"by_model,omitempty" gorm:"-"`
	ByProvider            []UsageSummary     `json:"by_provider,omitempty" gorm:"-"`
	DailyUsage            []DailyUsageDetail `json:"daily_usage,omitempty" gorm:"-"`
}

// DailyUsageDetail represents a single day's detailed usage for chart data
type DailyUsageDetail struct {
	Date         time.Time `json:"date"`
	TotalTokens  int64     `json:"total_tokens"`
	RequestCount int64     `json:"request_count"`
}

// PriceLookup resolves a model identifier to its pricing rate. The only real
// implementation is the provider_models catalog (analytics/pricing.DBSource),
// which bootstrap registers with SetDefaultPriceLookup. There is no hardcoded
// price table behind it: a model the catalog does not price costs the
// fallback rate, and billing refuses to charge at that rate (pricing.CheckReadiness).
type PriceLookup interface {
	Lookup(model string) (ModelPrice, bool)
}

// unpricedLookup prices nothing. It is the lookup before bootstrap registers
// the catalog, so a process that never wires one (a unit test, an offline
// tool) estimates every model at the fallback rate instead of at a price
// nobody configured.
type unpricedLookup struct{}

func (unpricedLookup) Lookup(string) (ModelPrice, bool) { return ModelPrice{}, false }

// defaultLookup is mutable so application bootstrap can swap in the DB-backed
// catalog at startup.
var defaultLookup PriceLookup = unpricedLookup{}

// SetDefaultPriceLookup overrides the package-level price source used by
// CalculateCost and NewCostCalculator(). Call this once at application
// bootstrap to point pricing at the admin-editable DB-backed source. nil
// restores the lookup that prices nothing.
func SetDefaultPriceLookup(l PriceLookup) {
	if l == nil {
		defaultLookup = unpricedLookup{}
		return
	}
	defaultLookup = l
}

// DefaultPriceLookup returns the currently registered lookup (for tests
// and the backfill command).
func DefaultPriceLookup() PriceLookup { return defaultLookup }

// CostCalculator handles cost calculation for token usage.
type CostCalculator struct {
	lookup PriceLookup
}

// NewCostCalculator creates a CostCalculator using the package-level default
// PriceLookup (the DB catalog after SetDefaultPriceLookup; nothing before it).
func NewCostCalculator() *CostCalculator {
	return &CostCalculator{lookup: defaultLookup}
}

// NewCostCalculatorWith returns a calculator that uses the provided lookup.
// Intended for tests and the offline backfill cmd, which want deterministic
// pricing independent of the global default. nil prices nothing.
func NewCostCalculatorWith(lookup PriceLookup) *CostCalculator {
	if lookup == nil {
		lookup = unpricedLookup{}
	}
	return &CostCalculator{lookup: lookup}
}

// fallbackPrice is the conservative $3/$6 per 1M rate used when a model is
// missing from every configured source. Surfaced as a var so tests can pin it.
var fallbackPrice = ModelPrice{
	PromptPrice:     decimal.NewFromFloat(0.000003),
	CompletionPrice: decimal.NewFromFloat(0.000006),
}

// Calculate estimates the cost for a given model and token counts.
//
// Cache-creation tokens are billed at the model's cache_creation rate (typically
// 1.25× prompt for Anthropic). Cache-read tokens are billed at the cache_read
// rate (typically 0.10× prompt for Anthropic). If a model has no cache pricing
// configured, cache tokens contribute zero — matching the legacy behavior for
// non-cache-aware providers.
func (c *CostCalculator) Calculate(
	model string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheReadTokens int,
) decimal.Decimal {
	lookup := c.lookup
	if lookup == nil {
		lookup = defaultLookup
	}

	pricing, exists := lookup.Lookup(model)
	if !exists {
		log.Warn().
			Str("model", model).
			Msg("fallback_pricing_used: model not found, using default $3/$6 per 1M tokens")
		pricing = fallbackPrice
	}

	return CalculateWithPrice(pricing, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
}

// CalculateWithPrice uses the already resolved immutable pricing snapshot.
func CalculateWithPrice(pricing ModelPrice, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens int) decimal.Decimal {
	cost := pricing.PromptPrice.Mul(decimal.NewFromInt(int64(promptTokens)))
	cost = cost.Add(pricing.CompletionPrice.Mul(decimal.NewFromInt(int64(completionTokens))))
	if !pricing.CacheCreationPrice.IsZero() && cacheCreationTokens > 0 {
		cost = cost.Add(pricing.CacheCreationPrice.Mul(decimal.NewFromInt(int64(cacheCreationTokens))))
	}
	if !pricing.CacheReadPrice.IsZero() && cacheReadTokens > 0 {
		cost = cost.Add(pricing.CacheReadPrice.Mul(decimal.NewFromInt(int64(cacheReadTokens))))
	}
	return cost
}

// CalculateWithPriceTTL is CalculateWithPrice with the cache writes split by TTL.
// cacheCreation1hTokens is the one-hour part of cacheCreationTokens. It is priced
// at CacheCreation1hPrice when the model has one and at CacheCreationPrice
// otherwise, so a model without a 1h line costs exactly what it did before the
// split.
func CalculateWithPriceTTL(pricing ModelPrice, promptTokens, completionTokens, cacheCreationTokens, cacheCreation1hTokens, cacheReadTokens int) decimal.Decimal {
	fiveMin, oneHour := CacheCreationSplit(cacheCreationTokens, cacheCreation1hTokens)
	if oneHour == 0 || pricing.CacheCreation1hPrice == nil {
		return CalculateWithPrice(pricing, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
	}
	cost := CalculateWithPrice(pricing, promptTokens, completionTokens, fiveMin, cacheReadTokens)
	return cost.Add(pricing.CacheCreation1hPrice.Mul(decimal.NewFromInt(int64(oneHour))))
}

// CacheSavings estimates the USD saved by serving cacheReadTokens from cache
// instead of paying the full prompt rate: (PromptPrice − CacheReadPrice) × tokens.
//
// Returns zero unless the model has an explicit cache-read rate configured
// (PromptPrice > CacheReadPrice > 0). For providers without a distinct cache
// rate we cannot claim a saving — Calculate() charges nothing for those cache
// reads, so reporting a "saving" against the full rate would overstate value.
func (c *CostCalculator) CacheSavings(model string, cacheReadTokens int) decimal.Decimal {
	if cacheReadTokens <= 0 {
		return decimal.Zero
	}
	lookup := c.lookup
	if lookup == nil {
		lookup = defaultLookup
	}
	pricing, exists := lookup.Lookup(model)
	if !exists || pricing.CacheReadPrice.IsZero() {
		return decimal.Zero
	}
	perToken := pricing.PromptPrice.Sub(pricing.CacheReadPrice)
	if perToken.Sign() <= 0 {
		return decimal.Zero
	}
	return perToken.Mul(decimal.NewFromInt(int64(cacheReadTokens)))
}

// CalculateAny prices with the first candidate model id the lookup knows.
// Callers that carry both a public model id and the executed upstream id
// (token_usage.model vs token_usage.routing_target) pass both so pricing
// survives whichever shape the catalog is keyed by; the fallback rate
// applies only when no candidate matches.
func (c *CostCalculator) CalculateAny(
	models []string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheReadTokens int,
) decimal.Decimal {
	lookup := c.lookup
	if lookup == nil {
		lookup = defaultLookup
	}
	for _, m := range models {
		if m == "" {
			continue
		}
		if _, ok := lookup.Lookup(m); ok {
			return c.Calculate(m, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
		}
	}
	// No candidate matched: reuse Calculate's fallback path (and its
	// alertable fallback_pricing_used log) keyed by the primary id.
	primary := ""
	for _, m := range models {
		if m != "" {
			primary = m
			break
		}
	}
	return c.Calculate(primary, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
}

// CalculateCost calculates estimated cost for token usage including cache tokens.
// Deprecated: Use CostCalculator.Calculate() for testable, injectable cost calculation.
func CalculateCost(
	model string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheReadTokens int,
) decimal.Decimal {
	return NewCostCalculator().Calculate(model, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
}

// CalculateCostForModels prices with the first candidate model id the default
// lookup knows. See CostCalculator.CalculateAny.
func CalculateCostForModels(
	models []string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheReadTokens int,
) decimal.Decimal {
	return NewCostCalculator().CalculateAny(models, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
}

// CalculateCostForModelsTTL is CalculateCostForModels with the cache writes
// split by TTL: cacheCreation1hTokens is the one-hour part of
// cacheCreationTokens, priced at the model's 1h rate when it has one and at its
// cache-write rate otherwise. A model no lookup knows takes the
// same fallback path as CalculateCostForModels; the fallback rate prices no
// cache class, so the split does not change it.
func CalculateCostForModelsTTL(
	models []string,
	promptTokens, completionTokens int,
	cacheCreationTokens, cacheCreation1hTokens, cacheReadTokens int,
) decimal.Decimal {
	lookup := DefaultPriceLookup()
	for _, m := range models {
		if m == "" {
			continue
		}
		if pricing, ok := lookup.Lookup(m); ok {
			return CalculateWithPriceTTL(pricing, promptTokens, completionTokens, cacheCreationTokens, cacheCreation1hTokens, cacheReadTokens)
		}
	}
	return CalculateCostForModels(models, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens)
}

// ResolvePriceWithBasis obtains one rate snapshot and its evidence together.
func ResolvePriceWithBasis(models []string) (ModelPrice, string) {
	lookup := DefaultPriceLookup()
	for _, m := range models {
		if m == "" {
			continue
		}
		if source, ok := lookup.(interface {
			LookupWithBasis(string) (ModelPrice, bool, string)
		}); ok {
			if rate, found, basis := source.LookupWithBasis(m); found {
				return rate, basis
			}
		} else if rate, found := lookup.Lookup(m); found {
			return rate, "fallback_estimate"
		}
	}
	return fallbackPrice, "fallback_estimate"
}
