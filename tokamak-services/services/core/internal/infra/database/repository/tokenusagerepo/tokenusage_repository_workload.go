package tokenusagerepo

import (
	"context"
	"fmt"
	"strings"

	"tokamak/core/internal/domain/tokenusage"
)

// Breakdown and grouped series by a FACT-TABLE dimension: workload class
// and agent identity.
//
// Both live on token_usage only: the rollups' eight-column keys are frozen and
// their writer is mirrored by a fold trigger, so a new rollup dimension is not
// a column but a migration project. The fact table answers the question for
// the windows people ask about, the way reliability and cost to serve already
// do. Both functions produce the same row shapes as their rollup-backed
// siblings so the analytics workspace renders them with the same components.

const (
	workloadClassKeyExpr = "COALESCE(workload_class, '')"
	agentKeyExpr         = "COALESCE(agent_id, '')"
	// tagKeyExpr reads the lateral unnest in tagFactFrom: one row per tag, and
	// one NULL row for an untagged request so it still counts.
	tagKeyExpr  = "COALESCE(usage_tag.tag, '')"
	tagFactFrom = "token_usage r LEFT JOIN LATERAL unnest(r.tags) AS usage_tag(tag) ON true"
	plainFrom   = "token_usage r"
)

// factDimensionFrom is the FROM clause a fact-table dimension reads; only tags
// need the lateral unnest.
func factDimensionFrom(by tokenusage.BreakdownDimension) string {
	if by == tokenusage.BreakdownTag {
		return tagFactFrom
	}
	return plainFrom
}

// factDimensionKeyExpr maps a fact-table dimension to the SQL expression that
// yields the row's Key. Every value is a literal from this switch, never
// caller input, so interpolating it into SQL is safe.
func factDimensionKeyExpr(by tokenusage.BreakdownDimension) (string, bool) {
	switch by {
	case tokenusage.BreakdownWorkloadClass:
		return workloadClassKeyExpr, true
	case tokenusage.BreakdownAgent:
		return agentKeyExpr, true
	case tokenusage.BreakdownTag:
		return tagKeyExpr, true
	default:
		// only the fact-table dimensions are supported here
	}
	return "", false
}

