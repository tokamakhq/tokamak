package tokenusagerepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/infra/database/transaction"
)

// TokenUsageGormRepository implements tokenusage.Repository using GORM
type TokenUsageGormRepository struct {
	db *gorm.DB
	// tx resolves an ambient transaction from the context. It is nil for callers
	// constructed the old way, and Create then behaves exactly as it did.
	tx *transaction.Database
}

var _ tokenusage.Repository = (*TokenUsageGormRepository)(nil)

// NewTokenUsageGormRepository creates a new TokenUsageGormRepository
func NewTokenUsageGormRepository(db *gorm.DB) tokenusage.Repository {
	return &TokenUsageGormRepository{db: db, tx: transaction.NewDatabase(db)}
}

// Create stores a new token usage record, JOINING THE CALLER'S AMBIENT
// TRANSACTION when there is one.
//
// It used to write on the base handle, and it was the only billing-adjacent
// repository in the tree that did — billingattemptrepo, usagelimitsrepo and
// organizationrepo all resolve the ambient transaction. That made it the one
// writer the AT-17 settle transaction could not include, and the consequence is
// worse than untidiness: `estimated_cost_usd` is summed into `token_usage_5min`
// and `token_usage_daily` by INSERT triggers, so a row written for a settlement
// that then rolled back double-counts cost in two rollups that cannot be
// recomputed from the source rows.
//
// Outside a transaction the behaviour is unchanged: transaction.Database.GetTx
// returns the base handle when the context carries none.
func (r *TokenUsageGormRepository) Create(ctx context.Context, usage *tokenusage.TokenUsage) error {
	return asDuplicateKey(r.usageInsert(ctx, usage).Create(usage).Error)
}

