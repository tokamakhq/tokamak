package tokenusagerepo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/tokenusage"
)

// Analytics A10 — the scope-generic query family. Two predicate builders
// spell the scope once for each table shape (the rollups store sentinels for
// "unattributed"; the raw fact table stores NULL), and every reader below
// goes through one of them so a level can never be half-applied.

// applyRollupScope adds the scope's predicates against a rollup table
// (token_usage_5min / token_usage_daily), whose dimension columns are NOT
// NULL with sentinels: organization_id 0, team_id 0, api_key_id all-zeros.
func applyRollupScope(q *gorm.DB, scope tokenusage.AnalyticsScope) *gorm.DB {
	if scope.UserID != "" {
		q = q.Where("user_id = ?", scope.UserID)
	}
	if scope.OrganizationID != nil {
		q = q.Where("organization_id = ?", *scope.OrganizationID)
	}
	if len(scope.TeamIDs) > 0 {
		q = q.Where("team_id IN ?", scope.TeamIDs)
	} else if scope.TeamID != nil {
		q = q.Where("team_id = ?", *scope.TeamID)
	}
	switch scope.APIKeyID {
	case "":
	case tokenusage.KeyFilterUnattributed:
		q = q.Where("api_key_id = ?", tokenusage.UnattributedKeySentinel)
	default:
		q = q.Where("api_key_id = ?", scope.APIKeyID)
	}
	// agent_id is not a rollup column: a scope carrying it is only ever
	// answered from rawRollup, whose projection spells the sentinel ''. The
	// source selectors (sourceForWindow / sourceForSeries) guarantee that.
	switch scope.AgentID {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		q = q.Where("agent_id = ''")
	default:
		q = q.Where("agent_id = ?", scope.AgentID)
	}
	// tags, like agent_id, exists only on rawRollup's projection, which keeps
	// the fact table's text[] (NULL when untagged).
	switch scope.Tag {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		q = q.Where("tags IS NULL")
	default:
		q = q.Where(tagContainsSQL("tags"), scope.Tag)
	}
	if scope.Model != "" {
		q = q.Where("model = ?", scope.Model)
	}
	if scope.Provider != "" {
		q = q.Where("provider = ?", scope.Provider)
	}
	return q
}

// tagContainsSQL is the one-tag predicate on a text[] tags column. It is
// spelled as containment, not `? = ANY(tags)`, so a GIN index on the column
// (none today; see the schema) could serve it.
func tagContainsSQL(col string) string {
	return col + " @> ARRAY[?]::text[]"
}

// applyRawScope adds the scope's predicates against token_usage, where an
// unattributed dimension is NULL rather than a sentinel.
func applyRawScope(q *gorm.DB, scope tokenusage.AnalyticsScope) *gorm.DB {
	if scope.UserID != "" {
		q = q.Where("user_id = ?", scope.UserID)
	}
	if scope.OrganizationID != nil {
		if *scope.OrganizationID == 0 {
			q = q.Where("organization_id IS NULL")
		} else {
			q = q.Where("organization_id = ?", *scope.OrganizationID)
		}
	}
	if len(scope.TeamIDs) > 0 {
		q = q.Where("team_id IN ?", scope.TeamIDs)
	} else if scope.TeamID != nil {
		if *scope.TeamID == 0 {
			q = q.Where("team_id IS NULL")
		} else {
			q = q.Where("team_id = ?", *scope.TeamID)
		}
	}
	switch scope.APIKeyID {
	case "":
	case tokenusage.KeyFilterUnattributed:
		q = q.Where("api_key_id IS NULL")
	default:
		q = q.Where("api_key_id = ?", scope.APIKeyID)
	}
	switch scope.AgentID {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		q = q.Where("agent_id IS NULL")
	default:
		q = q.Where("agent_id = ?", scope.AgentID)
	}
	switch scope.Tag {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		q = q.Where("tags IS NULL")
	default:
		q = q.Where(tagContainsSQL("tags"), scope.Tag)
	}
	if scope.Model != "" {
		q = q.Where("model = ?", scope.Model)
	}
	if scope.Provider != "" {
		q = q.Where("provider = ?", scope.Provider)
	}
	return q
}

