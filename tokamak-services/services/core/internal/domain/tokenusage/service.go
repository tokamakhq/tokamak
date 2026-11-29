package tokenusage

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
)

// Service provides token usage business logic
type Service struct {
	repo Repository
	// billingStatus is optional; see SetBillingStatusResolver.
	billingStatus BillingStatusResolver
}

// NewService creates a new token usage service
func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// RecordUsage records a new token usage event. It routes through the batch
// path so the rollups (owned by the application since the schema trigger
// retirement) apply to single-row writes too.
func (s *Service) RecordUsage(ctx context.Context, usage *TokenUsage) error {
	_, err := s.RecordUsageBatch(ctx, []*TokenUsage{usage})
	return err
}

// RecordUsageBatch normalizes and persists many usage rows in one statement,
// applying the token_usage_5min/daily rollups for exactly the rows inserted.
// request_id replays are silently skipped (and never roll up) — the batch
// equivalent of the unique-violation the old single-row path surfaced.
// Returns how many raw rows were inserted.
func (s *Service) RecordUsageBatch(ctx context.Context, usages []*TokenUsage) (int64, error) {
	if len(usages) == 0 {
		return 0, nil
	}
	for _, usage := range usages {
		normalizeUsageRow(usage)
	}
	return s.repo.CreateBatchWithRollups(ctx, usages)
}

// normalizeUsageRow fills the derived columns a caller may omit.
func normalizeUsageRow(usage *TokenUsage) {
	// Calculate cost if not provided. Zero-token rows (failure records) skip
	// the lookup entirely — pricing a request that produced no tokens can
	// only yield zero, and skipping avoids a spurious fallback_pricing_used
	// warn for every errored call to an unpriced model.
	hasTokens := usage.PromptTokens+usage.CompletionTokens+usage.CacheCreationTokens+usage.CacheReadTokens > 0
	if usage.EstimatedCostUSD.IsZero() && hasTokens && !shouldSkipAutomaticCostCalculation(usage) {
		usage.EstimatedCostUSD = CalculateCostForModelsTTL(
			[]string{usage.Model, usage.RoutingTarget},
			usage.PromptTokens,
			usage.CompletionTokens,
			usage.CacheCreationTokens,
			usage.CacheCreation1hTokens,
			usage.CacheReadTokens,
		)
	}

	// Calculate TotalTokens from individual counters when not provided.
	// Note: this diverges from what some providers report as total_tokens in
	// their API response — those values reflect prompt+completion only. We
	// include CacheCreationTokens and CacheReadTokens because they carry separate
	// billing rates; omitting them would undercount the actual token volume and
	// break billing accuracy. Do not remove cache tokens from this sum.
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens +
			usage.CacheCreationTokens + usage.CacheReadTokens
	}

	// Raw SQL bypasses GORM's autoCreateTime; a zero created_at must not
	// reach the rollup bucketing.
	if usage.CreatedAt.IsZero() {
		usage.CreatedAt = time.Now()
	}
}