// CreateForSettlement is Create with the one conflict the settle transaction must
// survive: a row this execution already has.
//
// See tokenusage.Repository for why that case exists at all (the C1-to-C2 upgrade
// path) and why the UPDATE touches only the cost. The inference target carries the
// index's own WHERE clause because uq_token_usage_execution_id is PARTIAL — Postgres
// will not infer a partial unique index without it, and omitting it produces a
// "no unique or exclusion constraint matching" error rather than an adoption.
func (r *TokenUsageGormRepository) CreateForSettlement(ctx context.Context, usage *tokenusage.TokenUsage) error {
	if usage == nil {
		return nil
	}
	if usage.ExecutionID == nil || *usage.ExecutionID == "" {
		// No execution id, no conflict target. A settlement always has one (A0 EX-3),
		// so this is a caller error rather than a row to insert blindly: without the id
		// the row cannot be joined to the money half at all.
		return fmt.Errorf(
			"tokenusagerepo: a settlement's usage row must carry its execution id (A0 EX-3)")
	}
	// THE SEAL IS STAMPED IN THE SAME STATEMENT AS THE CHARGE, on both paths.
	//
	// It is what makes this the ONE permitted mutation of a settled usage row: the
	// database refuses every later update, so the adoption has to carry the seal with
	// it rather than setting it afterwards — a second statement would be a window in
	// which the row was settled and not yet sealed.
	sealed := time.Now().UTC()
	usage.SettledAt = &sealed

	// ADOPT BY UPDATE, NOT BY ON CONFLICT, and the reason is the schema.
	//
	// This was an upsert with `ON CONFLICT (execution_id)`. Partitioning token_usage
	// made that conflict target STOP EXISTING: a partitioned table requires the
	// partition key in every unique index, so `uq_token_usage_execution_id` became
	// `(execution_id, created_at)` and Postgres refuses the specification outright —
	// "there is no unique or exclusion constraint matching the ON CONFLICT
	// specification". Every settlement of a pre-C2 attempt failed, which is the one
	// case this function exists for.
	//
	// Matching the new index instead would be worse than the error. The settler is
	// adopting a row ANOTHER path wrote and does not know that row's created_at, so
	// `ON CONFLICT (execution_id, created_at)` would miss the existing row and insert
	// a SECOND one — two usage rows for one generation, which is precisely what EX-3
	// forbids and what the error at least made visible.
	//
	// THE SEAL AND THE CHARGE STILL LAND IN ONE STATEMENT, which is the invariant the
	// upsert was chosen for: the database refuses every later update of a settled row,
	// so a seal applied separately from the cost would be unreachable. The update below
	// sets both. It runs inside the settle transaction, so the lookup and the write
	// cannot be observed apart from each other either.
	res := r.conn(ctx).Model(&tokenusage.TokenUsage{}).
		Where("execution_id = ?", *usage.ExecutionID).
		Updates(map[string]any{
			"estimated_cost_usd": usage.EstimatedCostUSD,
			"cost_basis":         gorm.Expr("COALESCE(NULLIF(?, ''), 'unknown')", usage.CostBasis),
			"pricing_version":    usage.PricingVersion,
			"settled_at":         sealed,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	// No row to adopt: this settlement is writing the metering half itself, which is
	// the normal C2 path.
	return r.usageInsert(ctx, usage).Create(usage).Error
}

// conn resolves the ambient transaction, falling back to the base handle.
func (r *TokenUsageGormRepository) conn(ctx context.Context) *gorm.DB {
	if r.tx == nil {
		return r.db.WithContext(ctx)
	}
	return r.tx.GetTx(ctx).WithContext(ctx)
}

// uniqueViolation is PostgreSQL's SQLSTATE for a unique-index violation.
const uniqueViolation = "23505"

// tokenUsageUniqueIndexes are the only constraints whose violation means "a
// token_usage row with this key already exists".
//
// THE CONSTRAINT NAME IS CHECKED, not just the SQLSTATE, and "Create is the sole
// write" is not a good enough reason to skip it. An error raised inside an INSERT
// trigger propagates as the error of the outer INSERT, and token_usage carries two
// AFTER INSERT triggers that write the rollup tables. Those use ON CONFLICT DO
// UPDATE for their expected collision, but any other unique constraint reached
// through them — now or later — would surface as a 23505 on this statement while
// the whole insert was rolled back. Mapping it to ErrDuplicateKey would then send
// an operator looking for a conflicting token_usage row that does not exist, and
// tell the funnel the data was already recorded when nothing was.
//
// So an unrecognised 23505 stays an ordinary failed write: retried, and reported
// as a loss if it persists. That is the correct treatment for a conflict nobody
// has classified.
var tokenUsageUniqueIndexes = map[string]bool{
	"uq_token_usage_execution_id":     true,
	"uq_token_usage_otlp_request_id":  true,
	"uq_token_usage_proxy_request_id": true,
	// the earlier global index, which the composite one replaces. Kept for the rollout window.
	"idx_token_usage_request_id": true,
}

// asDuplicateKey translates the driver's structured unique-violation code into
// tokenusage.ErrDuplicateKey.
//
// This is the boundary that exists so no caller has to grep an error string.
//
// Both drivers are handled because both are in play — GORM's postgres driver
// uses pgx, while the migration harness and some tooling use lib/pq, and a
// mapping that knew only one would silently stop recognising conflicts wherever
// the other is wired.
//
// The original error is kept in the chain, and that is load-bearing rather than
// tidy: otlpingest identifies an expected OTLP redelivery by matching the index
// NAME, which only the driver's own message carries.
func asDuplicateKey(err error) error {
	if err == nil {
		return nil
	}

	var pgxErr *pgconn.PgError
	if errors.As(err, &pgxErr) && pgxErr.Code == uniqueViolation {
		if tokenUsageUniqueIndexes[pgxErr.ConstraintName] {
			return fmt.Errorf("%w (%s): %w", tokenusage.ErrDuplicateKey, pgxErr.ConstraintName, err)
		}
		return err
	}

	var pqErr *pq.Error
	if errors.As(err, &pqErr) && string(pqErr.Code) == uniqueViolation {
		if tokenUsageUniqueIndexes[pqErr.Constraint] {
			return fmt.Errorf("%w (%s): %w", tokenusage.ErrDuplicateKey, pqErr.Constraint, err)
		}
		return err
	}

	return err
}

// GetByID retrieves a token usage record by ID
func (r *TokenUsageGormRepository) GetByID(ctx context.Context, id int64) (*tokenusage.TokenUsage, error) {
	var usage tokenusage.TokenUsage
	err := r.db.WithContext(ctx).First(&usage, id).Error
	if err != nil {
		return nil, err
	}
	return &usage, nil
}

// GetUserUsage retrieves aggregated usage for a user within a date range
func (r *TokenUsageGormRepository) GetUserUsage(ctx context.Context, userID string, startDate, endDate time.Time) ([]tokenusage.UsageSummary, error) {
	var summaries []tokenusage.UsageSummary

	err := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			model,
			provider,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("model, provider").
		Scan(&summaries).Error

	return summaries, err
}

// GetDailyAggregates retrieves daily aggregated usage based on filters
func (r *TokenUsageGormRepository) GetDailyAggregates(ctx context.Context, filter tokenusage.UsageFilter) ([]tokenusage.DailyAggregate, error) {
	var aggregates []tokenusage.DailyAggregate

	src := rollupDaily
	if !tokenusage.DayAligned(filter.StartDate, filter.EndDate) || filter.ProjectID != "" {
		src = rawRollup
	}
	query := r.db.WithContext(ctx).Table(src.table + " daily_facts")

	if filter.UserID != "" {
		query = query.Where("user_id = ?", filter.UserID)
	}
	if filter.ProjectID != "" {
		query = query.Where("project_id = ?", filter.ProjectID)
	}
	if filter.Model != "" {
		query = query.Where("model = ?", filter.Model)
	}
	if filter.Provider != "" {
		query = query.Where("provider = ?", filter.Provider)
	}
	if !filter.StartDate.IsZero() {
		query = query.Where(src.timeCol+" >= ?", filter.StartDate)
	}
	if !filter.EndDate.IsZero() {
		query = query.Where(src.timeCol+" < ?", filter.EndDate)
	}

	err := query.
		Select(`
			usage_date as date,
			SUM(total_prompt_tokens) as total_prompt_tokens,
			SUM(total_completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			SUM(request_count) as request_count
		`).
		Group("usage_date").
		Order("usage_date DESC").
		Scan(&aggregates).Error

	return aggregates, err
}

// applyPlatformFilters adds the source filter used by aggregated usage APIs.
func applyPlatformFilters(query *gorm.DB, source string) *gorm.DB {
	if source == "proxy" || source == "otlp" {
		query = query.Where("source = ?", source)
	}
	return query
}

// GetTopUsers retrieves top users by token usage within a date range
func (r *TokenUsageGormRepository) GetTopUsers(ctx context.Context, startDate, endDate time.Time, limit int, source string) ([]tokenusage.UserUsage, error) {
	var users []tokenusage.UserUsage

	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			user_id,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyPlatformFilters(query, source)

	err := query.
		Group("user_id").
		Order("total_tokens DESC").
		Limit(limit).
		Scan(&users).Error

	return users, err
}

// GetTotalUsage retrieves total platform usage within a date range
func (r *TokenUsageGormRepository) GetTotalUsage(ctx context.Context, startDate, endDate time.Time, source string) (*tokenusage.UsageSummary, error) {
	var summary tokenusage.UsageSummary

	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyPlatformFilters(query, source)

	err := query.Scan(&summary).Error
	return &summary, err
}

// GetUsageByModel retrieves usage grouped by model within a date range
func (r *TokenUsageGormRepository) GetUsageByModel(ctx context.Context, startDate, endDate time.Time, source string) ([]tokenusage.UsageSummary, error) {
	var summaries []tokenusage.UsageSummary

	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			model,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyPlatformFilters(query, source)

	err := query.
		Group("model").
		Order("total_tokens DESC").
		Scan(&summaries).Error

	return summaries, err
}

// GetUsageByProvider retrieves usage grouped by provider within a date range
func (r *TokenUsageGormRepository) GetUsageByProvider(ctx context.Context, startDate, endDate time.Time, source string) ([]tokenusage.UsageSummary, error) {
	var summaries []tokenusage.UsageSummary

	query := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			provider,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count,
			SUM(COALESCE(cache_read_tokens, 0)) as cache_read_tokens,
			SUM(COALESCE(cache_creation_tokens, 0)) as cache_creation_tokens
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate)
	query = applyPlatformFilters(query, source)

	err := query.
		Group("provider").
		Order("total_tokens DESC").
		Scan(&summaries).Error

	return summaries, err
}

// GetAllUsersUsage retrieves aggregated usage for all users within a date range (admin)
func (r *TokenUsageGormRepository) GetAllUsersUsage(ctx context.Context, startDate, endDate time.Time, limit, offset int) ([]tokenusage.UserUsageDetail, int64, error) {
	var users []tokenusage.UserUsageDetail
	var total int64

	// Count total distinct users with usage in the period
	err := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Where("created_at >= ? AND created_at < ?", startDate, endDate).
		Distinct("user_id").
		Count(&total).Error
	if err != nil {
		return nil, 0, err
	}

	// Get paginated user usage summaries
	err = r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			user_id,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("created_at >= ? AND created_at < ?", startDate, endDate).
		Group("user_id").
		Order("total_tokens DESC").
		Limit(limit).
		Offset(offset).
		Scan(&users).Error

	return users, total, err
}

// GetUserUsageDetail retrieves detailed usage for a specific user (admin)
func (r *TokenUsageGormRepository) GetUserUsageDetail(ctx context.Context, userID string, startDate, endDate time.Time) (*tokenusage.UserUsageDetail, error) {
	var detail tokenusage.UserUsageDetail

	// Get total usage for the user
	err := r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			user_id,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("user_id").
		Scan(&detail).Error
	if err != nil {
		return nil, err
	}

	// Get usage by model
	var byModel []tokenusage.UsageSummary
	err = r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			model,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("model").
		Order("total_tokens DESC").
		Scan(&byModel).Error
	if err != nil {
		return nil, err
	}
	detail.ByModel = byModel

	// Get usage by provider
	var byProvider []tokenusage.UsageSummary
	err = r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			provider,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("provider").
		Order("total_tokens DESC").
		Scan(&byProvider).Error
	if err != nil {
		return nil, err
	}
	detail.ByProvider = byProvider

	return &detail, nil
}

// GetUsageStatistics retrieves min/mean/max statistics for the date range.
// Reads the pre-aggregated token_usage_daily rollup rather than the raw
// token_usage table, so the scan stays cheap over long ranges.
func (r *TokenUsageGormRepository) GetUsageStatistics(ctx context.Context, startDate, endDate time.Time) (*tokenusage.UsageStatistics, error) {
	// Query to get daily aggregates first
	type dailyStats struct {
		UsageDate    time.Time `gorm:"column:usage_date"`
		TotalTokens  int64     `gorm:"column:total_tokens"`
		RequestCount int64     `gorm:"column:request_count"`
		ActiveUsers  int64     `gorm:"column:active_users"`
	}

	var dailyData []dailyStats

	err := r.db.WithContext(ctx).Raw(exactLegacyQuery(`
		SELECT
			usage_date,
			SUM(total_tokens) as total_tokens,
			SUM(request_count) as request_count,
			COUNT(DISTINCT user_id) as active_users
		FROM token_usage_daily
		WHERE usage_date >= ? AND usage_date < ?
		GROUP BY usage_date
		ORDER BY usage_date ASC
	`, startDate, endDate), startDate, endDate).Scan(&dailyData).Error
	if err != nil {
		return nil, fmt.Errorf("get daily statistics for range %s to %s: %w",
			startDate.Format("2006-01-02"), endDate.Format("2006-01-02"), err)
	}

	totalDays := len(dailyData)
	if totalDays == 0 {
		return &tokenusage.UsageStatistics{
			Period: tokenusage.Period{
				StartDate: startDate,
				EndDate:   endDate,
			},
			TotalDays:         0,
			TokensPerDay:      tokenusage.StatRow{},
			RequestsPerDay:    tokenusage.StatRow{},
			ActiveUsersPerDay: tokenusage.StatRow{},
		}, nil
	}

	// Calculate statistics
	tokensMin, tokensMax := dailyData[0].TotalTokens, dailyData[0].TotalTokens
	requestsMin, requestsMax := dailyData[0].RequestCount, dailyData[0].RequestCount
	usersMin, usersMax := dailyData[0].ActiveUsers, dailyData[0].ActiveUsers
	var tokensSum, requestsSum, usersSum int64

	for _, d := range dailyData {
		tokensSum += d.TotalTokens
		requestsSum += d.RequestCount
		usersSum += d.ActiveUsers

		if d.TotalTokens < tokensMin {
			tokensMin = d.TotalTokens
		}
		if d.TotalTokens > tokensMax {
			tokensMax = d.TotalTokens
		}
		if d.RequestCount < requestsMin {
			requestsMin = d.RequestCount
		}
		if d.RequestCount > requestsMax {
			requestsMax = d.RequestCount
		}
		if d.ActiveUsers < usersMin {
			usersMin = d.ActiveUsers
		}
		if d.ActiveUsers > usersMax {
			usersMax = d.ActiveUsers
		}
	}

	return &tokenusage.UsageStatistics{
		Period: tokenusage.Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		TotalDays: totalDays,
		TokensPerDay: tokenusage.StatRow{
			Min:  tokensMin,
			Mean: float64(tokensSum) / float64(totalDays),
			Max:  tokensMax,
		},
		RequestsPerDay: tokenusage.StatRow{
			Min:  requestsMin,
			Mean: float64(requestsSum) / float64(totalDays),
			Max:  requestsMax,
		},
		ActiveUsersPerDay: tokenusage.StatRow{
			Min:  usersMin,
			Mean: float64(usersSum) / float64(totalDays),
			Max:  usersMax,
		},
	}, nil
}

// GetUsageStatisticsWithGranularity retrieves min/mean/max statistics with specified granularity
func (r *TokenUsageGormRepository) GetUsageStatisticsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity tokenusage.Granularity) (*tokenusage.UsageStatistics, error) {
	if granularity == tokenusage.GranularityDays {
		stats, err := r.GetUsageStatistics(ctx, startDate, endDate)
		if err != nil {
			return nil, err
		}
		stats.TotalPeriods = stats.TotalDays
		stats.Granularity = granularity
		return stats, nil
	}

	type bucketStats struct {
		BucketTime   time.Time `gorm:"column:bucket_time"`
		TotalTokens  int64     `gorm:"column:total_tokens"`
		RequestCount int64     `gorm:"column:request_count"`
		ActiveUsers  int64     `gorm:"column:active_users"`
	}

	var bucketData []bucketStats
	var query string

	// Sub-day granularities read the pre-aggregated token_usage_5min rollup.
	switch granularity {
	case tokenusage.GranularityMinutes:
		query = `
			SELECT
				bucket_time,
				SUM(total_tokens) as total_tokens,
				SUM(request_count) as request_count,
				COUNT(DISTINCT user_id) as active_users
			FROM token_usage_5min
			WHERE bucket_time >= ? AND bucket_time < ?
			GROUP BY bucket_time
			ORDER BY bucket_time ASC
		`
	case tokenusage.GranularityHours:
		query = `
			SELECT
				date_trunc('hour', bucket_time) as bucket_time,
				SUM(total_tokens) as total_tokens,
				SUM(request_count) as request_count,
				COUNT(DISTINCT user_id) as active_users
			FROM token_usage_5min
			WHERE bucket_time >= ? AND bucket_time < ?
			GROUP BY date_trunc('hour', bucket_time)
			ORDER BY bucket_time ASC
		`
	default:
		// daily granularity uses the query below
	}

	err := r.db.WithContext(ctx).Raw(exactLegacyQuery(query, startDate, endDate), startDate, endDate).Scan(&bucketData).Error
	if err != nil {
		return nil, fmt.Errorf("get usage statistics with granularity %s for range %s to %s: %w",
			granularity, startDate.Format(time.RFC3339), endDate.Format(time.RFC3339), err)
	}

	totalPeriods := len(bucketData)
	if totalPeriods == 0 {
		return &tokenusage.UsageStatistics{
			Period: tokenusage.Period{
				StartDate: startDate,
				EndDate:   endDate,
			},
			TotalDays:         0,
			TotalPeriods:      0,
			Granularity:       granularity,
			TokensPerDay:      tokenusage.StatRow{},
			RequestsPerDay:    tokenusage.StatRow{},
			ActiveUsersPerDay: tokenusage.StatRow{},
		}, nil
	}

	tokensMin, tokensMax := bucketData[0].TotalTokens, bucketData[0].TotalTokens
	requestsMin, requestsMax := bucketData[0].RequestCount, bucketData[0].RequestCount
	usersMin, usersMax := bucketData[0].ActiveUsers, bucketData[0].ActiveUsers
	var tokensSum, requestsSum, usersSum int64

	for _, d := range bucketData {
		tokensSum += d.TotalTokens
		requestsSum += d.RequestCount
		usersSum += d.ActiveUsers

		if d.TotalTokens < tokensMin {
			tokensMin = d.TotalTokens
		}
		if d.TotalTokens > tokensMax {
			tokensMax = d.TotalTokens
		}
		if d.RequestCount < requestsMin {
			requestsMin = d.RequestCount
		}
		if d.RequestCount > requestsMax {
			requestsMax = d.RequestCount
		}
		if d.ActiveUsers < usersMin {
			usersMin = d.ActiveUsers
		}
		if d.ActiveUsers > usersMax {
			usersMax = d.ActiveUsers
		}
	}

	return &tokenusage.UsageStatistics{
		Period: tokenusage.Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		TotalDays:    totalPeriods,
		TotalPeriods: totalPeriods,
		Granularity:  granularity,
		TokensPerDay: tokenusage.StatRow{
			Min:  tokensMin,
			Mean: float64(tokensSum) / float64(totalPeriods),
			Max:  tokensMax,
		},
		RequestsPerDay: tokenusage.StatRow{
			Min:  requestsMin,
			Mean: float64(requestsSum) / float64(totalPeriods),
			Max:  requestsMax,
		},
		ActiveUsersPerDay: tokenusage.StatRow{
			Min:  usersMin,
			Mean: float64(usersSum) / float64(totalPeriods),
			Max:  usersMax,
		},
	}, nil
}