// rollupSource is the rollup table a window is best answered from, with the
// column that carries its time.
type rollupSource struct {
	model   interface{}
	table   string
	timeCol string
}

var (
	rollup5Min  = rollupSource{model: &tokenusage.TokenUsage5Min{}, table: "token_usage_5min", timeCol: "bucket_time"}
	rollupDaily = rollupSource{model: &tokenusage.TokenUsageDaily{}, table: "token_usage_daily", timeCol: "usage_date"}
)

// Complete UTC days use daily rollups, complete five-minute ranges use five-minute
// rollups, and partial buckets use exact raw facts with the same scope predicates.
func rollupForWindow(start, end time.Time) rollupSource {
	if tokenusage.DayAligned(start, end) {
		return rollupDaily
	}
	if start.Equal(start.Truncate(5*time.Minute)) && end.Equal(end.Truncate(5*time.Minute)) {
		return rollup5Min
	}
	return edgeRollup(start, end)
}

// timeBounds selects exact half-open bounds. A raw projection is used when
// a window cannot be represented by complete rollup buckets.
func timeBounds(src rollupSource, alias string, start, end time.Time) (string, []interface{}) {
	col := src.timeCol
	if alias != "" {
		col = alias + "." + col
	}
	return col + " >= ? AND " + col + " < ?", []interface{}{start.UTC(), end.UTC()}
}

// Series use the same exact window as totals; only the output bucket size changes.
func rollupForSeries(g tokenusage.ActivityGranularity, start, end time.Time) rollupSource {
	if g == tokenusage.ActivityDay && tokenusage.DayAligned(start, end) {
		return rollupDaily
	}
	if start.Equal(start.Truncate(5*time.Minute)) && end.Equal(end.Truncate(5*time.Minute)) {
		return rollup5Min
	}
	return edgeRollup(start, end)
}

// sourceForWindow is rollupForWindow with the scope in hand: a predicate the
// rollups cannot express (the agent identity) is answered from the
// fact-table projection, which carries the same shape and the same exact
// predicates, so an agent's totals reconcile with the unfiltered rollup
// figures they are a part of.
func sourceForWindow(scope tokenusage.AnalyticsScope, start, end time.Time) rollupSource {
	if scope.ReadsFactTable() {
		return rawRollup
	}
	return rollupForWindow(start, end)
}

// sourceForSeries is rollupForSeries with the scope in hand; see sourceForWindow.
func sourceForSeries(scope tokenusage.AnalyticsScope, g tokenusage.ActivityGranularity, start, end time.Time) rollupSource {
	if scope.ReadsFactTable() {
		return rawRollup
	}
	return rollupForSeries(g, start, end)
}

// bucketExpr is the SQL that buckets a rollup row's time at a granularity.
// The daily table's usage_date is already day-grained; the 5-minute table's
// bucket_time is truncated to the requested grain (including day, for the
// non-aligned series above). An empty alias reads the bare column, which the
// gorm-built readers need.
func bucketExpr(src rollupSource, alias string, g tokenusage.ActivityGranularity) string {
	col := src.timeCol
	if alias != "" {
		col = alias + "." + col
	}
	if src.table == rollupDaily.table {
		return col
	}
	if src.timeCol == "created_at" {
		return strings.ReplaceAll(rawBucketExpr(g), "created_at", col)
	}
	switch g {
	case tokenusage.ActivityDay:
		return fmt.Sprintf("date_trunc('day', %s, 'UTC')", col)
	case tokenusage.ActivityHour:
		return fmt.Sprintf("date_trunc('hour', %s, 'UTC')", col)
	default:
		return col
	}
}

// rawBucketExpr buckets token_usage.created_at at a granularity; the
// 5-minute form mirrors the batch writer's bucketing exactly.
func rawBucketExpr(g tokenusage.ActivityGranularity) string {
	switch g {
	case tokenusage.ActivityDay:
		return "date_trunc('day', created_at, 'UTC')"
	case tokenusage.ActivityHour:
		return "date_trunc('hour', created_at, 'UTC')"
	default:
		return "date_trunc('hour', created_at, 'UTC') + (floor(extract(minute FROM created_at AT TIME ZONE 'UTC') / 5) * interval '5 minutes')"
	}
}

