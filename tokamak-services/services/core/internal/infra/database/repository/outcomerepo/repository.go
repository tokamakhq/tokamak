// Package outcomerepo persists usage_outcomes and reads the
// fact table for attribution.
package outcomerepo

import (
	"context"
	"strconv"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/tokenusage"
)

// Repository is the gorm implementation of outcome.Repository.
type Repository struct {
	db *gorm.DB
}

// NewRepository wires the repository.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

var _ outcome.Repository = (*Repository)(nil)

// ListByReporter lists the reporter's own rows: by key when the reporter is a
// key, else by user.
func (r *Repository) ListByReporter(ctx context.Context, actor outcome.Actor, q outcome.ListQuery) ([]outcome.Outcome, int64, error) {
	base := r.db.WithContext(ctx).Model(&outcome.Outcome{}).
		Where("organization_id = ?", actor.OrganizationID).
		Where("occurred_at >= ? AND occurred_at < ?", q.Start, q.End)
	switch {
	case actor.APIKeyID != "":
		base = base.Where("api_key_id = ?", actor.APIKeyID)
	case actor.UserID > 0:
		base = base.Where("user_id = ?", actor.UserID)
	default:
		return []outcome.Outcome{}, 0, nil
	}
	if q.Kind != "" {
		base = base.Where("kind = ?", q.Kind)
	}
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []outcome.Outcome
	if err := base.Order("occurred_at DESC, id DESC").Limit(q.Limit).Offset(q.Offset).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

type attributedRow struct {
	Cost     decimal.Decimal
	Tokens   int64
	Requests int64
}

func (a attributedRow) out() outcome.Attributed {
	return outcome.Attributed{CostUSD: a.Cost, Tokens: a.Tokens, Requests: a.Requests}
}

// AttributeExecutions sums the fact table over the named executions. The time
// bounds are what let the partitioned table prune; the organization is what
// keeps a foreign execution id from counting.
func (r *Repository) AttributeExecutions(ctx context.Context, orgID int64, executionIDs []string, since, until time.Time) (outcome.Attributed, error) {
	if len(executionIDs) == 0 {
		return outcome.Attributed{}, nil
	}
	var row attributedRow
	err := r.db.WithContext(ctx).Raw(`
SELECT coalesce(sum(estimated_cost_usd), 0) AS cost,
       coalesce(sum(total_tokens), 0)       AS tokens,
       count(*)                             AS requests
  FROM token_usage
 WHERE organization_id = ?
   AND created_at >= ? AND created_at < ?
   AND execution_id = ANY(?::uuid[])`,
		orgID, since, until, pq.Array(executionIDs)).Scan(&row).Error
	if err != nil {
		return outcome.Attributed{}, err
	}
	return row.out(), nil
}

// AttributeWindow sums the reporter's own usage in [start, end).
func (r *Repository) AttributeWindow(ctx context.Context, actor outcome.Actor, start, end time.Time) (outcome.Attributed, error) {
	q := r.db.WithContext(ctx).Table("token_usage").
		Select("coalesce(sum(estimated_cost_usd), 0) AS cost, coalesce(sum(total_tokens), 0) AS tokens, count(*) AS requests").
		Where("organization_id = ?", actor.OrganizationID).
		Where("created_at >= ? AND created_at < ?", start, end)
	switch {
	case actor.APIKeyID != "":
		q = q.Where("api_key_id = ?", actor.APIKeyID)
	case actor.UserID > 0:
		q = q.Where("user_id = ?", strconv.FormatInt(actor.UserID, 10))
	default:
		return outcome.Attributed{}, nil
	}
	var row attributedRow
	if err := q.Scan(&row).Error; err != nil {
		return outcome.Attributed{}, err
	}
	return row.out(), nil
}

// scopeSQL is the analytics scope as a WHERE fragment on usage_outcomes,
// prefixed with alias when given. Model and provider are refused upstream
// (an outcome has neither); the other filters map onto the reporter columns.
func scopeSQL(scope tokenusage.AnalyticsScope, alias string, start, end time.Time) (string, []interface{}) {
	col := func(c string) string {
		if alias == "" {
			return c
		}
		return alias + "." + c
	}
	clause := col("occurred_at") + " >= ? AND " + col("occurred_at") + " <= ?"
	args := []interface{}{start, end}
	if scope.UserID != "" {
		if id, err := strconv.ParseInt(scope.UserID, 10, 64); err == nil {
			clause += " AND " + col("user_id") + " = ?"
			args = append(args, id)
		} else {
			clause += " AND false"
		}
	}
	if scope.OrganizationID != nil {
		clause += " AND " + col("organization_id") + " = ?"
		args = append(args, *scope.OrganizationID)
	}
	if len(scope.TeamIDs) > 0 {
		clause += " AND " + col("team_id") + " IN ?"
		args = append(args, scope.TeamIDs)
	} else if scope.TeamID != nil {
		if *scope.TeamID == 0 {
			clause += " AND " + col("team_id") + " IS NULL"
		} else {
			clause += " AND " + col("team_id") + " = ?"
			args = append(args, *scope.TeamID)
		}
	}
	switch scope.APIKeyID {
	case "":
	case tokenusage.KeyFilterUnattributed:
		clause += " AND " + col("api_key_id") + " IS NULL"
	default:
		clause += " AND " + col("api_key_id") + " = ?"
		args = append(args, scope.APIKeyID)
	}
	return clause, args
}

// metricNum reads one numeric metric from the jsonb, 0 when absent or not a
// number — a bypassing writer could store a string, and a sum must not fail.
func metricNum(key string) string {
	return "CASE WHEN jsonb_typeof(metrics -> '" + key + "') = 'number' THEN (metrics ->> '" + key + "')::numeric ELSE 0 END"
}

type groupRow struct {
	Key               string
	Count             int64
	AttributedCostUSD decimal.Decimal
	AttributedTokens  int64
	LinesChanged      float64
}

func toGroups(rows []groupRow) []outcome.GroupRow {
	out := make([]outcome.GroupRow, 0, len(rows))
	for _, g := range rows {
		out = append(out, outcome.GroupRow{
			Key: g.Key, Count: g.Count, AttributedCostUSD: g.AttributedCostUSD,
			AttributedTokens: g.AttributedTokens, LinesChanged: g.LinesChanged,
		})
	}
	return out
}

// Aggregate reads the scope's outcomes: totals, by kind, by workload class,
// and the sum of every numeric metric.
func (r *Repository) Aggregate(ctx context.Context, scope tokenusage.AnalyticsScope, start, end time.Time) (outcome.Aggregate, error) {
	where, args := scopeSQL(scope, "", start, end)
	db := r.db.WithContext(ctx)

	var totals struct {
		Count      int64
		Cost       decimal.Decimal
		Tokens     int64
		Requests   int64
		Attributed int64
	}
	if err := db.Raw(`
SELECT count(*)                                              AS count,
       coalesce(sum(attributed_cost_usd) FILTER (WHERE attribution_state IN ('complete','pending')), 0)                 AS cost,
       coalesce(sum(attributed_tokens) FILTER (WHERE attribution_state IN ('complete','pending')), 0)                   AS tokens,
       coalesce(sum(attributed_requests) FILTER (WHERE attribution_state IN ('complete','pending')), 0)                 AS requests,
       count(*) FILTER (WHERE attribution_state IN ('complete','pending'))         AS attributed
  FROM usage_outcomes
 WHERE `+where, args...).Scan(&totals).Error; err != nil {
		return outcome.Aggregate{}, err
	}

	lines := "coalesce(sum(" + metricNum("loc_added") + " + " + metricNum("loc_deleted") + "), 0)"
	groupSelect := `count(*) AS count, coalesce(sum(attributed_cost_usd) FILTER (WHERE attribution_state IN ('complete','pending')), 0) AS attributed_cost_usd,
       coalesce(sum(attributed_tokens) FILTER (WHERE attribution_state IN ('complete','pending')), 0) AS attributed_tokens, ` + lines + ` AS lines_changed`

	var byKind []groupRow
	if err := db.Raw(`SELECT kind AS key, `+groupSelect+` FROM usage_outcomes WHERE `+where+` GROUP BY kind`, args...).
		Scan(&byKind).Error; err != nil {
		return outcome.Aggregate{}, err
	}
	var byClass []groupRow
	if err := db.Raw(`SELECT workload_class AS key, `+groupSelect+` FROM usage_outcomes WHERE `+where+
		` AND workload_class IS NOT NULL GROUP BY workload_class`, args...).
		Scan(&byClass).Error; err != nil {
		return outcome.Aggregate{}, err
	}

	owhere, oargs := scopeSQL(scope, "o", start, end)
	var metricRows []struct {
		Key   string
		Total float64
	}
	if err := db.Raw(`
SELECT e.key AS key, sum((e.value)::text::numeric) AS total
  FROM usage_outcomes o, jsonb_each(o.metrics) e
 WHERE `+owhere+`
   AND jsonb_typeof(e.value) = 'number'
 GROUP BY e.key`, oargs...).Scan(&metricRows).Error; err != nil {
		return outcome.Aggregate{}, err
	}
	metrics := make(map[string]float64, len(metricRows))
	for _, m := range metricRows {
		metrics[m.Key] = m.Total
	}

	return outcome.Aggregate{
		Count:              totals.Count,
		AttributedCostUSD:  totals.Cost,
		AttributedTokens:   totals.Tokens,
		AttributedRequests: totals.Requests,
		Attributed:         totals.Attributed,
		ByKind:             toGroups(byKind),
		ByWorkloadClass:    toGroups(byClass),
		Metrics:            metrics,
	}, nil
}

// Recent lists the newest outcomes in the scope and window.
func (r *Repository) Recent(ctx context.Context, scope tokenusage.AnalyticsScope, start, end time.Time, limit int) ([]outcome.Outcome, error) {
	where, args := scopeSQL(scope, "", start, end)
	var rows []outcome.Outcome
	err := r.db.WithContext(ctx).Model(&outcome.Outcome{}).
		Where(where, args...).
		Order("occurred_at DESC, id DESC").
		Limit(limit).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}