// GetPlatformTrendsWithGranularity retrieves trend data with specified granularity
func (r *TokenUsageGormRepository) GetPlatformTrendsWithGranularity(ctx context.Context, startDate, endDate time.Time, granularity tokenusage.Granularity, providerFilter string) ([]tokenusage.PlatformDailyTrend, error) {
	if granularity == tokenusage.GranularityDays {
		return r.GetPlatformDailyTrends(ctx, startDate, endDate, providerFilter)
	}

	var trends []tokenusage.PlatformDailyTrend

	// Sub-day granularities read the pre-aggregated token_usage_5min rollup.
	var query string
	args := []interface{}{startDate, endDate}
	extraClause := ""
	if providerFilter != "" {
		extraClause += " AND provider = ?"
		args = append(args, providerFilter)
	}

	switch granularity {
	case tokenusage.GranularityMinutes:
		query = `
			SELECT
				bucket_time as date,
				SUM(total_prompt_tokens) as total_prompt_tokens,
				SUM(total_completion_tokens) as total_completion_tokens,
				SUM(total_tokens) as total_tokens,
				SUM(request_count) as request_count,
				COUNT(DISTINCT user_id) as active_users,
				COALESCE(SUM(estimated_cost_usd), 0) as estimated_cost_usd
			FROM token_usage_5min
			WHERE bucket_time >= ? AND bucket_time < ?` + extraClause + `
			GROUP BY bucket_time
			ORDER BY bucket_time ASC
		`
	case tokenusage.GranularityHours:
		query = `
			SELECT
				date_trunc('hour', bucket_time) as date,
				SUM(total_prompt_tokens) as total_prompt_tokens,
				SUM(total_completion_tokens) as total_completion_tokens,
				SUM(total_tokens) as total_tokens,
				SUM(request_count) as request_count,
				COUNT(DISTINCT user_id) as active_users,
				COALESCE(SUM(estimated_cost_usd), 0) as estimated_cost_usd
			FROM token_usage_5min
			WHERE bucket_time >= ? AND bucket_time < ?` + extraClause + `
			GROUP BY date_trunc('hour', bucket_time)
			ORDER BY date ASC
		`
	default:
		// daily granularity uses the query below
	}

	err := r.db.WithContext(ctx).Raw(exactLegacyQuery(query, startDate, endDate), args...).Scan(&trends).Error
	if err != nil {
		return nil, fmt.Errorf("get platform trends with granularity %s for range %s to %s: %w",
			granularity, startDate.Format(time.RFC3339), endDate.Format(time.RFC3339), err)
	}

	return trends, nil
}