// RecordSettled records a usage row whose cost has ALREADY been decided by a
// settlement, and does not recompute it.
//
// It exists because RecordUsage's convenience is exactly wrong for a settled
// charge. That method recomputes a ZERO cost from the price catalog, on the
// reasonable assumption that a zero means "nobody worked it out" — but ADR-0002
// AT-30 makes `usage.cost` the CUSTOMER CHARGE and nothing else, and a settlement
// that charged nothing (every RELEASE: a provider rejection, a client disconnect
// with no evidence, the AT-36 window expiry) has a genuine, deliberate zero. Sent
// through RecordUsage it would come out with a per-token estimate in the column an
// invoice is read from — a charge the customer never incurred, in the one field
// AT-30 reserves for what they did.
//
// The two paths are separate methods rather than a flag because the flag would be
// the thing somebody forgets: an analytics caller that wanted the recompute and a
// settlement caller that must not have it are different callers with different
// obligations, and naming them apart is what makes the settlement path's
// requirement visible at the call site.
//
// It joins the caller's ambient transaction, because AT-17 makes the usage row
// part of the one settle transaction.
func (s *Service) RecordSettled(ctx context.Context, usage *TokenUsage) error {
	if usage == nil {
		return nil
	}
	// The token sum is still derived when absent, for the reason RecordUsage gives:
	// cache tokens carry their own rates and omitting them undercounts volume.
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens +
			usage.CacheCreationTokens + usage.CacheReadTokens
	}
	// ADOPTING rather than plain Create, because a pre-C2 attempt already has a row
	// for this execution: PR C1 shipped admission without settlement, so its
	// producers wrote the usage row and left the attempt for C2 to resolve. A plain
	// INSERT would hit the schema's unique index, roll the whole settlement
	// back, and do so on every finalizer pass forever — the customer's credit never
	// released. See tokenusage.Repository.CreateForSettlement.
	return s.repo.CreateForSettlement(ctx, usage)
}

func shouldSkipAutomaticCostCalculation(usage *TokenUsage) bool {
	if usage == nil {
		return false
	}
	return usage.Source == "otlp" && usage.Provider == "codex"
}

// GetMyUsage retrieves usage summary for a user within a date range
func (s *Service) GetMyUsage(ctx context.Context, userID string, startDate, endDate time.Time) (*UsageResponse, error) {
	summaries, err := s.repo.GetUserUsage(ctx, userID, startDate, endDate)
	if err != nil {
		return nil, err
	}

	return s.buildUsageResponse(summaries, startDate, endDate), nil
}

// GetMyDailyUsage retrieves daily aggregated usage for a user
func (s *Service) GetMyDailyUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]DailyAggregate, error) {
	filter := UsageFilter{
		UserID:    userID,
		StartDate: startDate,
		EndDate:   endDate,
	}
	return s.repo.GetDailyAggregates(ctx, filter)
}

// GetPlatformUsage retrieves total platform usage (admin only).
// source: "" for all, "proxy" for proxy-only, "otlp" for OTLP-only.
func (s *Service) GetPlatformUsage(ctx context.Context, startDate, endDate time.Time, source string) (*PlatformUsageResponse, error) {
	totalUsage, err := s.repo.GetTotalUsage(ctx, startDate, endDate, source)
	if err != nil {
		return nil, err
	}

	byModel, err := s.repo.GetUsageByModel(ctx, startDate, endDate, source)
	if err != nil {
		return nil, err
	}

	byProvider, err := s.repo.GetUsageByProvider(ctx, startDate, endDate, source)
	if err != nil {
		return nil, err
	}

	topUsers, err := s.repo.GetTopUsers(ctx, startDate, endDate, 10, source)
	if err != nil {
		return nil, err
	}

	// Cache savings are model-priced: attribute per model row and roll up to the
	// total. byProvider carries no model id, so its per-row saving stays zero.
	totalUsage.CacheSavingsUSD = applyCacheSavings(NewCostCalculator(), byModel)

	return &PlatformUsageResponse{
		Period: Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		TotalUsage: *totalUsage,
		ByModel:    byModel,
		ByProvider: byProvider,
		TopUsers:   topUsers,
	}, nil
}

// GetDailyTrends retrieves daily usage trends with optional filters
func (s *Service) GetDailyTrends(ctx context.Context, filter UsageFilter) ([]DailyAggregate, error) {
	return s.repo.GetDailyAggregates(ctx, filter)
}

// GetUsageByOrganization retrieves platform usage grouped by owning
// organization (platform-admin breakdown).
func (s *Service) GetUsageByOrganization(ctx context.Context, startDate, endDate time.Time) ([]OrgUsageSummary, error) {
	summaries, err := s.repo.GetUsageByOrganization(ctx, startDate, endDate)
	if err != nil {
		return nil, err
	}
	for i := range summaries {
		if summaries[i].OrganizationID == 0 {
			summaries[i].Unattributed = true
			if summaries[i].OrganizationName == "" {
				summaries[i].OrganizationName = UnattributedOrganizationName
			}
		}
	}
	return summaries, nil
}

