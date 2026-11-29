package clientsessionsrepo

import (
	"context"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

// sessCTE is the sessions in scope and window with the columns every
// aggregate below reads, the reconciler's metered rollup included
// (metered_cost_usd is SUM(token_usage.estimated_cost_usd) over the
// session's links, maintained by the insights-link job — never a join on
// token_usage at read time).
func sessCTE(where string) string {
	return `WITH sess AS (SELECT s.id, s.session_id, s.organization_id, s.user_id, s.api_key_id, s.team_id, s.started_at, s.last_seen_at, s.active_seconds, s.prompts, s.api_requests, s.api_errors,
 s.lines_added, s.lines_removed, s.commits, s.pull_requests, s.reported_cost_usd, s.models, s.source, s.link_quality, s.metered_cost_usd,
 s.reported_input_tokens, s.reported_output_tokens, s.reported_cache_read_tokens, s.reported_cache_creation_tokens
 FROM client_sessions s WHERE ` + windowSQL("s") + where + `)`
}

// overlappingWindowSQL names the sessions in `sess` whose metered share is an
// upper bound: window-matched, and overlapping another telemetry session of
// the same owner on the same key.
const overlappingWindowSQL = `
 SELECT DISTINCT a.id, a.user_id FROM sess a JOIN client_sessions b ON b.organization_id = a.organization_id AND b.user_id = a.user_id AND b.api_key_id = a.api_key_id AND b.id <> a.id AND b.source <> 'api'
   AND b.started_at < a.last_seen_at + make_interval(secs => ?) AND b.last_seen_at + make_interval(secs => ?) > a.started_at
  WHERE a.link_quality = 'window' AND a.api_key_id IS NOT NULL`

// Totals is the KPI subset over one window with attributed cost.
func (r *Repository) Totals(ctx context.Context, q tokenusage.AnalyticsQuery) (*clientsessions.SummaryTotals, *clientsessions.ReportedTokens, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	base := append([]interface{}{q.StartDate, q.EndDate}, args...)
	var t struct {
		Sessions, Prompts, APIRequests, APIErrors, LinesAdded, LinesRemoved, Commits, PullRequests, MembersWithTelemetry int64
		ActiveSeconds                                                                                                    float64
		ReportedCostUSD, MeteredCostUSD                                                                                  decimal.Decimal
		Input, Output, CacheRead, CacheCreation                                                                          int64
	}
	err := r.db.WithContext(ctx).Raw(sessCTE(where)+`
 SELECT COUNT(*) AS sessions, COALESCE(SUM(prompts),0) AS prompts, COALESCE(SUM(api_requests),0) AS api_requests, COALESCE(SUM(api_errors),0) AS api_errors,
        COALESCE(SUM(lines_added),0) AS lines_added, COALESCE(SUM(lines_removed),0) AS lines_removed, COALESCE(SUM(commits),0) AS commits,
        COALESCE(SUM(pull_requests),0) AS pull_requests, COUNT(DISTINCT user_id) AS members_with_telemetry,
        COALESCE(SUM(active_seconds),0) AS active_seconds, COALESCE(SUM(reported_cost_usd),0) AS reported_cost_usd,
        COALESCE(SUM(metered_cost_usd),0) AS metered_cost_usd,
        COALESCE(SUM(reported_input_tokens),0) AS input, COALESCE(SUM(reported_output_tokens),0) AS output,
        COALESCE(SUM(reported_cache_read_tokens),0) AS cache_read, COALESCE(SUM(reported_cache_creation_tokens),0) AS cache_creation
   FROM sess`, base...).Scan(&t).Error
	if err != nil {
		return nil, nil, repoError(ctx, err)
	}
	return &clientsessions.SummaryTotals{
		Sessions: t.Sessions, Prompts: t.Prompts, APIRequests: t.APIRequests, APIErrors: t.APIErrors, ActiveSeconds: t.ActiveSeconds,
		LinesAdded: t.LinesAdded, LinesRemoved: t.LinesRemoved, Commits: t.Commits, PullRequests: t.PullRequests,
		MembersWithTelemetry: t.MembersWithTelemetry, ReportedCostUSD: t.ReportedCostUSD, AttributedCostUSD: t.MeteredCostUSD,
	}, &clientsessions.ReportedTokens{Input: t.Input, Output: t.Output, CacheRead: t.CacheRead, CacheCreation: t.CacheCreation}, nil
}

// Members is one row per member with a session in the window. The sparkline
// is active seconds per local day, apportioned from each session's reported
// active time across the days its span covers.
func (r *Repository) Members(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int, now time.Time) ([]clientsessions.MemberStats, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	base := append([]interface{}{q.StartDate, q.EndDate}, args...)
	var rows []struct {
		UserID          uint
		Name            string
		Email           string
		TeamID          *uint
		TeamName        string
		LastSeenAt      time.Time
		Sessions        int64
		Prompts         int64
		APIRequests     int64
		APIErrors       int64
		ActiveSeconds   float64
		WallSeconds     float64
		LinesAdded      int64
		LinesRemoved    int64
		Commits         int64
		PullRequests    int64
		ReportedCostUSD decimal.Decimal
		MeteredCostUSD  decimal.Decimal
		Models          pq.StringArray `gorm:"type:text[]"`
		WorkingOn       string
		Themes          pq.StringArray `gorm:"type:text[]"`
	}
	// team: the member's most recent session's team, so a person who moved
	// teams shows where they are now.
	err := r.db.WithContext(ctx).Raw(sessCTE(where)+`
 SELECT x.user_id, COALESCE(u.name,'') AS name, COALESCE(u.email,'') AS email,
        lt.team_id, COALESCE(t.name,'') AS team_name, x.last_seen_at, x.sessions, x.prompts, x.api_requests, x.api_errors,
        x.active_seconds, x.wall_seconds, x.lines_added, x.lines_removed, x.commits, x.pull_requests, x.reported_cost_usd, x.metered_cost_usd,
        COALESCE(mm.models, '{}'::text[]) AS models,
        COALESCE(wo.summary, '') AS working_on, COALESCE(th.themes, '{}'::text[]) AS themes
   FROM (
     SELECT user_id, MAX(last_seen_at) AS last_seen_at, COUNT(*) AS sessions, SUM(prompts) AS prompts, SUM(api_requests) AS api_requests,
            SUM(api_errors) AS api_errors, SUM(active_seconds) AS active_seconds,
            SUM(EXTRACT(EPOCH FROM (LEAST(last_seen_at, ?::timestamptz) - GREATEST(started_at, ?::timestamptz)))) AS wall_seconds,
            SUM(lines_added) AS lines_added, SUM(lines_removed) AS lines_removed, SUM(commits) AS commits, SUM(pull_requests) AS pull_requests,
            SUM(reported_cost_usd) AS reported_cost_usd, SUM(metered_cost_usd) AS metered_cost_usd
       FROM sess GROUP BY user_id) x
   JOIN users u ON u.id = x.user_id
   LEFT JOIN (SELECT DISTINCT ON (user_id) user_id, team_id FROM sess ORDER BY user_id, last_seen_at DESC) lt ON lt.user_id = x.user_id
   LEFT JOIN teams t ON t.id = lt.team_id
   LEFT JOIN (SELECT s3.user_id, array_agg(DISTINCT model ORDER BY model) AS models
                FROM sess s3, unnest(s3.models) AS model GROUP BY s3.user_id) mm ON mm.user_id = x.user_id
   LEFT JOIN (SELECT DISTINCT ON (s4.user_id) s4.user_id, LEFT(cs.summary, 400) AS summary
                FROM sess s4 JOIN client_session_summaries cs ON cs.session_row_id = s4.id
               WHERE cs.summary <> '' ORDER BY s4.user_id, s4.last_seen_at DESC) wo ON wo.user_id = x.user_id
   LEFT JOIN (SELECT user_id, array_agg(theme ORDER BY frequency DESC, theme) AS themes FROM (
                 SELECT s5.user_id, theme, COUNT(*) AS frequency,
                        ROW_NUMBER() OVER (PARTITION BY s5.user_id ORDER BY COUNT(*) DESC, theme) AS rank
                   FROM sess s5 JOIN client_session_summaries cs2 ON cs2.session_row_id = s5.id,
                        unnest(cs2.themes) AS theme GROUP BY s5.user_id, theme
               ) ranked WHERE rank <= 5 GROUP BY user_id) th ON th.user_id = x.user_id
  ORDER BY x.active_seconds DESC, x.user_id`, append(base, q.EndDate, q.StartDate)...).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	if len(rows) == 0 {
		return []clientsessions.MemberStats{}, nil
	}
	out := make([]clientsessions.MemberStats, 0, len(rows))
	index := map[uint]int{}
	for _, row := range rows {
		index[row.UserID] = len(out)
		out = append(out, clientsessions.MemberStats{
			Member: clientsessions.Member{UserID: row.UserID, Name: row.Name, Email: row.Email},
			TeamID: row.TeamID, TeamName: row.TeamName, LastSeenAt: row.LastSeenAt.UTC(),
			Sessions: row.Sessions, Prompts: row.Prompts, APIRequests: row.APIRequests, APIErrors: row.APIErrors,
			ActiveSeconds: row.ActiveSeconds, WallSeconds: row.WallSeconds,
			LinesAdded: row.LinesAdded, LinesRemoved: row.LinesRemoved, Commits: row.Commits, PullRequests: row.PullRequests,
			ReportedCostUSD: row.ReportedCostUSD, AttributedCostUSD: row.MeteredCostUSD, Models: []string(row.Models),
			WorkingOn: row.WorkingOn, Themes: []string(row.Themes),
		})
	}
	// The upper-bound flag: a member with a window-matched session that
	// overlapped another on the same key.
	var overlapping []struct {
		ID     string
		UserID uint
	}
	err = r.db.WithContext(ctx).Raw(sessCTE(where)+overlappingWindowSQL,
		append(base, clientsessions.AttributionSlack.Seconds(), clientsessions.AttributionSlack.Seconds())...).Scan(&overlapping).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	for _, o := range overlapping {
		if i, ok := index[o.UserID]; ok {
			out[i].AttributionOverlapping = true
		}
	}
	// Sparkline: reported active seconds apportioned over local days by the
	// share of the (clipped) span that fell on each day.
	var daily []struct {
		UserID        uint
		Date          string
		ActiveSeconds float64
	}
	err = r.db.WithContext(ctx).Raw(sessCTE(where)+`,
 spans AS (
   SELECT id, user_id, active_seconds,
          GREATEST(started_at, ?::timestamptz) + make_interval(mins => ?) AS a,
          LEAST(last_seen_at, ?::timestamptz) + make_interval(mins => ?) AS b
     FROM sess),
 days AS (
   SELECT sp.id, sp.user_id, sp.active_seconds, sp.a, sp.b,
          generate_series(date_trunc('day', sp.a), date_trunc('day', sp.b), interval '1 day') AS day
     FROM spans sp),
 parts AS (
   SELECT id, user_id, active_seconds, day,
          GREATEST(0, EXTRACT(EPOCH FROM (LEAST(b, day + interval '1 day') - GREATEST(a, day)))) AS secs,
          GREATEST(1, EXTRACT(EPOCH FROM (b - a))) AS total
     FROM days)
 SELECT user_id, to_char(day, 'YYYY-MM-DD') AS date, SUM(active_seconds * secs / total) AS active_seconds
   FROM parts GROUP BY 1, 2 ORDER BY 1, 2`, append(base, q.StartDate, tzOffsetMinutes, q.EndDate, tzOffsetMinutes)...).Scan(&daily).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	days := localDayIndex(q.StartDate, q.EndDate, tzOffsetMinutes)
	for i := range out {
		out[i].Daily = make([]float64, len(days))
	}
	for _, d := range daily {
		i, ok := index[d.UserID]
		if !ok {
			continue
		}
		if j, ok := days[d.Date]; ok {
			out[i].Daily[j] += d.ActiveSeconds
		}
	}
	return out, nil
}

// MemberActiveSeconds is reported active time per member over a window.
func (r *Repository) MemberActiveSeconds(ctx context.Context, q tokenusage.AnalyticsQuery) (map[uint]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	var rows []struct {
		UserID        uint
		ActiveSeconds float64
	}
	err := r.db.WithContext(ctx).Raw(`SELECT s.user_id, COALESCE(SUM(s.active_seconds),0) AS active_seconds FROM client_sessions s WHERE `+windowSQL("s")+where+` GROUP BY 1`,
		append([]interface{}{q.StartDate, q.EndDate}, args...)...).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make(map[uint]float64, len(rows))
	for _, r := range rows {
		out[r.UserID] = r.ActiveSeconds
	}
	return out, nil
}

// Series apportions each session's reported active time over the local days
// its span covers, and counts sessions and prompts on the day they started.
func (r *Repository) Series(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int) ([]clientsessions.SeriesPoint, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	base := append([]interface{}{q.StartDate, q.EndDate}, args...)
	var active []struct {
		Date          string
		ActiveSeconds float64
	}
	err := r.db.WithContext(ctx).Raw(sessCTE(where)+`,
 spans AS (SELECT id, active_seconds, GREATEST(started_at, ?::timestamptz) + make_interval(mins => ?) AS a, LEAST(last_seen_at, ?::timestamptz) + make_interval(mins => ?) AS b FROM sess),
 days AS (SELECT sp.*, generate_series(date_trunc('day', sp.a), date_trunc('day', sp.b), interval '1 day') AS day FROM spans sp),
 parts AS (SELECT active_seconds, day, GREATEST(0, EXTRACT(EPOCH FROM (LEAST(b, day + interval '1 day') - GREATEST(a, day)))) AS secs, GREATEST(1, EXTRACT(EPOCH FROM (b - a))) AS total FROM days)
 SELECT to_char(day, 'YYYY-MM-DD') AS date, SUM(active_seconds * secs / total) AS active_seconds FROM parts GROUP BY 1 ORDER BY 1`,
		append(base, q.StartDate, tzOffsetMinutes, q.EndDate, tzOffsetMinutes)...).Scan(&active).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	var started []struct {
		Date     string
		Sessions int64
		Prompts  int64
	}
	err = r.db.WithContext(ctx).Raw(sessCTE(where)+`
 SELECT to_char(started_at + make_interval(mins => ?), 'YYYY-MM-DD') AS date, COUNT(*) AS sessions, COALESCE(SUM(prompts),0) AS prompts FROM sess GROUP BY 1 ORDER BY 1`,
		append(base, tzOffsetMinutes)...).Scan(&started).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	byDate := map[string]*clientsessions.SeriesPoint{}
	order := []string{}
	get := func(date string) *clientsessions.SeriesPoint {
		p := byDate[date]
		if p == nil {
			p = &clientsessions.SeriesPoint{Date: date}
			byDate[date] = p
			order = append(order, date)
		}
		return p
	}
	for _, a := range active {
		get(a.Date).ActiveSeconds += a.ActiveSeconds
	}
	for _, s := range started {
		p := get(s.Date)
		p.Sessions += s.Sessions
		p.Prompts += s.Prompts
	}
	out := make([]clientsessions.SeriesPoint, 0, len(order))
	for _, d := range order {
		out = append(out, *byDate[d])
	}
	return out, nil
}

// Insights: team shares from the projection; models and tools from the
// event table (bounded by the 92-day window and the org/time index);
// distributions from the projection on the service's fixed edges.
func (r *Repository) Insights(ctx context.Context, q tokenusage.AnalyticsQuery) (*clientsessions.Insights, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	base := append([]interface{}{q.StartDate, q.EndDate}, args...)
	out := &clientsessions.Insights{}

	var teams []struct {
		TeamID        *uint
		TeamName      string
		Members       int64
		Sessions      int64
		ActiveSeconds float64
		Prompts       int64
		UsageCost     decimal.Decimal
	}
	err := r.db.WithContext(ctx).Raw(sessCTE(where)+`
 SELECT s.team_id, COALESCE(t.name,'') AS team_name, COUNT(DISTINCT s.user_id) AS members, COUNT(*) AS sessions,
        COALESCE(SUM(s.active_seconds),0) AS active_seconds, COALESCE(SUM(s.prompts),0) AS prompts, COALESCE(SUM(s.metered_cost_usd),0) AS usage_cost
   FROM sess s LEFT JOIN teams t ON t.id = s.team_id
  GROUP BY 1, 2 ORDER BY active_seconds DESC, team_name`, base...).Scan(&teams).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	for _, t := range teams {
		name := t.TeamName
		if t.TeamID == nil && name == "" {
			name = "No team"
		}
		out.ByTeam = append(out.ByTeam, clientsessions.TeamStat{TeamID: t.TeamID, TeamName: name, Members: t.Members, Sessions: t.Sessions, ActiveSeconds: t.ActiveSeconds, Prompts: t.Prompts, AttributedCostUSD: t.UsageCost})
	}

	if err := r.insightsEventsCustomPlan(ctx, where, base, out); err != nil {
		return nil, repoError(ctx, err)
	}

	if err := r.insightsDistributions(ctx, where, base, out); err != nil {
		return nil, repoError(ctx, err)
	}
	return out, nil
}

// localDayIndex maps each local day of the window to its sparkline slot.
func localDayIndex(start, end time.Time, tzOffsetMinutes int) map[string]int {
	shift := time.Duration(tzOffsetMinutes) * time.Minute
	first := start.UTC().Add(shift).Truncate(24 * time.Hour)
	last := end.UTC().Add(shift).Add(-time.Nanosecond).Truncate(24 * time.Hour)
	out := map[string]int{}
	i := 0
	for d := first; !d.After(last) && i < 400; d = d.Add(24 * time.Hour) {
		out[d.Format("2006-01-02")] = i
		i++
	}
	return out
}