// GetPlatformDailyTrends retrieves daily trend data for platform-wide charts
// from the pre-aggregated token_usage_daily rollup.
func (r *TokenUsageGormRepository) GetPlatformDailyTrends(ctx context.Context, startDate, endDate time.Time, providerFilter string) ([]tokenusage.PlatformDailyTrend, error) {
	var trends []tokenusage.PlatformDailyTrend
	args := []interface{}{startDate, endDate}
	extraClause := ""
	if providerFilter != "" {
		extraClause += " AND provider = ?"
		args = append(args, providerFilter)
	}

	query := `
		SELECT
			usage_date as date,
			SUM(total_prompt_tokens) as total_prompt_tokens,
			SUM(total_completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(request_count) as request_count,
			COUNT(DISTINCT user_id) as active_users,
			COALESCE(SUM(estimated_cost_usd), 0) as estimated_cost_usd
		FROM token_usage_daily
		WHERE usage_date >= ? AND usage_date < ?` + extraClause + `
		GROUP BY usage_date
		ORDER BY usage_date ASC
	`

	err := r.db.WithContext(ctx).Raw(exactLegacyQuery(query, startDate, endDate), args...).Scan(&trends).Error
	if err != nil {
		return nil, fmt.Errorf("get platform daily trends for range %s to %s: %w",
			startDate.Format("2006-01-02"), endDate.Format("2006-01-02"), err)
	}

	return trends, nil
}