// GetAnalyticsTotals implements tokenusage.Repository from the rollups.
func (r *TokenUsageGormRepository) GetAnalyticsTotals(ctx context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsTotals, error) {
	src := sourceForWindow(q.Scope, q.StartDate, q.EndDate)
	where, args := timeBounds(src, "", q.StartDate, q.EndDate)
	var totals tokenusage.AnalyticsTotals
	db := r.db.WithContext(ctx).Table(src.table+" AS usage_source").
		Select(`
			COALESCE(SUM(request_count), 0) AS request_count,
			COALESCE(SUM(total_prompt_tokens), 0) AS total_prompt_tokens,
			COALESCE(SUM(total_completion_tokens), 0) AS total_completion_tokens,
			COALESCE(SUM(total_tokens), 0) AS total_tokens,
			COALESCE(SUM(estimated_cost_usd), 0) AS estimated_cost_usd,
			COUNT(DISTINCT user_id) FILTER (WHERE agents.uid IS NULL) AS active_users,
			COUNT(DISTINCT user_id) FILTER (WHERE agents.uid IS NOT NULL) AS active_agents,
			COUNT(DISTINCT api_key_id) FILTER (WHERE api_key_id <> ?) AS active_keys,
			COUNT(DISTINCT model) AS active_models`, tokenusage.UnattributedKeySentinel).
		// Agents are counted apart from people. The agent set is small, so
		// this is a hash join against a handful of ids, not a lookup per row.
		Joins("LEFT JOIN (SELECT id::text AS uid FROM users WHERE auth_provider = 'service_account') agents ON agents.uid = usage_source.user_id").
		Where(where, args...)
	db = applyRollupScope(db, q.Scope)
	err := db.Scan(&totals).Error
	return totals, err
}

// breakdownColumn maps a dimension to its rollup column, the expression
// that yields the row's Key, and the label join when core owns the entity.
// Every value here is a literal from this switch, never caller input, so
// interpolating it into SQL is safe.
func breakdownColumn(by tokenusage.BreakdownDimension) (groupCol, keyExpr, labelExpr, join string, ok bool) {
	switch by {
	case tokenusage.BreakdownModel:
		return "r.model", "r.model", "''", "", true
	case tokenusage.BreakdownProvider:
		return "r.provider", "r.provider", "''", "", true
	case tokenusage.BreakdownAPIKey:
		return "r.api_key_id", "r.api_key_id::text", "''", "", true
	case tokenusage.BreakdownUser:
		// The group key fixes one user per group, so MAX() is only the
		// aggregate Postgres requires for a column outside GROUP BY. An
		// organization's agent has no email; its backing
		// principal carries the agent's name (mirrored from the delegation)
		// and the row is marked by principalKindExpr, so it never reads as
		// a person.
		return "r.user_id", "r.user_id", "COALESCE(NULLIF(MAX(u.email), ''), MAX(CASE WHEN u.auth_provider = 'service_account' THEN u.name END), '')",
			"LEFT JOIN users u ON u.id = CAST(r.user_id AS BIGINT)", true
	case tokenusage.BreakdownTeam:
		return "r.team_id", "r.team_id::text", "COALESCE(MAX(t.name), '')",
			"LEFT JOIN teams t ON t.id = r.team_id", true
	case tokenusage.BreakdownOrganization:
		return "r.organization_id", "r.organization_id::text", "COALESCE(MAX(o.name), '')",
			"LEFT JOIN organizations o ON o.id = r.organization_id", true
	default:
		// dimensions without a rollup column are unsupported
	}
	return "", "", "", "", false
}

// principalKindExpr marks a member row whose principal is an organization's
// agent rather than a person: "agent", else "". Only the user
// dimension joins users; every other dimension has no principal.
func principalKindExpr(by tokenusage.BreakdownDimension) string {
	if by == tokenusage.BreakdownUser {
		return "CASE WHEN BOOL_OR(u.auth_provider = 'service_account') THEN '" + tokenusage.PrincipalKindAgent + "' ELSE '' END"
	}
	return "''"
}

