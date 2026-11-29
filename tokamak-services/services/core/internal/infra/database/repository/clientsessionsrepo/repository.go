// Package clientsessionsrepo is the read side of Insights: client_sessions,
// one session's events for its timeline, and the read-only attribution join on
// token_usage. It writes nothing.
package clientsessionsrepo

import (
	"context"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/tokenusage"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) clientsessions.Repository { return &Repository{db: db} }

const queryTimeout = 10 * time.Second

func repoError(ctx context.Context, err error) error {
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "session activity unavailable", "3b6f2c1e-8d0a-4f5b-9c7e-2a1d4e6f8b90")
}

// insightsOptInSQL is the organizations that switched Insights on
// (organization.FeatureInsights, off by default: a missing key is off).
const insightsOptInSQL = `SELECT o.id FROM organizations o WHERE COALESCE((o.enabled_features->>'insights')::boolean, false)`

// scopeSQL narrows on the session row. Provider and agent never reach here
// (the service refuses them); model matches any model the session used.
//
// Agents' sessions never match (see the first predicate).
//
// A scope with NO organization is the platform operator's cross-tenant
// aggregate. The handler cannot consult a switch there, so the predicate does:
// only organizations that opted in contribute, and an organization that
// switched Insights off disappears from the platform picture as well as from its
// own. A scope pinned to one organization was already admitted by the handler
// against that organization's switch.
func scopeSQL(scope tokenusage.AnalyticsScope, alias string) (string, []interface{}) {
	col := func(name string) string { return alias + "." + name }
	// Insights describe how people work: an organization's agents are left out of every view, people table, heatmap, sessions and
	// digest alike. Their usage stays in usage analytics and on /agents.
	parts := []string{"NOT EXISTS (SELECT 1 FROM users ua WHERE ua.id = " + col("user_id") + " AND ua.auth_provider = 'service_account')"}
	var args []interface{}
	if scope.UserID != "" {
		parts = append(parts, col("user_id")+" = ?::bigint")
		args = append(args, scope.UserID)
	}
	if scope.OrganizationID != nil {
		if *scope.OrganizationID == 0 {
			parts = append(parts, col("organization_id")+" IS NULL")
		} else {
			parts = append(parts, col("organization_id")+" = ?")
			args = append(args, *scope.OrganizationID)
		}
	} else {
		parts = append(parts, col("organization_id")+" IN ("+insightsOptInSQL+")")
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
	if scope.Model != "" {
		parts = append(parts, "? = ANY("+col("models")+")")
		args = append(args, scope.Model)
	}
	if scope.Client != "" {
		parts = append(parts, col("client_name")+" = ?")
		args = append(args, scope.Client)
	}
	return " AND " + strings.Join(parts, " AND "), args
}

// windowSQL selects sessions that OVERLAP [start, end): still running at the
// start, or started before the end.
func windowSQL(alias string) string {
	return alias + ".last_seen_at >= ? AND " + alias + ".started_at < ?"
}

type sessionRow struct {
	ID                          string
	UserID                      uint
	UserName                    string
	UserEmail                   string
	TeamID                      *uint
	TeamName                    string
	APIKeyID                    *string
	ClientName                  string
	SessionID                   string
	StartedAt                   time.Time
	LastSeenAt                  time.Time
	StartType                   string
	TerminalType                string
	Entrypoint                  string
	AppVersion                  string
	Repository                  string
	Models                      pq.StringArray `gorm:"type:text[]"`
	Prompts                     int64
	APIRequests                 int64
	APIErrors                   int64
	ToolResults                 int64
	ToolDecisions               int64
	LinesAdded                  int64
	LinesRemoved                int64
	Commits                     int64
	PullRequests                int64
	ReportedInputTokens         int64
	ReportedOutputTokens        int64
	ReportedCacheReadTokens     int64
	ReportedCacheCreationTokens int64
	ReportedCostUSD             decimal.Decimal
	ActiveSeconds               float64
	Events                      int64
	Source                      string
	LaunchID                    *string
	LinkQuality                 string
	MeteredRequests             int64
	MeteredInputTokens          int64
	MeteredOutputTokens         int64
	MeteredCacheReadTokens      int64
	MeteredCacheCreationTokens  int64
	MeteredTotalTokens          int64
	MeteredCostUSD              decimal.Decimal
}

const sessionColumns = `s.id, s.user_id, COALESCE(u.name,'') AS user_name, COALESCE(u.email,'') AS user_email,
 s.team_id, COALESCE(t.name,'') AS team_name, s.api_key_id, s.client_name, s.session_id, s.started_at, s.last_seen_at,
 s.start_type, s.terminal_type, s.entrypoint, s.app_version, s.repository, s.models,
 s.prompts, s.api_requests, s.api_errors, s.tool_results, s.tool_decisions,
 s.lines_added, s.lines_removed, s.commits, s.pull_requests,
 s.reported_input_tokens, s.reported_output_tokens, s.reported_cache_read_tokens, s.reported_cache_creation_tokens,
 s.reported_cost_usd, s.active_seconds, s.events,
 s.source, s.launch_id, s.link_quality, s.metered_requests, s.metered_input_tokens, s.metered_output_tokens,
 s.metered_cache_read_tokens, s.metered_cache_creation_tokens, s.metered_total_tokens, s.metered_cost_usd`

const sessionFrom = ` FROM client_sessions s
 JOIN users u ON u.id = s.user_id
 LEFT JOIN teams t ON t.id = s.team_id`

func (row sessionRow) toSession() clientsessions.Session {
	ref := row.SessionID
	if len(ref) > 8 {
		ref = ref[:8]
	}
	s := clientsessions.Session{
		ID: row.ID, UserID: row.UserID, UserName: row.UserName, UserEmail: row.UserEmail,
		TeamID: row.TeamID, TeamName: row.TeamName, Client: row.ClientName, SessionRef: ref,
		StartedAt: row.StartedAt.UTC(), LastSeenAt: row.LastSeenAt.UTC(),
		StartType: row.StartType, TerminalType: row.TerminalType, Entrypoint: row.Entrypoint,
		AppVersion: row.AppVersion, Repository: row.Repository, Models: []string(row.Models),
		Prompts: row.Prompts, APIRequests: row.APIRequests, APIErrors: row.APIErrors,
		ToolResults: row.ToolResults, ToolDecisions: row.ToolDecisions,
		LinesAdded: row.LinesAdded, LinesRemoved: row.LinesRemoved, Commits: row.Commits, PullRequests: row.PullRequests,
		ReportedInputTokens: row.ReportedInputTokens, ReportedOutputTokens: row.ReportedOutputTokens,
		ReportedCacheReadTokens: row.ReportedCacheReadTokens, ReportedCacheCreationTokens: row.ReportedCacheCreationTokens,
		ReportedCostUSD: row.ReportedCostUSD, ActiveSeconds: row.ActiveSeconds, Events: row.Events,
		Source: row.Source, LinkQuality: row.LinkQuality,
		MeteredRequests: row.MeteredRequests, MeteredInputTokens: row.MeteredInputTokens, MeteredOutputTokens: row.MeteredOutputTokens,
		MeteredCacheReadTokens: row.MeteredCacheReadTokens, MeteredCacheCreationTokens: row.MeteredCacheCreationTokens,
		MeteredTotalTokens: row.MeteredTotalTokens, MeteredCostUSD: row.MeteredCostUSD,
	}
	if row.APIKeyID != nil {
		s.APIKeyID = *row.APIKeyID
	}
	if row.LaunchID != nil {
		s.LaunchID = *row.LaunchID
	}
	// The reconciler's figures, in the shape older readers expect.
	s.Attribution = clientsessions.Attribution{Method: row.LinkQuality, Requests: row.MeteredRequests, Tokens: row.MeteredTotalTokens, UsageCost: row.MeteredCostUSD}
	if s.Attribution.Method == "" {
		s.Attribution.Method = clientsessions.LinkNone
	}
	if s.Models == nil {
		s.Models = []string{}
	}
	return s
}

func (r *Repository) Summary(ctx context.Context, q tokenusage.AnalyticsQuery, now time.Time) (*clientsessions.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	var totals struct {
		clientsessions.Reconciliation
		Sessions, LiveNow, Prompts, APIRequests, LinesAdded, LinesRemoved, Commits, PullRequests, MembersWithTelemetry int64
		ActiveSeconds                                                                                                  float64
	}
	all := append([]interface{}{now.Add(-clientsessions.LiveWindow), q.StartDate, q.EndDate}, args...)
	err := r.db.WithContext(ctx).Raw(`SELECT COUNT(*) AS sessions,
 COUNT(*) FILTER (WHERE s.metered_requests > 0) AS usage_sessions,
 COUNT(*) FILTER (WHERE s.metered_requests > 0 AND s.events = 0) AS usage_without_telemetry,
 COUNT(*) FILTER (WHERE s.events > 0) AS telemetry_sessions,
 COUNT(*) FILTER (WHERE s.events > 0 AND s.metered_requests = 0) AS telemetry_without_usage,
 COUNT(*) FILTER (WHERE s.last_seen_at >= ?) AS live_now,
 COALESCE(SUM(s.prompts),0) AS prompts, COALESCE(SUM(s.api_requests),0) AS api_requests,
 COALESCE(SUM(s.lines_added),0) AS lines_added, COALESCE(SUM(s.lines_removed),0) AS lines_removed,
 COALESCE(SUM(s.commits),0) AS commits, COALESCE(SUM(s.pull_requests),0) AS pull_requests,
 COUNT(DISTINCT s.user_id) AS members_with_telemetry,
 COALESCE(SUM(s.active_seconds),0) AS active_seconds
 FROM client_sessions s WHERE `+windowSQL("s")+where, all...).Scan(&totals).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	var byClient []clientsessions.ClientCount
	err = r.db.WithContext(ctx).Raw(`SELECT s.client_name AS client, COUNT(*) AS sessions
 FROM client_sessions s WHERE `+windowSQL("s")+where+` GROUP BY s.client_name ORDER BY sessions DESC, client ASC`,
		append([]interface{}{q.StartDate, q.EndDate}, args...)...).Scan(&byClient).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	return &clientsessions.Summary{
		Reconciliation: totals.Reconciliation,
		Sessions:       totals.Sessions, LiveNow: totals.LiveNow, Prompts: totals.Prompts, APIRequests: totals.APIRequests,
		ActiveSeconds: totals.ActiveSeconds, LinesAdded: totals.LinesAdded, LinesRemoved: totals.LinesRemoved,
		Commits: totals.Commits, PullRequests: totals.PullRequests, MembersWithTelemetry: totals.MembersWithTelemetry,
		ByClient: byClient,
	}, nil
}

func (r *Repository) List(ctx context.Context, q tokenusage.AnalyticsQuery, opts clientsessions.ListOptions, now time.Time) ([]clientsessions.Session, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	base := append([]interface{}{q.StartDate, q.EndDate}, args...)
	cond := windowSQL("s") + where
	if opts.Live {
		cond += " AND s.last_seen_at >= ?"
		base = append(base, now.Add(-clientsessions.LiveWindow))
	}
	var total int64
	if err := r.db.WithContext(ctx).Raw(`SELECT COUNT(*) FROM client_sessions s WHERE `+cond, base...).Scan(&total).Error; err != nil {
		return nil, 0, repoError(ctx, err)
	}
	order := "s.last_seen_at DESC, s.id"
	switch opts.Sort {
	case "started":
		order = "s.started_at DESC, s.id"
	case "prompts":
		order = "s.prompts DESC, s.last_seen_at DESC, s.id"
	case "duration":
		order = "(s.last_seen_at - s.started_at) DESC, s.id"
	case "cost":
		order = "s.metered_cost_usd DESC, s.reported_cost_usd DESC, s.last_seen_at DESC, s.id"
	}
	var rows []sessionRow
	err := r.db.WithContext(ctx).Raw(`SELECT `+sessionColumns+sessionFrom+` WHERE `+cond+` ORDER BY `+order+` LIMIT ? OFFSET ?`,
		append(base, opts.Limit, opts.Offset)...).Scan(&rows).Error
	if err != nil {
		return nil, 0, repoError(ctx, err)
	}
	out := make([]clientsessions.Session, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toSession())
	}
	return out, total, nil
}