// getSortExpression returns the SQL expression for the given sort key
// daily_avg needs the days parameter so it can't be a static map
func getSortExpression(sortBy string, days int) string {
	switch sortBy {
	case "tokens":
		return "SUM(total_tokens)"
	case "requests":
		return "COUNT(*)"
	case "daily_avg":
		return fmt.Sprintf("CAST(SUM(total_tokens) AS FLOAT) / %d", days)
	case "performance":
		return "CAST(SUM(total_tokens) AS FLOAT) / NULLIF(COUNT(*), 0)"
	default:
		return "SUM(total_tokens)"
	}
}

// GetLeaderboard retrieves paginated leaderboard entries with optional sorting
func (r *TokenUsageGormRepository) GetLeaderboard(ctx context.Context, filter tokenusage.LeaderboardFilter) ([]tokenusage.LeaderboardEntry, int64, error) {
	var total int64

	// Build internal+invited user filter condition: users on an INTERNAL_EMAIL
	// domain OR users with approved invites.
	internalFilter := ""
	var internalArgs []interface{}
	if filter.InternalOnly {
		internalFilter, internalArgs = internalUserPredicate(internalEmailDomains())
	}

	// Build provider filter condition
	providerFilter := ""
	if filter.Provider != "" {
		providerFilter = " AND tu.provider = ?"
	}

	// Count total distinct users (with optional internal/invited filter)
	if filter.InternalOnly {
		countQuery := `
			SELECT COUNT(DISTINCT tu.user_id)
			FROM token_usage tu
			JOIN users u ON CAST(tu.user_id AS BIGINT) = u.id
			LEFT JOIN invite_requests ir ON LOWER(u.email) = LOWER(ir.email)
			WHERE tu.created_at >= ? AND tu.created_at < ?
		` + internalFilter + providerFilter
		countArgs := append([]interface{}{filter.StartDate, filter.EndDate}, internalArgs...)
		if filter.Provider != "" {
			countArgs = append(countArgs, filter.Provider)
		}
		err := r.db.WithContext(ctx).Raw(countQuery, countArgs...).Scan(&total).Error
		if err != nil {
			return nil, 0, fmt.Errorf("count distinct internal/invited users: %w", err)
		}
	} else {
		providerFilterNoJoin := ""
		if filter.Provider != "" {
			providerFilterNoJoin = " AND provider = ?"
		}
		countQuery := `SELECT COUNT(DISTINCT user_id) FROM token_usage WHERE created_at >= ? AND created_at < ?` + providerFilterNoJoin
		countArgs := []interface{}{filter.StartDate, filter.EndDate}
		if filter.Provider != "" {
			countArgs = append(countArgs, filter.Provider)
		}
		err := r.db.WithContext(ctx).Raw(countQuery, countArgs...).Scan(&total).Error
		if err != nil {
			return nil, 0, fmt.Errorf("count distinct users: %w", err)
		}
	}

	// Calculate number of days in range for daily average (capped at 366 for reasonable averages)
	days := int(filter.EndDate.Sub(filter.StartDate).Hours()/24) + 1
	if days < 1 {
		days = 1
	} else if days > 366 {
		days = 366
	}

	// Get sort expression (uses whitelist to prevent SQL injection)
	// Must use actual expressions since window function ORDER BY cannot reference SELECT aliases
	sortExpression := getSortExpression(filter.SortBy, days)

	type leaderboardRow struct {
		UserID                string          `gorm:"column:user_id"`
		TotalPromptTokens     int64           `gorm:"column:total_prompt_tokens"`
		TotalCompletionTokens int64           `gorm:"column:total_completion_tokens"`
		TotalTokens           int64           `gorm:"column:total_tokens"`
		RequestCount          int64           `gorm:"column:request_count"`
		DailyAvgTokens        float64         `gorm:"column:daily_avg_tokens"`
		Performance           float64         `gorm:"column:performance"`
		EstimatedCostUSD      decimal.Decimal `gorm:"column:estimated_cost_usd"`
		RowNum                int             `gorm:"column:row_num"`
	}

	var rows []leaderboardRow

	// Build query with row number for ranking
	// Note: Window function ORDER BY must use expressions, not SELECT aliases
	var query string
	var queryArgs []interface{}
	if filter.InternalOnly {
		query = `
			WITH ranked AS (
				SELECT
					tu.user_id,
					SUM(tu.prompt_tokens) as total_prompt_tokens,
					SUM(tu.completion_tokens) as total_completion_tokens,
					SUM(tu.total_tokens) as total_tokens,
					COUNT(*) as request_count,
					CAST(SUM(tu.total_tokens) AS FLOAT) / ? as daily_avg_tokens,
					CAST(SUM(tu.total_tokens) AS FLOAT) / NULLIF(COUNT(*), 0) as performance,
					SUM(tu.estimated_cost_usd) as estimated_cost_usd,
					ROW_NUMBER() OVER (ORDER BY ` + sortExpression + ` DESC) as row_num
				FROM token_usage tu
				JOIN users u ON CAST(tu.user_id AS BIGINT) = u.id
				LEFT JOIN invite_requests ir ON LOWER(u.email) = LOWER(ir.email)
				WHERE tu.created_at >= ? AND tu.created_at < ?
		` + internalFilter + providerFilter + `
				GROUP BY tu.user_id
			)
			SELECT * FROM ranked
			ORDER BY row_num
			LIMIT ? OFFSET ?
		`
		queryArgs = append([]interface{}{days, filter.StartDate, filter.EndDate}, internalArgs...)
		if filter.Provider != "" {
			queryArgs = append(queryArgs, filter.Provider)
		}
		queryArgs = append(queryArgs, filter.Limit, filter.Offset)
	} else {
		providerFilterNoJoin := ""
		if filter.Provider != "" {
			providerFilterNoJoin = " AND provider = ?"
		}
		query = `
			WITH ranked AS (
				SELECT
					user_id,
					SUM(prompt_tokens) as total_prompt_tokens,
					SUM(completion_tokens) as total_completion_tokens,
					SUM(total_tokens) as total_tokens,
					COUNT(*) as request_count,
					CAST(SUM(total_tokens) AS FLOAT) / ? as daily_avg_tokens,
					CAST(SUM(total_tokens) AS FLOAT) / NULLIF(COUNT(*), 0) as performance,
					SUM(estimated_cost_usd) as estimated_cost_usd,
					ROW_NUMBER() OVER (ORDER BY ` + sortExpression + ` DESC) as row_num
				FROM token_usage
				WHERE created_at >= ? AND created_at < ?
		` + providerFilterNoJoin + `
				GROUP BY user_id
			)
			SELECT * FROM ranked
			ORDER BY row_num
			LIMIT ? OFFSET ?
		`
		queryArgs = []interface{}{days, filter.StartDate, filter.EndDate}
		if filter.Provider != "" {
			queryArgs = append(queryArgs, filter.Provider)
		}
		queryArgs = append(queryArgs, filter.Limit, filter.Offset)
	}
	err := r.db.WithContext(ctx).Raw(query, queryArgs...).Scan(&rows).Error
	if err != nil {
		return nil, 0, fmt.Errorf("get leaderboard entries: %w", err)
	}

	entries := make([]tokenusage.LeaderboardEntry, len(rows))
	for i, row := range rows {
		entries[i] = tokenusage.LeaderboardEntry{
			Rank:                  row.RowNum,
			UserID:                row.UserID,
			TotalPromptTokens:     row.TotalPromptTokens,
			TotalCompletionTokens: row.TotalCompletionTokens,
			TotalTokens:           row.TotalTokens,
			RequestCount:          row.RequestCount,
			DailyAvgTokens:        row.DailyAvgTokens,
			AvgTokensPerRequest:   row.Performance,
			Performance:           row.Performance, // Deprecated alias; drop after v2.6 (2026-09-01).
			EstimatedCostUSD:      row.EstimatedCostUSD,
		}
	}

	return entries, total, nil
}