// UnattributedOrganizationName labels the OrganizationID 0 bucket in
// per-organization summaries. See OrgUsageSummary for what lands there.
const UnattributedOrganizationName = "Unattributed (no organization)"

// GetScopedUsage retrieves usage totals and breakdowns for one org or team.
// Reuses the PlatformUsageResponse shape (without TopUsers — the members
// endpoint carries the per-member breakdown) so dashboards can share DTOs.
func (s *Service) GetScopedUsage(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time) (*PlatformUsageResponse, error) {
	totalUsage, err := s.repo.GetScopedTotalUsage(ctx, scope, startDate, endDate)
	if err != nil {
		return nil, err
	}
	byModel, err := s.repo.GetScopedUsageByModel(ctx, scope, startDate, endDate)
	if err != nil {
		return nil, err
	}
	byProvider, err := s.repo.GetScopedUsageByProvider(ctx, scope, startDate, endDate)
	if err != nil {
		return nil, err
	}
	totalUsage.CacheSavingsUSD = applyCacheSavings(NewCostCalculator(), byModel)
	return &PlatformUsageResponse{
		Period:     Period{StartDate: startDate, EndDate: endDate},
		TotalUsage: *totalUsage,
		ByModel:    byModel,
		ByProvider: byProvider,
		TopUsers:   []UserUsage{},
	}, nil
}

// GetScopedTrends retrieves chart trend data for one org or team.
func (s *Service) GetScopedTrends(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time, granularity Granularity) ([]PlatformDailyTrend, error) {
	return s.repo.GetScopedTrends(ctx, scope, startDate, endDate, granularity)
}

// GetScopedMemberUsage retrieves the paginated per-member breakdown for one
// org or team.
func (s *Service) GetScopedMemberUsage(ctx context.Context, scope ScopeFilter, startDate, endDate time.Time, limit, offset int) (*AllUsersUsageResponse, error) {
	users, total, err := s.repo.GetScopedMemberUsage(ctx, scope, startDate, endDate, limit, offset)
	if err != nil {
		return nil, err
	}
	return &AllUsersUsageResponse{
		Period: Period{StartDate: startDate, EndDate: endDate},
		Users:  users,
		Total:  total,
	}, nil
}

// GetAllUsersUsage retrieves usage for all users (admin only)
func (s *Service) GetAllUsersUsage(ctx context.Context, startDate, endDate time.Time, limit, offset int) (*AllUsersUsageResponse, error) {
	users, total, err := s.repo.GetAllUsersUsage(ctx, startDate, endDate, limit, offset)
	if err != nil {
		return nil, err
	}

	return &AllUsersUsageResponse{
		Period: Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		Users: users,
		Total: total,
	}, nil
}

// GetAdminUserUsage retrieves detailed usage for a specific user (admin only)
func (s *Service) GetAdminUserUsage(ctx context.Context, userID string, startDate, endDate time.Time) (*UserUsageDetail, error) {
	return s.repo.GetUserUsageDetail(ctx, userID, startDate, endDate)
}

// GetPlatformStatistics retrieves min/mean/max statistics for the date range (admin only)
func (s *Service) GetPlatformStatistics(ctx context.Context, startDate, endDate time.Time) (*UsageStatistics, error) {
	return s.repo.GetUsageStatistics(ctx, startDate, endDate)
}

// GetPlatformStatisticsWithGranularity retrieves min/mean/max statistics with specified granularity (admin only)
func (s *Service) GetPlatformStatisticsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity Granularity) (*UsageStatistics, error) {
	return s.repo.GetUsageStatisticsWithGranularity(ctx, startDate, endDate, granularity)
}