func (r *Repository) Get(ctx context.Context, scope tokenusage.AnalyticsScope, id string, _ time.Time) (*clientsessions.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(scope, "s")
	var rows []sessionRow
	err := r.db.WithContext(ctx).Raw(`SELECT `+sessionColumns+sessionFrom+` WHERE s.id = ?`+where+` LIMIT 1`, append([]interface{}{id}, args...)...).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	s := rows[0].toSession()
	return &s, nil
}

// Timeline reads one session's own events; the session row fixes the owner,
// tenant and window so the query stays on the partial (user, session, time)
// index and never crosses into another owner's identical session id.
func (r *Repository) Timeline(ctx context.Context, session *clientsessions.Session) ([]clientsessions.TimelineBucket, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var orgID uint
	if err := r.db.WithContext(ctx).Raw(`SELECT organization_id FROM client_sessions WHERE id = ?`, session.ID).Scan(&orgID).Error; err != nil {
		return nil, repoError(ctx, err)
	}
	var sessionID string
	if err := r.db.WithContext(ctx).Raw(`SELECT session_id FROM client_sessions WHERE id = ?`, session.ID).Scan(&sessionID).Error; err != nil {
		return nil, repoError(ctx, err)
	}
	var buckets []clientsessions.TimelineBucket
	err := r.db.WithContext(ctx).Raw(`SELECT date_trunc('minute', e.occurred_at) AS minute,
 COUNT(*) FILTER (WHERE e.signal IN ('logs','traces') AND `+kindSQL("user_prompt")+`) AS prompts,
 COUNT(*) FILTER (WHERE e.signal IN ('logs','traces') AND `+kindSQL("api_request")+`) AS api_requests,
 COUNT(*) FILTER (WHERE e.signal IN ('logs','traces') AND `+kindSQL("api_error")+`) AS api_errors,
 COUNT(*) FILTER (WHERE e.signal IN ('logs','traces') AND `+kindSQL("tool_result")+`) AS tool_results,
 COUNT(*) AS events
 FROM client_telemetry_events e
 WHERE e.user_id = ? AND e.session_id = ? AND e.organization_id = ? AND e.occurred_at >= ? AND e.occurred_at <= ?
 GROUP BY 1 ORDER BY 1 LIMIT 10080`, session.UserID, sessionID, orgID, session.StartedAt, session.LastSeenAt).Scan(&buckets).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	for i := range buckets {
		buckets[i].Minute = buckets[i].Minute.UTC()
	}
	return buckets, nil
}