// GetUserDailyUsageForLeaderboard retrieves daily usage for multiple users (for mini charts)
func (r *TokenUsageGormRepository) GetUserDailyUsageForLeaderboard(ctx context.Context, userIDs []string, startDate, endDate time.Time) (map[string][]tokenusage.UserDailyUsage, error) {
	if len(userIDs) == 0 {
		return make(map[string][]tokenusage.UserDailyUsage), nil
	}

	type dailyRow struct {
		UserID      string    `gorm:"column:user_id"`
		UsageDate   time.Time `gorm:"column:usage_date"`
		TotalTokens int64     `gorm:"column:total_tokens"`
	}

	var rows []dailyRow

	err := r.db.WithContext(ctx).Raw(`
		SELECT
			user_id,
			usage_date,
			SUM(total_tokens) as total_tokens
		FROM token_usage_daily
		WHERE user_id IN ? AND usage_date >= ? AND usage_date < ?
		GROUP BY user_id, usage_date
		ORDER BY user_id, usage_date ASC
	`, userIDs, startDate, endDate).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("get user daily usage for %d users: %w", len(userIDs), err)
	}

	result := make(map[string][]tokenusage.UserDailyUsage)
	for _, row := range rows {
		result[row.UserID] = append(result[row.UserID], tokenusage.UserDailyUsage{
			Date:        row.UsageDate,
			TotalTokens: row.TotalTokens,
		})
	}

	return result, nil
}