// GetPlatformDailyTrends retrieves daily trend data for platform-wide charts (admin only)
func (s *Service) GetPlatformDailyTrends(ctx context.Context, startDate, endDate time.Time, providerFilter string) ([]PlatformDailyTrend, error) {
	return s.repo.GetPlatformDailyTrends(ctx, startDate, endDate, providerFilter)
}

// GetPlatformTrendsWithGranularity retrieves trend data with specified granularity (admin only)
func (s *Service) GetPlatformTrendsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity Granularity, providerFilter string) ([]PlatformDailyTrend, error) {
	return s.repo.GetPlatformTrendsWithGranularity(ctx, startDate, endDate, granularity, providerFilter)
}

// GetLeaderboard retrieves the user leaderboard with pagination (admin only)
func (s *Service) GetLeaderboard(ctx context.Context, filter LeaderboardFilter) (*LeaderboardResponse, error) {
	entries, total, err := s.repo.GetLeaderboard(ctx, filter)
	if err != nil {
		return nil, err
	}

	// Get daily usage for each user to populate mini charts
	if len(entries) > 0 {
		userIDs := make([]string, len(entries))
		for i, entry := range entries {
			userIDs[i] = entry.UserID
		}

		dailyUsageMap, err := s.repo.GetUserDailyUsageForLeaderboard(ctx, userIDs, filter.StartDate, filter.EndDate)
		if err != nil {
			log.Warn().Err(err).Msg("failed to fetch daily usage for leaderboard mini charts")
			// Continue without daily usage data - graceful degradation
		} else {
			for i := range entries {
				if usage, ok := dailyUsageMap[entries[i].UserID]; ok {
					entries[i].DailyUsage = usage
				}
			}
		}
	}

	return &LeaderboardResponse{
		Period: Period{
			StartDate: filter.StartDate,
			EndDate:   filter.EndDate,
		},
		Entries: entries,
		Total:   total,
		Limit:   filter.Limit,
		Offset:  filter.Offset,
	}, nil
}

// GetPlatformStats retrieves aggregated platform statistics for stats cards (admin only)
func (s *Service) GetPlatformStats(ctx context.Context, startDate, endDate time.Time, internalOnly bool) (*PlatformStats, error) {
	return s.repo.GetPlatformStats(ctx, startDate, endDate, internalOnly)
}

// GetUserEnhancedDetails retrieves enhanced user details for the user modal (admin only)
func (s *Service) GetUserEnhancedDetails(ctx context.Context, userID string, startDate, endDate time.Time, internalOnly bool) (*UserUsageDetailEnhanced, error) {
	return s.repo.GetUserEnhancedDetails(ctx, userID, startDate, endDate, internalOnly)
}