// Heatmap places each session's span into local hour slots (the caller's UTC
// offset applied), so a cell's active minutes are the minutes of sessions that
// overlapped that slot and its sessions are the distinct sessions that touched
// it. Reading the projection rather than the event table keeps a 92-day
// organization heat map to one index range scan.
func (r *Repository) Heatmap(ctx context.Context, q tokenusage.AnalyticsQuery, grain clientsessions.Grain, tzOffsetMinutes int) (*clientsessions.Heatmap, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	where, args := scopeSQL(q.Scope, "s")
	slotUnit := "hour"
	if grain == clientsessions.GrainDay {
		slotUnit = "day"
	}
	// Every span is clipped to the window so a session that started before it
	// does not paint hours the caller did not ask about.
	spans := `WITH spans AS (
 SELECT s.id, s.user_id,
        GREATEST(s.started_at, ?::timestamptz) + make_interval(mins => ?) AS a,
        LEAST(s.last_seen_at, ?::timestamptz) + make_interval(mins => ?) AS b
   FROM client_sessions s WHERE ` + windowSQL("s") + where + `
), slots AS (
 SELECT sp.id, sp.user_id, sp.a, sp.b,
        generate_series(date_trunc('` + slotUnit + `', sp.a), date_trunc('` + slotUnit + `', sp.b), interval '1 ` + slotUnit + `') AS slot
   FROM spans sp
), cells AS (
 SELECT id, user_id, slot,
        GREATEST(0, EXTRACT(EPOCH FROM (LEAST(b, slot + interval '1 ` + slotUnit + `') - GREATEST(a, slot))) / 60.0) AS minutes
   FROM slots
)`
	base := append([]interface{}{q.StartDate, tzOffsetMinutes, q.EndDate, tzOffsetMinutes, q.StartDate, q.EndDate}, args...)
	hm := &clientsessions.Heatmap{}
	var totalSessions int64
	if err := r.db.WithContext(ctx).Raw(`SELECT COUNT(*) FROM client_sessions s WHERE `+windowSQL("s")+where, append([]interface{}{q.StartDate, q.EndDate}, args...)...).Scan(&totalSessions).Error; err != nil {
		return nil, repoError(ctx, err)
	}
	hm.TotalSessions = totalSessions
	switch grain {
	case clientsessions.GrainHourWeekday:
		var cells []clientsessions.Cell
		err := r.db.WithContext(ctx).Raw(spans+`
 SELECT (EXTRACT(ISODOW FROM slot)::int - 1) AS weekday, EXTRACT(HOUR FROM slot)::int AS hour,
        COUNT(DISTINCT id) AS sessions, ROUND(SUM(minutes))::bigint AS active_minutes
   FROM cells GROUP BY 1, 2 ORDER BY 1, 2`, base...).Scan(&cells).Error
		if err != nil {
			return nil, repoError(ctx, err)
		}
		hm.Cells = cells
	case clientsessions.GrainDay:
		var cells []clientsessions.Cell
		err := r.db.WithContext(ctx).Raw(spans+`
 SELECT to_char(slot, 'YYYY-MM-DD') AS date, 0 AS hour,
        COUNT(DISTINCT id) AS sessions, ROUND(SUM(minutes))::bigint AS active_minutes
   FROM cells GROUP BY 1 ORDER BY 1`, base...).Scan(&cells).Error
		if err != nil {
			return nil, repoError(ctx, err)
		}
		hm.Cells = cells
	case clientsessions.GrainMemberHour:
		var rows []struct {
			UserID        uint
			Name          string
			Email         string
			Hour          int
			Sessions      int64
			ActiveMinutes int64
		}
		err := r.db.WithContext(ctx).Raw(spans+`
 SELECT c.user_id, COALESCE(u.name,'') AS name, COALESCE(u.email,'') AS email, EXTRACT(HOUR FROM c.slot)::int AS hour,
        COUNT(DISTINCT c.id) AS sessions, ROUND(SUM(c.minutes))::bigint AS active_minutes
   FROM cells c JOIN users u ON u.id = c.user_id
  GROUP BY 1, 2, 3, 4 ORDER BY 1, 4`, base...).Scan(&rows).Error
		if err != nil {
			return nil, repoError(ctx, err)
		}
		byUser := map[uint]*clientsessions.MemberRow{}
		order := []uint{}
		sessionsByUser := map[uint]map[int]int64{}
		for _, row := range rows {
			m := byUser[row.UserID]
			if m == nil {
				m = &clientsessions.MemberRow{Member: clientsessions.Member{UserID: row.UserID, Name: row.Name, Email: row.Email}}
				byUser[row.UserID] = m
				order = append(order, row.UserID)
				sessionsByUser[row.UserID] = map[int]int64{}
			}
			m.Cells = append(m.Cells, clientsessions.Cell{Hour: row.Hour, Sessions: row.Sessions, ActiveMinutes: row.ActiveMinutes})
			m.TotalActiveMinutes += row.ActiveMinutes
		}
		// Distinct sessions per member are counted once, not per hour.
		var perUser []struct {
			UserID   uint
			Sessions int64
		}
		if len(order) > 0 {
			if err := r.db.WithContext(ctx).Raw(`SELECT s.user_id, COUNT(*) AS sessions FROM client_sessions s WHERE `+windowSQL("s")+where+` GROUP BY 1`,
				append([]interface{}{q.StartDate, q.EndDate}, args...)...).Scan(&perUser).Error; err != nil {
				return nil, repoError(ctx, err)
			}
		}
		for _, p := range perUser {
			if m := byUser[p.UserID]; m != nil {
				m.Sessions = p.Sessions
			}
		}
		hm.Members = make([]clientsessions.MemberRow, 0, len(order))
		for _, id := range order {
			hm.Members = append(hm.Members, *byUser[id])
		}
	default:
		return nil, clientsessions.ErrGrain
	}
	return hm, nil
}