// GetPlatformStats retrieves aggregated platform statistics for stats cards
func (r *TokenUsageGormRepository) GetPlatformStats(ctx context.Context, startDate, endDate time.Time, internalOnly bool) (*tokenusage.PlatformStats, error) {
	type statsRow struct {
		TotalUsers    int64  `gorm:"column:total_users"`
		TotalTokens   int64  `gorm:"column:total_tokens"`
		TotalRequests int64  `gorm:"column:total_requests"`
		TopUserTokens int64  `gorm:"column:top_user_tokens"`
		TopUserID     string `gorm:"column:top_user_id"`
	}

	var stats statsRow

	var query string
	args := []interface{}{startDate, endDate}
	if internalOnly {
		internalFilter, internalArgs := internalUserPredicate(internalEmailDomains())
		args = append(args, internalArgs...)
		query = `
			WITH user_totals AS (
				SELECT
					tu.user_id,
					SUM(tu.total_tokens) as user_tokens,
					COUNT(*) as user_requests
				FROM token_usage tu
				JOIN users u ON CAST(tu.user_id AS BIGINT) = u.id
				LEFT JOIN invite_requests ir ON LOWER(u.email) = LOWER(ir.email)
				WHERE tu.created_at >= ? AND tu.created_at < ?
				` + internalFilter + `
				GROUP BY tu.user_id
			),
			top_user AS (
				SELECT user_id, user_tokens
				FROM user_totals
				ORDER BY user_tokens DESC
				LIMIT 1
			)
			SELECT
				COUNT(DISTINCT ut.user_id) as total_users,
				COALESCE(SUM(ut.user_tokens), 0) as total_tokens,
				COALESCE(SUM(ut.user_requests), 0) as total_requests,
				COALESCE((SELECT user_tokens FROM top_user), 0) as top_user_tokens,
				COALESCE((SELECT user_id FROM top_user), '') as top_user_id
			FROM user_totals ut
		`
	} else {
		query = `
			WITH user_totals AS (
				SELECT
					user_id,
					SUM(total_tokens) as user_tokens,
					COUNT(*) as user_requests
				FROM token_usage
				WHERE created_at >= ? AND created_at < ?
				GROUP BY user_id
			),
			top_user AS (
				SELECT user_id, user_tokens
				FROM user_totals
				ORDER BY user_tokens DESC
				LIMIT 1
			)
			SELECT
				COUNT(DISTINCT ut.user_id) as total_users,
				COALESCE(SUM(ut.user_tokens), 0) as total_tokens,
				COALESCE(SUM(ut.user_requests), 0) as total_requests,
				COALESCE((SELECT user_tokens FROM top_user), 0) as top_user_tokens,
				COALESCE((SELECT user_id FROM top_user), '') as top_user_id
			FROM user_totals ut
		`
	}

	err := r.db.WithContext(ctx).Raw(exactLegacyQuery(query, startDate, endDate), args...).Scan(&stats).Error
	if err != nil {
		return nil, fmt.Errorf("get platform stats: %w", err)
	}

	return &tokenusage.PlatformStats{
		Period: tokenusage.Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		TotalUsers:    stats.TotalUsers,
		TotalTokens:   stats.TotalTokens,
		TotalRequests: stats.TotalRequests,
		TopUserTokens: stats.TopUserTokens,
		TopUserID:     stats.TopUserID,
	}, nil
}

