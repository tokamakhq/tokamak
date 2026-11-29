package tokenusage

import (
	"context"
	"errors"
	"time"
)

// ErrDuplicateKey reports that a write violated one of token_usage's unique
// indexes.
//
// Declared in the domain and wrapped by the repository from the driver's
// SQLSTATE 23505, which is the only reliable signal for this. Callers used to
// infer it by searching the error text for "duplicate key" and an index name,
// and that is fragile in both directions: GORM and localized PostgreSQL builds
// can word the message differently ("duplicated key not allowed"), so a genuine
// conflict could be missed and retried as if transient — while a broad text match
// could swallow an unrelated failure that merely quoted the failing statement.
//
// Mapping it at the repository keeps the dependency direction R1 requires: the
// driver stays behind the boundary and the domain gets a sentinel.
var ErrDuplicateKey = errors.New("token_usage: unique constraint violated")

// Repository defines the interface for token usage data access
type Repository interface {
	// Create stores a new token usage record.
	//
	// A duplicate execution_id is an ERROR here, deliberately: the schema's
	// unique index is what stops usagetracking.Service.Record's three-attempt retry
	// from double-counting a cost in the two trigger-maintained rollups.
	//
	// The error wraps ErrDuplicateKey when the row collides with one of
	// token_usage's unique indexes, so a caller can tell that case from a failure.
	Create(ctx context.Context, usage *TokenUsage) error

	// CreateForSettlement stores the row the AT-17 settle transaction owns, ADOPTING
	// an existing row for the same execution_id instead of failing on it.
	//
	// It exists for one upgrade path, and without it that path is a permanent hold.
	// PR C1 shipped admission WITHOUT settlement: its producers wrote the usage row
	// from a fire-and-forget goroutine and left the attempt at PROVIDER_ACCEPTED for
	// C2 to resolve. So on the day C2 deploys, every one of those attempts already has
	// a usage row carrying its execution id — and a plain INSERT hits the unique index,
	// rolls the whole settlement back, and does so again on every finalizer pass
	// forever. The customer's credit is never released.
	//
	// ON CONFLICT IT UPDATES THE COST AND NOTHING ELSE. AT-30 makes `usage.cost` the
	// customer charge, and the legacy row holds an analytics ESTIMATE — so the money
	// column must be corrected. Every other column is the request handler's own
	// observation, which is strictly better than anything a settlement could
	// reconstruct after the fact, so it is left alone.
	//
	// The rollups are NOT corrected, and cannot be: they are maintained by INSERT
	// triggers, so adopting a row leaves the legacy estimate in the 5-minute and daily
	// buckets. That is a known, bounded analytics discrepancy on pre-C2 rows only; the
	// alternative — refusing to settle — is a customer's credit held indefinitely.
	CreateForSettlement(ctx context.Context, usage *TokenUsage) error

	// CreateBatchWithRollups stores many usage records in one statement and
	// applies the token_usage_5min / token_usage_daily rollups for exactly
	// the rows that were actually inserted (request_id duplicates are
	// skipped and never roll up — the semantics the retired AFTER INSERT
	// triggers enforced by failing the whole insert). Returns how many raw
	// rows were inserted.
	CreateBatchWithRollups(ctx context.Context, usages []*TokenUsage) (int64, error)

	// GetGenerationByRequestID fetches one row by request id, scoped to its
	// owner. Returns (nil, nil) when no matching row exists.
	GetGenerationByRequestID(ctx context.Context, userID, requestID string) (*TokenUsage, error)

	// GetActivityPoints returns the filtered activity time-series from the
	// rollup tables (usage API v2).
	GetActivityPoints(ctx context.Context, filter ActivityFilter) ([]ActivityPoint, error)

	// ListUserRequests returns up to Limit+1 raw rows matching the filter,
	// newest first (the +1 signals another page to the caller).
	ListUserRequests(ctx context.Context, filter RequestFilter) ([]*TokenUsage, error)

	// GetUserKeyUsage aggregates the user's traffic per API key.
	GetUserKeyUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]KeyUsageSummary, error)

	// GetUserKeyTotals aggregates one key's traffic for the user.
	// KeyFilterUnattributed selects rows with no key attribution.
	GetUserKeyTotals(ctx context.Context, userID, apiKeyID string, startDate, endDate time.Time) (KeyUsageSummary, error)

	// GetByID retrieves a token usage record by ID
	GetByID(ctx context.Context, id int64) (*TokenUsage, error)

	// GetUserUsage retrieves aggregated usage for a user within a date range
	GetUserUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]UsageSummary, error)

	// GetDailyAggregates retrieves daily aggregated usage based on filters
	GetDailyAggregates(ctx context.Context, filter UsageFilter) ([]DailyAggregate, error)

	// GetTopUsers retrieves top users by token usage within a date range
	// source: "" for all, "proxy" for proxy-only, "otlp" for OTLP-only
	GetTopUsers(ctx context.Context, startDate, endDate time.Time, limit int, source string) ([]UserUsage, error)

	// GetTotalUsage retrieves total platform usage within a date range
	// source: "" for all, "proxy" for proxy-only, "otlp" for OTLP-only
	GetTotalUsage(ctx context.Context, startDate, endDate time.Time, source string) (*UsageSummary, error)

	// GetUsageByModel retrieves usage grouped by model within a date range
	// source: "" for all, "proxy" for proxy-only, "otlp" for OTLP-only
	GetUsageByModel(ctx context.Context, startDate, endDate time.Time, source string) ([]UsageSummary, error)

	// GetUsageByProvider retrieves usage grouped by provider within a date range
	// source: "" for all, "proxy" for proxy-only, "otlp" for OTLP-only
	GetUsageByProvider(ctx context.Context, startDate, endDate time.Time, source string) ([]UsageSummary, error)

	// GetAllUsersUsage retrieves aggregated usage for all users within a date range (admin)
	GetAllUsersUsage(ctx context.Context, startDate, endDate time.Time, limit, offset int) ([]UserUsageDetail, int64, error)

	// GetUserUsageDetail retrieves detailed usage for a specific user (admin)
	GetUserUsageDetail(ctx context.Context, userID string, startDate, endDate time.Time) (*UserUsageDetail, error)

	// GetUsageStatistics retrieves platform-wide min/mean/max statistics for the date range.
	GetUsageStatistics(ctx context.Context, startDate, endDate time.Time) (*UsageStatistics, error)

	// GetUsageStatisticsWithGranularity retrieves min/mean/max statistics with specified granularity
	GetUsageStatisticsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity Granularity) (*UsageStatistics, error)

	// GetPlatformDailyTrends retrieves daily trend data for platform-wide charts
	GetPlatformDailyTrends(ctx context.Context, startDate, endDate time.Time, providerFilter string) ([]PlatformDailyTrend, error)

	// GetPlatformTrendsWithGranularity retrieves trend data with specified granularity
	GetPlatformTrendsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity Granularity, providerFilter string) ([]PlatformDailyTrend, error)

	// GetLeaderboard retrieves paginated leaderboard entries with optional sorting
	GetLeaderboard(ctx context.Context, filter LeaderboardFilter) ([]LeaderboardEntry, int64, error)

	// GetUserDailyUsageForLeaderboard retrieves daily usage for multiple users (for mini charts)
	GetUserDailyUsageForLeaderboard(ctx context.Context, userIDs []string, startDate, endDate time.Time) (map[string][]UserDailyUsage, error)

	// GetPlatformStats retrieves aggregated platform statistics for stats cards
	GetPlatformStats(ctx context.Context, startDate, endDate time.Time, internalOnly bool) (*PlatformStats, error)

	// GetUserEnhancedDetails retrieves enhanced user details for the user modal
	GetUserEnhancedDetails(ctx context.Context, userID string, startDate, endDate time.Time, internalOnly bool) (*UserUsageDetailEnhanced, error)

	// GetUsageByOrganization retrieves platform usage grouped by owning
	// organization within a date range (platform-admin breakdown).
	GetUsageByOrganization(ctx context.Context, startDate, endDate time.Time) ([]OrgUsageSummary, error)

	// Scoped variants filter on token_usage.organization_id for the delegated
	// org dashboards. Kept as a separate family so the platform-wide
	// signatures above stay untouched.
	GetScopedTotalUsage(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time) (*UsageSummary, error)
	GetScopedUsageByModel(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time) ([]UsageSummary, error)
	GetScopedUsageByProvider(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time) ([]UsageSummary, error)
	GetScopedTrends(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time, granularity Granularity) ([]PlatformDailyTrend, error)
	GetScopedMemberUsage(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time, limit, offset int) ([]UserUsageDetail, int64, error)

	// Analytics A10 — the scope-generic family (see analytics.go). Totals,
	// breakdowns and grouped series read the rollups; reliability reads the
	// raw fact table because outcomes and latency are not rolled up.
	GetAnalyticsTotals(ctx context.Context, q AnalyticsQuery) (AnalyticsTotals, error)
	GetAnalyticsGroupedSeries(ctx context.Context, q AnalyticsQuery, granularity ActivityGranularity, by BreakdownDimension, top int) ([]GroupedSeriesPoint, error)
	GetAnalyticsBreakdown(ctx context.Context, q AnalyticsQuery, by BreakdownDimension, sort BreakdownSort, limit, offset int) ([]BreakdownRow, int64, error)
	GetAnalyticsReliability(ctx context.Context, q AnalyticsQuery) (AnalyticsReliability, error)
	GetAnalyticsReliabilitySeries(ctx context.Context, q AnalyticsQuery, granularity ActivityGranularity) ([]ReliabilityPoint, error)
	// GetAnalyticsCostToServe reads the price charged beside the provider's
	// cost over the fact table (analytics_cost.go).
	GetAnalyticsCostToServe(ctx context.Context, q AnalyticsQuery) (AnalyticsCostToServe, error)
	// GetDailyExportRows reads (day, org, team, key, model, provider) sums from
	// the daily rollups for an export (export.go).
	GetDailyExportRows(ctx context.Context, q AnalyticsQuery, limit int) ([]DailyExportRow, error)
}

// ScopeFilter narrows usage queries to an organization and/or team.
type ScopeFilter struct {
	OrganizationID *uint
}