// kindSQL matches events of one canonical kind. Rows written before that schema change
// carry kind 'unknown' and are matched by their client name's tail instead,
// so a timeline of an older session does not go blank.
func kindSQL(kind string) string {
	return "(e.kind = '" + kind + "' OR (e.kind = 'unknown' AND e.name LIKE '%." + kind + "'))"
}

// Attribute completes the metered figures the rows already carry (the
// reconciler's rollup) with the one thing the rollup cannot know per
// row: whether a WINDOW-matched session overlapped another session of the
// same owner and key, which makes its share an upper bound. It reads
// client_sessions only and writes nothing.
func (r *Repository) Attribute(ctx context.Context, sessions []clientsessions.Session) error {
	if len(sessions) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	index := map[string]int{}
	ids := make([]string, 0, len(sessions))
	for i := range sessions {
		if sessions[i].Attribution.Method == "" {
			sessions[i].Attribution.Method = clientsessions.LinkNone
		}
		if sessions[i].LinkQuality == clientsessions.LinkWindow && sessions[i].APIKeyID != "" {
			ids = append(ids, sessions[i].ID)
			index[sessions[i].ID] = i
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var overlapping []string
	err := r.db.WithContext(ctx).Raw(`SELECT DISTINCT a.id FROM client_sessions a
 JOIN client_sessions b ON b.organization_id = a.organization_id AND b.user_id = a.user_id AND b.api_key_id = a.api_key_id AND b.id <> a.id AND b.source <> 'api'
      AND b.started_at < a.last_seen_at + make_interval(secs => ?) AND b.last_seen_at + make_interval(secs => ?) > a.started_at
 WHERE a.id = ANY(?::text[])`, clientsessions.AttributionSlack.Seconds(), clientsessions.AttributionSlack.Seconds(), pq.Array(ids)).Scan(&overlapping).Error
	if err != nil {
		return repoError(ctx, err)
	}
	for _, id := range overlapping {
		sessions[index[id]].Attribution.Overlapping = true
	}
	return nil
}