// normalizeBreakdownKey folds the rollup sentinels into the caller-facing
// "none" so a row's Key round-trips as a filter value.
func normalizeBreakdownKey(by tokenusage.BreakdownDimension, key string) string {
	switch by {
	case tokenusage.BreakdownAPIKey:
		if key == tokenusage.UnattributedKeySentinel {
			return tokenusage.UnattributedBreakdownKey
		}
	case tokenusage.BreakdownTeam, tokenusage.BreakdownOrganization:
		if key == "0" {
			return tokenusage.UnattributedBreakdownKey
		}
	case tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownAgent, tokenusage.BreakdownTag:
		if key == "" {
			return tokenusage.UnattributedBreakdownKey
		}
	default:
		// the remaining dimensions keep their key unchanged
	}
	return key
}

func breakdownOrder(sort tokenusage.BreakdownSort) string {
	switch sort {
	case tokenusage.BreakdownSortCost:
		return "estimated_cost_usd DESC"
	case tokenusage.BreakdownSortRequests:
		return "request_count DESC"
	default:
		return "total_tokens DESC"
	}
}

// scopeSQL renders the scope as a raw WHERE fragment for the hand-written
// queries below (grouped series and breakdown need joins and CTEs gorm's
// builder does not express cleanly). Column names are prefixed for the
// aliased rollup table.
func rollupScopeSQL(scope tokenusage.AnalyticsScope, alias string) (string, []interface{}) {
	clause := ""
	var args []interface{}
	add := func(cond string, v interface{}) {
		clause += " AND " + alias + "." + cond
		args = append(args, v)
	}
	if scope.UserID != "" {
		add("user_id = ?", scope.UserID)
	}
	if scope.OrganizationID != nil {
		add("organization_id = ?", *scope.OrganizationID)
	}
	if len(scope.TeamIDs) > 0 {
		add("team_id IN ?", scope.TeamIDs)
	} else if scope.TeamID != nil {
		add("team_id = ?", *scope.TeamID)
	}
	switch scope.APIKeyID {
	case "":
	case tokenusage.KeyFilterUnattributed:
		add("api_key_id = ?", tokenusage.UnattributedKeySentinel)
	default:
		add("api_key_id = ?", scope.APIKeyID)
	}
	// Only reachable on rawRollup (see applyRollupScope), where the projection
	// spells "no agent" as ''.
	switch scope.AgentID {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		add("agent_id = ?", "")
	default:
		add("agent_id = ?", scope.AgentID)
	}
	switch scope.Tag {
	case "":
	case tokenusage.UnattributedBreakdownKey:
		clause += " AND " + alias + ".tags IS NULL"
	default:
		add(tagContainsSQL("tags"), scope.Tag)
	}
	if scope.Model != "" {
		add("model = ?", scope.Model)
	}
	if scope.Provider != "" {
		add("provider = ?", scope.Provider)
	}
	return clause, args
}