// buildUsageResponse constructs a usage response from summaries
func (s *Service) buildUsageResponse(summaries []UsageSummary, startDate, endDate time.Time) *UsageResponse {
	response := &UsageResponse{
		Period: Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		ByModel:    make([]UsageSummary, 0),
		ByProvider: make([]UsageSummary, 0),
	}

	totalPrompt := int64(0)
	totalCompletion := int64(0)
	totalTokens := int64(0)
	totalCost := decimal.Zero
	totalRequests := int64(0)
	totalCacheRead := int64(0)
	totalCacheCreation := int64(0)

	modelMap := make(map[string]*UsageSummary)
	providerMap := make(map[string]*UsageSummary)

	for _, summary := range summaries {
		totalPrompt += summary.TotalPromptTokens
		totalCompletion += summary.TotalCompletionTokens
		totalTokens += summary.TotalTokens
		totalCost = totalCost.Add(summary.EstimatedCostUSD)
		totalRequests += summary.RequestCount
		totalCacheRead += summary.CacheReadTokens
		totalCacheCreation += summary.CacheCreationTokens

		// Aggregate by model
		if existing, ok := modelMap[summary.Model]; ok {
			existing.TotalPromptTokens += summary.TotalPromptTokens
			existing.TotalCompletionTokens += summary.TotalCompletionTokens
			existing.TotalTokens += summary.TotalTokens
			existing.EstimatedCostUSD = existing.EstimatedCostUSD.Add(summary.EstimatedCostUSD)
			existing.RequestCount += summary.RequestCount
			existing.CacheReadTokens += summary.CacheReadTokens
			existing.CacheCreationTokens += summary.CacheCreationTokens
		} else {
			modelSummary := summary
			modelSummary.Provider = ""
			modelMap[summary.Model] = &modelSummary
		}

		// Aggregate by provider
		if existing, ok := providerMap[summary.Provider]; ok {
			existing.TotalPromptTokens += summary.TotalPromptTokens
			existing.TotalCompletionTokens += summary.TotalCompletionTokens
			existing.TotalTokens += summary.TotalTokens
			existing.EstimatedCostUSD = existing.EstimatedCostUSD.Add(summary.EstimatedCostUSD)
			existing.RequestCount += summary.RequestCount
			existing.CacheReadTokens += summary.CacheReadTokens
			existing.CacheCreationTokens += summary.CacheCreationTokens
		} else {
			providerSummary := summary
			providerSummary.Model = ""
			providerMap[summary.Provider] = &providerSummary
		}
	}

	response.TotalUsage = UsageSummary{
		TotalPromptTokens:     totalPrompt,
		TotalCompletionTokens: totalCompletion,
		TotalTokens:           totalTokens,
		EstimatedCostUSD:      totalCost,
		RequestCount:          totalRequests,
		CacheReadTokens:       totalCacheRead,
		CacheCreationTokens:   totalCacheCreation,
	}

	for _, v := range modelMap {
		response.ByModel = append(response.ByModel, *v)
	}

	for _, v := range providerMap {
		response.ByProvider = append(response.ByProvider, *v)
	}

	// Cache savings are model-priced: attribute per model row and roll up to the
	// total. Provider rows carry no model id, so their per-row saving stays zero.
	response.TotalUsage.CacheSavingsUSD = applyCacheSavings(NewCostCalculator(), response.ByModel)

	return response
}

// applyCacheSavings sets CacheSavingsUSD on each model-grained summary (rows with
// a non-empty Model) using the model's configured cache-read rate, and returns
// the total saving across them. Rows without a Model (provider-grained / totals)
// are left at zero — their saving is surfaced separately on TotalUsage.
func applyCacheSavings(calc *CostCalculator, summaries []UsageSummary) decimal.Decimal {
	total := decimal.Zero
	for i := range summaries {
		if summaries[i].Model == "" {
			continue
		}
		saving := calc.CacheSavings(summaries[i].Model, int(summaries[i].CacheReadTokens))
		summaries[i].CacheSavingsUSD = saving
		total = total.Add(saving)
	}
	return total
}

// UsageResponse represents the API response for usage queries
type UsageResponse struct {
	Period     Period         `json:"period"`
	TotalUsage UsageSummary   `json:"total_usage"`
	ByModel    []UsageSummary `json:"by_model"`
	ByProvider []UsageSummary `json:"by_provider"`
}

// PlatformUsageResponse represents admin platform-wide usage
type PlatformUsageResponse struct {
	Period     Period         `json:"period"`
	TotalUsage UsageSummary   `json:"total_usage"`
	ByModel    []UsageSummary `json:"by_model"`
	ByProvider []UsageSummary `json:"by_provider"`
	TopUsers   []UserUsage    `json:"top_users"`
}

// AllUsersUsageResponse represents paginated usage for all users (admin)
type AllUsersUsageResponse struct {
	Period Period            `json:"period"`
	Users  []UserUsageDetail `json:"users"`
	Total  int64             `json:"total"`
}

// Period represents a date range for usage queries
type Period struct {
	StartDate time.Time `json:"start_date"`
	EndDate   time.Time `json:"end_date"`
}