// rawScopeSQL is applyRawScope as a WHERE fragment for Raw queries, with the
// same NULL semantics (an organization or team of 0 means "unattributed",
// which on the fact table is NULL).
func rawScopeSQL(scope tokenusage.AnalyticsScope, alias string) (string, []interface{}) {
	col := func(name string) string {
		if alias == "" {
			return name
		}
		return alias + "." + name
	}
	var parts []string
	var args []interface{}
	if scope.UserID != "" {
		parts = append(parts, col("user_id")+" = ?")
		args = append(args, scope.UserID)
	}
	if scope.OrganizationID != nil {
		if *scope.OrganizationID == 0 {
			parts = append(parts, col("organization_id")+" IS NULL")
		} else {
			parts = append(parts, col("organization_id")+" = ?")
			args = append(args, *scope.OrganizationID)
		}
	}
	if len(scope.TeamIDs) > 0 {
		parts = append(parts, col("team_id")+" IN ?")
		args = append(args, scope.TeamIDs)
	} else if scope.TeamID != nil {
		if *scope.TeamID == 0 {
			parts = append(parts, col("team_id")+" IS NULL")
		} else {
			parts = append(parts, col("team_id")+" = ?")
			args = append(args, *scope.TeamID)
		}
	}
	switch scope.APIKeyID {
	case "":
	case tokenusage.KeyFilterUnattributed:
		parts = append(parts, col("api_key_id")+" IS NULL")
	default:
		parts = append(parts, col("api_key_id")+" = ?")
		args = append(args, scope.APIKeyID)
	}
	switch scope.AgentID {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		parts = append(parts, col("agent_id")+" IS NULL")
	default:
		parts = append(parts, col("agent_id")+" = ?")
		args = append(args, scope.AgentID)
	}
	switch scope.Tag {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		parts = append(parts, col("tags")+" IS NULL")
	default:
		parts = append(parts, tagContainsSQL(col("tags")))
		args = append(args, scope.Tag)
	}
	if scope.Model != "" {
		parts = append(parts, "LOWER("+col("model")+") = ?")
		args = append(args, strings.ToLower(scope.Model))
	}
	if scope.Provider != "" {
		parts = append(parts, col("provider")+" = ?")
		args = append(args, scope.Provider)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(parts, " AND "), args
}

func (r *TokenUsageGormRepository) factDimensionBreakdown(ctx context.Context, q tokenusage.AnalyticsQuery, by tokenusage.BreakdownDimension, sort tokenusage.BreakdownSort, limit, offset int) ([]tokenusage.BreakdownRow, int64, error) {
	keyExpr, ok := factDimensionKeyExpr(by)
	if !ok {
		return nil, 0, fmt.Errorf("unsupported fact-table dimension %q", by)
	}
	scopeClause, scopeArgs := rawScopeSQL(q.Scope, "r")
	timeClause := "r.created_at >= ? AND r.created_at < ?"
	baseArgs := append([]interface{}{q.StartDate, q.EndDate}, scopeArgs...)

	var total int64
	from := factDimensionFrom(by)
	countSQL := fmt.Sprintf(`SELECT COUNT(DISTINCT %s) FROM %s WHERE %s%s`, keyExpr, from, timeClause, scopeClause)
	if err := r.db.WithContext(ctx).Raw(countSQL, baseArgs...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []tokenusage.BreakdownRow
	pageSQL := fmt.Sprintf(`
		SELECT
			%s AS key,
			'' AS label,
			COUNT(*) AS request_count,
			COALESCE(SUM(r.prompt_tokens), 0) AS total_prompt_tokens,
			COALESCE(SUM(r.completion_tokens), 0) AS total_completion_tokens,
			COALESCE(SUM(r.total_tokens), 0) AS total_tokens,
			COALESCE(SUM(r.estimated_cost_usd), 0) AS estimated_cost_usd,
			MAX(r.created_at) AS last_active_at
		FROM %s
		WHERE %s%s
		GROUP BY 1
		ORDER BY %s, key ASC
		LIMIT ? OFFSET ?`, keyExpr, from, timeClause, scopeClause, breakdownOrder(sort))
	pageArgs := append(append([]interface{}{}, baseArgs...), limit, offset)
	if err := r.db.WithContext(ctx).Raw(pageSQL, pageArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	for i := range rows {
		rows[i].Key = normalizeBreakdownKey(by, rows[i].Key)
	}
	return rows, total, nil
}

func (r *TokenUsageGormRepository) factDimensionGroupedSeries(ctx context.Context, q tokenusage.AnalyticsQuery, g tokenusage.ActivityGranularity, by tokenusage.BreakdownDimension, top int) ([]tokenusage.GroupedSeriesPoint, error) {
	keyExpr, ok := factDimensionKeyExpr(by)
	if !ok {
		return nil, fmt.Errorf("unsupported fact-table dimension %q", by)
	}
	scopeClause, scopeArgs := rawScopeSQL(q.Scope, "r")
	timeClause := "r.created_at >= ? AND r.created_at < ?"
	windowArgs := append([]interface{}{q.StartDate, q.EndDate}, scopeArgs...)
	args := append(append([]interface{}{}, windowArgs...), top)
	args = append(args, windowArgs...)
	bucket := strings.ReplaceAll(rawBucketExpr(g), "created_at", "r.created_at")
	from := factDimensionFrom(by)
	sql := fmt.Sprintf(`
		WITH top_groups AS (
			SELECT %s AS k
			FROM %s
			WHERE %s%s
			GROUP BY 1
			ORDER BY SUM(r.total_tokens) DESC, k ASC
			LIMIT ?
		)
		SELECT
			%s AS bucket_time,
			%s AS key,
			COALESCE(SUM(r.prompt_tokens), 0) AS total_prompt_tokens,
			COALESCE(SUM(r.completion_tokens), 0) AS total_completion_tokens,
			COALESCE(SUM(r.total_tokens), 0) AS total_tokens,
			COUNT(*) AS request_count,
			COALESCE(SUM(r.estimated_cost_usd), 0) AS estimated_cost_usd
		FROM %s
		JOIN top_groups tg ON tg.k = %s
		WHERE %s%s
		GROUP BY 1, 2
		ORDER BY 1 ASC, 2 ASC`,
		keyExpr, from, timeClause, scopeClause,
		bucket, keyExpr, from, keyExpr, timeClause, scopeClause)
	var points []tokenusage.GroupedSeriesPoint
	if err := r.db.WithContext(ctx).Raw(sql, args...).Scan(&points).Error; err != nil {
		return nil, err
	}
	for i := range points {
		points[i].Key = normalizeBreakdownKey(by, points[i].Key)
	}
	return points, nil
}