// GetAnalyticsBreakdown implements tokenusage.Repository from the rollups:
// one page of groups plus the distinct-key total for pagination.
func (r *TokenUsageGormRepository) GetAnalyticsBreakdown(ctx context.Context, q tokenusage.AnalyticsQuery, by tokenusage.BreakdownDimension, sort tokenusage.BreakdownSort, limit, offset int) ([]tokenusage.BreakdownRow, int64, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if by.ReadsFactTable() {
		return r.factDimensionBreakdown(ctx, q, by, sort, limit, offset)
	}
	groupCol, keyExpr, labelExpr, join, ok := breakdownColumn(by)
	if !ok {
		return nil, 0, fmt.Errorf("unsupported breakdown dimension %q", by)
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	src := sourceForWindow(q.Scope, q.StartDate, q.EndDate)
	scopeClause, scopeArgs := rollupScopeSQL(q.Scope, "r")
	timeClause, timeArgs := timeBounds(src, "r", q.StartDate, q.EndDate)
	baseArgs := append(append([]interface{}{}, timeArgs...), scopeArgs...)

	var total int64
	countSQL := fmt.Sprintf(`SELECT COUNT(DISTINCT %s) FROM %s r WHERE %s%s`, groupCol, src.table, timeClause, scopeClause)
	if err := r.db.WithContext(ctx).Raw(countSQL, baseArgs...).Scan(&total).Error; err != nil {
		return nil, 0, err
	}

	var rows []tokenusage.BreakdownRow
	pageSQL := fmt.Sprintf(`
		SELECT
			%s AS key,
			%s AS label,
			%s AS principal_kind,
			SUM(r.request_count) AS request_count,
			SUM(r.total_prompt_tokens) AS total_prompt_tokens,
			SUM(r.total_completion_tokens) AS total_completion_tokens,
			SUM(r.total_tokens) AS total_tokens,
			COALESCE(SUM(r.estimated_cost_usd), 0) AS estimated_cost_usd,
			MAX(r.%s) AS last_active_at
		FROM %s r
		%s
		WHERE %s%s
		GROUP BY %s
		ORDER BY %s, key ASC
		LIMIT ? OFFSET ?`,
		keyExpr, labelExpr, principalKindExpr(by), src.timeCol, src.table, join, timeClause, scopeClause, groupCol, breakdownOrder(sort))
	pageArgs := append(append([]interface{}{}, baseArgs...), limit, offset)
	if err := r.db.WithContext(ctx).Raw(pageSQL, pageArgs...).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	for i := range rows {
		rows[i].Key = normalizeBreakdownKey(by, rows[i].Key)
	}
	return rows, total, nil
}

// GetAnalyticsGroupedSeries implements tokenusage.Repository: the activity
// series split by the top N groups of a dimension (by tokens over the whole
// window), from the rollups.
func (r *TokenUsageGormRepository) GetAnalyticsGroupedSeries(ctx context.Context, q tokenusage.AnalyticsQuery, g tokenusage.ActivityGranularity, by tokenusage.BreakdownDimension, top int) ([]tokenusage.GroupedSeriesPoint, error) {
	if top <= 0 {
		top = 5
	}
	if by.ReadsFactTable() {
		return r.factDimensionGroupedSeries(ctx, q, g, by, top)
	}
	groupCol, keyExpr, _, _, ok := breakdownColumn(by)
	if !ok {
		return nil, fmt.Errorf("unsupported breakdown dimension %q", by)
	}
	if top <= 0 {
		top = 5
	}
	src := sourceForSeries(q.Scope, g, q.StartDate, q.EndDate)
	scopeClause, scopeArgs := rollupScopeSQL(q.Scope, "r")
	timeClause, timeArgs := timeBounds(src, "r", q.StartDate, q.EndDate)
	bucket := bucketExpr(src, "r", g)

	// Arguments appear twice: once in the top-N CTE, once in the series.
	windowArgs := append(append([]interface{}{}, timeArgs...), scopeArgs...)
	args := append(append([]interface{}{}, windowArgs...), top)
	args = append(args, windowArgs...)

	sql := fmt.Sprintf(`
		WITH top_groups AS (
			SELECT %s AS k
			FROM %s r
			WHERE %s%s
			GROUP BY %s
			ORDER BY SUM(r.total_tokens) DESC, k ASC
			LIMIT ?
		)
		SELECT
			%s AS bucket_time,
			%s AS key,
			SUM(r.total_prompt_tokens) AS total_prompt_tokens,
			SUM(r.total_completion_tokens) AS total_completion_tokens,
			SUM(r.total_tokens) AS total_tokens,
			SUM(r.request_count) AS request_count,
			COALESCE(SUM(r.estimated_cost_usd), 0) AS estimated_cost_usd
		FROM %s r
		JOIN top_groups tg ON tg.k = %s
		WHERE %s%s
		GROUP BY 1, 2
		ORDER BY 1 ASC, 2 ASC`,
		groupCol, src.table, timeClause, scopeClause, groupCol,
		bucket, keyExpr, src.table, groupCol, timeClause, scopeClause)

	var points []tokenusage.GroupedSeriesPoint
	if err := r.db.WithContext(ctx).Raw(sql, args...).Scan(&points).Error; err != nil {
		return nil, err
	}
	for i := range points {
		points[i].Key = normalizeBreakdownKey(by, points[i].Key)
	}
	return points, nil
}

// GetAnalyticsReliability implements tokenusage.Repository from the raw fact
// table: outcomes, latency percentiles and cache traffic, plus the error
// classes seen. Ordered-set aggregates skip NULL, so rows that could not
// measure latency do not drag the percentiles down.
func (r *TokenUsageGormRepository) GetAnalyticsReliability(ctx context.Context, q tokenusage.AnalyticsQuery) (tokenusage.AnalyticsReliability, error) {
	// Scanned into a flat row first: gorm reads the domain type's Errors
	// slice as a relation and refuses to scan into it.
	var row struct {
		RequestCount        int64
		ErrorCount          int64
		StreamCount         int64
		CacheReadTokens     int64
		CacheCreationTokens int64
		AvgDurationMS       *float64
		P50DurationMS       *float64
		P95DurationMS       *float64
		P99DurationMS       *float64
		// gorm derives avg_ttftms from AvgTTFTMS; the aliases say avg_ttft_ms.
		AvgTTFTMS *float64 `gorm:"column:avg_ttft_ms"`
		P95TTFTMS *float64 `gorm:"column:p95_ttft_ms"`
	}
	var rel tokenusage.AnalyticsReliability
	db := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{}).
		Select(`
			COUNT(*) AS request_count,
			COUNT(*) FILTER (WHERE error_class IS NOT NULL) AS error_count,
			COUNT(*) FILTER (WHERE stream) AS stream_count,
			COALESCE(SUM(cache_read_tokens), 0) AS cache_read_tokens,
			COALESCE(SUM(cache_creation_tokens), 0) AS cache_creation_tokens,
			AVG(duration_ms) AS avg_duration_ms,
			percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) AS p50_duration_ms,
			percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) AS p95_duration_ms,
			percentile_cont(0.99) WITHIN GROUP (ORDER BY duration_ms) AS p99_duration_ms,
			AVG(time_to_first_token_ms) AS avg_ttft_ms,
			percentile_cont(0.95) WITHIN GROUP (ORDER BY time_to_first_token_ms) AS p95_ttft_ms`).
		Where("created_at >= ? AND created_at < ?", q.StartDate, q.EndDate)
	db = applyRawScope(db, q.Scope)
	if err := db.Scan(&row).Error; err != nil {
		return rel, err
	}
	rel = tokenusage.AnalyticsReliability{
		RequestCount:        row.RequestCount,
		ErrorCount:          row.ErrorCount,
		StreamCount:         row.StreamCount,
		CacheReadTokens:     row.CacheReadTokens,
		CacheCreationTokens: row.CacheCreationTokens,
		AvgDurationMS:       row.AvgDurationMS,
		P50DurationMS:       row.P50DurationMS,
		P95DurationMS:       row.P95DurationMS,
		P99DurationMS:       row.P99DurationMS,
		AvgTTFTMS:           row.AvgTTFTMS,
		P95TTFTMS:           row.P95TTFTMS,
	}

	var errs []tokenusage.ErrorClassCount
	eq := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{}).
		Select("error_class, COUNT(*) AS count").
		Where("created_at >= ? AND created_at < ? AND error_class IS NOT NULL", q.StartDate, q.EndDate)
	eq = applyRawScope(eq, q.Scope)
	if err := eq.Group("error_class").Order("count DESC, error_class ASC").Limit(20).Scan(&errs).Error; err != nil {
		return rel, err
	}
	rel.Errors = errs
	return rel, nil
}

// GetAnalyticsReliabilitySeries implements tokenusage.Repository: outcomes
// and latency per bucket from the raw fact table.
func (r *TokenUsageGormRepository) GetAnalyticsReliabilitySeries(ctx context.Context, q tokenusage.AnalyticsQuery, g tokenusage.ActivityGranularity) ([]tokenusage.ReliabilityPoint, error) {
	bucket := rawBucketExpr(g)
	var points []tokenusage.ReliabilityPoint
	db := r.db.WithContext(ctx).Model(&tokenusage.TokenUsage{}).
		Select(bucket+` AS bucket_time,
			COUNT(*) AS request_count,
			COUNT(*) FILTER (WHERE error_class IS NOT NULL) AS error_count,
			AVG(duration_ms) AS avg_duration_ms,
			percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) AS p95_duration_ms,
			AVG(time_to_first_token_ms) AS avg_ttft_ms`).
		Where("created_at >= ? AND created_at < ?", q.StartDate, q.EndDate)
	db = applyRawScope(db, q.Scope)
	err := db.Group(bucket).Order("bucket_time ASC").Scan(&points).Error
	return points, err
}