// GetUserEnhancedDetails retrieves enhanced user details for the user modal
func (r *TokenUsageGormRepository) GetUserEnhancedDetails(ctx context.Context, userID string, startDate, endDate time.Time, internalOnly bool) (*tokenusage.UserUsageDetailEnhanced, error) {
	// Get basic user usage
	type usageRow struct {
		TotalPromptTokens     int64 `gorm:"column:total_prompt_tokens"`
		TotalCompletionTokens int64 `gorm:"column:total_completion_tokens"`
		TotalTokens           int64 `gorm:"column:total_tokens"`
		RequestCount          int64 `gorm:"column:request_count"`
	}

	var usage usageRow
	err := r.db.WithContext(ctx).Raw(`
		SELECT
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			COUNT(*) as request_count
		FROM token_usage
		WHERE user_id = ? AND created_at >= ? AND created_at < ?
	`, userID, startDate, endDate).Scan(&usage).Error
	if err != nil {
		return nil, fmt.Errorf("get user usage: %w", err)
	}

	// Get days active
	var daysActive int
	err = r.db.WithContext(ctx).Raw(`
		SELECT COUNT(DISTINCT DATE(created_at))
		FROM token_usage
		WHERE user_id = ? AND created_at >= ? AND created_at < ?
	`, userID, startDate, endDate).Scan(&daysActive).Error
	if err != nil {
		return nil, fmt.Errorf("get days active: %w", err)
	}

	// Get global rank
	var globalRank int
	var rankQuery string
	rankArgs := []interface{}{startDate, endDate}
	if internalOnly {
		internalFilter, internalArgs := internalUserPredicate(internalEmailDomains())
		rankArgs = append(rankArgs, internalArgs...)
		rankQuery = `
			WITH user_totals AS (
				SELECT
					tu.user_id,
					SUM(tu.total_tokens) as total_tokens,
					ROW_NUMBER() OVER (ORDER BY SUM(tu.total_tokens) DESC) as rank
				FROM token_usage tu
				JOIN users u ON CAST(tu.user_id AS BIGINT) = u.id
				LEFT JOIN invite_requests ir ON LOWER(u.email) = LOWER(ir.email)
				WHERE tu.created_at >= ? AND tu.created_at < ?
				` + internalFilter + `
				GROUP BY tu.user_id
			)
			SELECT COALESCE(rank, 0) FROM user_totals WHERE user_id = ?
		`
	} else {
		rankQuery = `
			WITH user_totals AS (
				SELECT
					user_id,
					SUM(total_tokens) as total_tokens,
					ROW_NUMBER() OVER (ORDER BY SUM(total_tokens) DESC) as rank
				FROM token_usage
				WHERE created_at >= ? AND created_at < ?
				GROUP BY user_id
			)
			SELECT COALESCE(rank, 0) FROM user_totals WHERE user_id = ?
		`
	}
	err = r.db.WithContext(ctx).Raw(rankQuery, append(rankArgs, userID)...).Scan(&globalRank).Error
	if err != nil {
		return nil, fmt.Errorf("get global rank: %w", err)
	}

	// Get most used model
	var mostUsedModel string
	err = r.db.WithContext(ctx).Raw(`
		SELECT model
		FROM token_usage
		WHERE user_id = ? AND created_at >= ? AND created_at < ?
		GROUP BY model
		ORDER BY SUM(total_tokens) DESC
		LIMIT 1
	`, userID, startDate, endDate).Scan(&mostUsedModel).Error
	if err != nil {
		// Ignore error, model is optional
		mostUsedModel = ""
	}

	// Get daily usage for chart
	type dailyRow struct {
		Date         time.Time `gorm:"column:date"`
		TotalTokens  int64     `gorm:"column:total_tokens"`
		RequestCount int64     `gorm:"column:request_count"`
	}
	var dailyRows []dailyRow
	err = r.db.WithContext(ctx).Raw(`
		SELECT
			DATE(created_at) as date,
			SUM(total_tokens) as total_tokens,
			COUNT(*) as request_count
		FROM token_usage
		WHERE user_id = ? AND created_at >= ? AND created_at < ?
		GROUP BY DATE(created_at)
		ORDER BY date ASC
	`, userID, startDate, endDate).Scan(&dailyRows).Error
	if err != nil {
		return nil, fmt.Errorf("get daily usage: %w", err)
	}

	dailyUsage := make([]tokenusage.DailyUsageDetail, len(dailyRows))
	var peakUsageDay *tokenusage.DailyUsageDetail
	var maxTokens int64
	for i, row := range dailyRows {
		dailyUsage[i] = tokenusage.DailyUsageDetail{
			Date:         row.Date,
			TotalTokens:  row.TotalTokens,
			RequestCount: row.RequestCount,
		}
		if row.TotalTokens > maxTokens {
			maxTokens = row.TotalTokens
			peakUsageDay = &dailyUsage[i]
		}
	}

	// Get usage by model
	var byModel []tokenusage.UsageSummary
	err = r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			model,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("model").
		Order("total_tokens DESC").
		Scan(&byModel).Error
	if err != nil {
		return nil, fmt.Errorf("get usage by model: %w", err)
	}

	// Get usage by provider
	var byProvider []tokenusage.UsageSummary
	err = r.db.WithContext(ctx).
		Model(&tokenusage.TokenUsage{}).
		Select(`
			provider,
			SUM(prompt_tokens) as total_prompt_tokens,
			SUM(completion_tokens) as total_completion_tokens,
			SUM(total_tokens) as total_tokens,
			SUM(estimated_cost_usd) as estimated_cost_usd,
			COUNT(*) as request_count
		`).
		Where("user_id = ? AND created_at >= ? AND created_at < ?", userID, startDate, endDate).
		Group("provider").
		Order("total_tokens DESC").
		Scan(&byProvider).Error
	if err != nil {
		return nil, fmt.Errorf("get usage by provider: %w", err)
	}

	// Calculate daily average tokens
	var dailyAvgTokens float64
	if daysActive > 0 {
		dailyAvgTokens = float64(usage.TotalTokens) / float64(daysActive)
	}

	return &tokenusage.UserUsageDetailEnhanced{
		UserID:                userID,
		TotalPromptTokens:     usage.TotalPromptTokens,
		TotalCompletionTokens: usage.TotalCompletionTokens,
		TotalTokens:           usage.TotalTokens,
		RequestCount:          usage.RequestCount,
		DaysActive:            daysActive,
		GlobalRank:            globalRank,
		DailyAvgTokens:        dailyAvgTokens,
		PeakUsageDay:          peakUsageDay,
		MostUsedModel:         mostUsedModel,
		LastUpdated:           time.Now(),
		ByModel:               byModel,
		ByProvider:            byProvider,
		DailyUsage:            dailyUsage,
	}, nil
}

// Omit an absent optional presence flag, leaving the database default NULL.
// This also keeps older producer/schema fixtures compatible with unknown flags.
func (r *TokenUsageGormRepository) usageInsert(ctx context.Context, usage *tokenusage.TokenUsage) *gorm.DB {
	db := r.conn(ctx)
	if usage != nil && usage.UsageReported == nil {
		db = db.Omit("UsageReported")
	}
	return db
}
