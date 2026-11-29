// Package insightsummaryrepo persists Insights summaries and durable session
// claims (prompt-summary and scope-digest tables): prompt captures, summaries, scope digests and leases.
// Scoped reads agree with client_sessions organization and user ownership.
package insightsummaryrepo

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/tokenusage"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) insightsummary.Store { return &Repository{db: db} }

const queryTimeout = 15 * time.Second

func repoError(ctx context.Context, err error) error {
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "insights summaries unavailable", "4e7a91c2-0b6d-4c3f-8e21-7f5a9d3b6c10")
}

func (r *Repository) SessionFacts(ctx context.Context, sessionID string) (*insightsummary.SessionFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		ID             string
		OrganizationID uint
		UserID         uint
		ClientName     string
		Models         pq.StringArray `gorm:"type:text[]"`
		Repository     string
		StartedAt      time.Time
		LastSeenAt     time.Time
		Prompts        int64
		APIRequests    int64
		APIErrors      int64
		LinesAdded     int64
		LinesRemoved   int64
		Commits        int64
		PullRequests   int64
		ActiveSeconds  float64
	}
	err := r.db.WithContext(ctx).Raw(`SELECT id, organization_id, user_id, client_name, models, repository, started_at, last_seen_at, prompts, api_requests, api_errors,
 lines_added, lines_removed, commits, pull_requests, active_seconds FROM client_sessions WHERE id = ?`, sessionID).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	return &insightsummary.SessionFacts{SessionID: row.ID, OrganizationID: row.OrganizationID, UserID: row.UserID, Client: row.ClientName, Models: []string(row.Models),
		Repository: row.Repository, StartedAt: row.StartedAt.UTC(), LastSeenAt: row.LastSeenAt.UTC(), Prompts: row.Prompts, APIRequests: row.APIRequests, APIErrors: row.APIErrors,
		LinesAdded: row.LinesAdded, LinesRemoved: row.LinesRemoved, Commits: row.Commits, PullRequests: row.PullRequests, ActiveSeconds: row.ActiveSeconds}, nil
}

func (r *Repository) Captures(ctx context.Context, sessionID string) ([]insightsummary.Capture, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		ID         int64
		OccurredAt time.Time
		Prompt     string
	}
	err := r.db.WithContext(ctx).Raw(`SELECT c.id, c.occurred_at, c.prompt FROM client_prompt_captures c
 JOIN client_sessions s ON s.id = c.session_row_id AND s.organization_id = c.organization_id AND s.user_id = c.user_id
 WHERE c.session_row_id = ? ORDER BY c.occurred_at, c.id LIMIT 500`, sessionID).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make([]insightsummary.Capture, 0, len(rows))
	for _, row := range rows {
		out = append(out, insightsummary.Capture{ID: row.ID, OccurredAt: row.OccurredAt.UTC(), Prompt: row.Prompt})
	}
	return out, nil
}

func (r *Repository) ToolEvents(ctx context.Context, f *insightsummary.SessionFacts) ([]insightsummary.ToolEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var sessionID string
	if err := r.db.WithContext(ctx).Raw(`SELECT session_id FROM client_sessions WHERE id = ? AND organization_id = ? AND user_id = ?`, f.SessionID, f.OrganizationID, f.UserID).Scan(&sessionID).Error; err != nil {
		return nil, repoError(ctx, err)
	}
	var rows []struct {
		At   time.Time
		Tool string
	}
	err := r.db.WithContext(ctx).Raw(`SELECT e.occurred_at AS at, e.attrs->>'tool_name' AS tool FROM client_telemetry_events e
 WHERE e.user_id = ? AND e.session_id = ? AND e.organization_id = ? AND e.occurred_at >= ? AND e.occurred_at <= ?
   AND e.signal = 'logs' AND e.name LIKE '%.tool_result' AND jsonb_exists(e.attrs, 'tool_name')
 ORDER BY e.occurred_at LIMIT 5000`, f.UserID, sessionID, f.OrganizationID, f.StartedAt, f.LastSeenAt).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make([]insightsummary.ToolEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, insightsummary.ToolEvent{At: row.At.UTC(), Tool: row.Tool})
	}
	return out, nil
}

func (r *Repository) GetSessionSummary(ctx context.Context, organizationID uint, sessionID string) (*insightsummary.SessionSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		SessionRowID   string
		OrganizationID uint
		UserID         uint
		Summary        string
		Themes         pq.StringArray `gorm:"type:text[]"`
		Requests       string
		PromptsCovered int64
		PromptsPending int64
		Model          string
		GeneratedAt    time.Time
	}
	err := r.db.WithContext(ctx).Raw(`SELECT session_row_id, organization_id, user_id, summary, themes, requests::text AS requests, prompts_covered, prompts_pending, model, generated_at
 FROM client_session_summaries x WHERE session_row_id = ? AND organization_id = ?
 AND EXISTS (SELECT 1 FROM client_sessions s WHERE s.id = x.session_row_id AND s.organization_id = x.organization_id AND s.user_id = x.user_id)`, sessionID, organizationID).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	out := &insightsummary.SessionSummary{SessionID: row.SessionRowID, OrganizationID: row.OrganizationID, UserID: row.UserID, Summary: row.Summary, Themes: []string(row.Themes),
		PromptsCovered: row.PromptsCovered, PromptsPending: row.PromptsPending, Model: row.Model, GeneratedAt: row.GeneratedAt.UTC()}
	if row.Requests != "" {
		_ = json.Unmarshal([]byte(row.Requests), &out.Requests)
	}
	return out, nil
}

func (r *Repository) SessionsForDigest(ctx context.Context, req insightsummary.DigestRequest) ([]insightsummary.SessionForDigest, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	scope := ""
	args := []interface{}{req.OrganizationID, req.Start, req.End}
	switch req.ScopeKind {
	case insightsummary.ScopeMember:
		scope = " AND s.user_id = ?"
		args = append(args, req.ScopeID)
	case insightsummary.ScopeTeam:
		scope = " AND s.team_id = ?"
		args = append(args, req.ScopeID)
	default:
		// organization scope adds no filter
	}
	var rows []struct {
		ID            string
		UserID        uint
		UserName      string
		UserEmail     string
		TeamName      string
		Repository    string
		StartedAt     time.Time
		LastSeenAt    time.Time
		Prompts       int64
		Commits       int64
		PullRequests  int64
		LinesAdded    int64
		LinesRemoved  int64
		ActiveSeconds float64
		Summary       string
		Themes        pq.StringArray `gorm:"type:text[]"`
		GeneratedAt   *time.Time
	}
	err := r.db.WithContext(ctx).Raw(`SELECT s.id, s.user_id, COALESCE(u.name,'') AS user_name, COALESCE(u.email,'') AS user_email, COALESCE(t.name,'') AS team_name,
 COALESCE(s.repository,'') AS repository, s.started_at, s.last_seen_at, s.prompts, s.commits, s.pull_requests, s.lines_added, s.lines_removed,
 COALESCE(s.active_seconds, 0) AS active_seconds, COALESCE(x.summary,'') AS summary, COALESCE(x.themes, '{}'::text[]) AS themes, x.generated_at
 FROM client_sessions s JOIN users u ON u.id = s.user_id LEFT JOIN teams t ON t.id = s.team_id
 LEFT JOIN client_session_summaries x ON x.session_row_id = s.id
 WHERE s.organization_id = ? AND s.last_seen_at >= ? AND s.started_at < ?
   AND u.auth_provider IS DISTINCT FROM 'service_account'`+scope+` ORDER BY s.started_at LIMIT 2000`, args...).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make([]insightsummary.SessionForDigest, 0, len(rows))
	for _, row := range rows {
		name := row.UserName
		if name == "" {
			name = row.UserEmail
		}
		s := insightsummary.SessionForDigest{UserName: name, TeamName: row.TeamName, Repository: row.Repository, StartedAt: row.StartedAt.UTC(), LastSeenAt: row.LastSeenAt.UTC(),
			Commits: row.Commits, Prompts: row.Prompts, PullRequests: row.PullRequests, LinesAdded: row.LinesAdded, LinesRemoved: row.LinesRemoved, ActiveSeconds: row.ActiveSeconds}
		s.SessionID, s.UserID, s.OrganizationID, s.Summary, s.Themes = row.ID, row.UserID, req.OrganizationID, row.Summary, []string(row.Themes)
		if row.GeneratedAt != nil {
			s.GeneratedAt = row.GeneratedAt.UTC()
		}
		out = append(out, s)
	}
	return out, nil
}

func (r *Repository) GetDigest(ctx context.Context, req insightsummary.DigestRequest) (*insightsummary.Digest, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		Headline           string
		Highlights         string
		SourceFingerprint  string
		Summary            string
		Themes             string
		ByDay              string
		Sessions           int64
		Prompts            int64
		SummarisedSessions int64
		Model              string
		GeneratedAt        time.Time
	}
	err := r.db.WithContext(ctx).Raw(`SELECT headline, highlights::text AS highlights, source_fingerprint, summary, themes::text AS themes, by_day::text AS by_day,
 sessions, prompts, summarised_sessions, model, generated_at
 FROM insights_digests WHERE organization_id = ? AND scope_kind = ? AND scope_id = ? AND tz_offset_minutes = ? AND period_start = ? AND period_end = ?`,
		req.OrganizationID, string(req.ScopeKind), req.ScopeID, req.TZOffsetMinutes, req.Start, req.End).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	row := rows[0]
	d := &insightsummary.Digest{OrganizationID: req.OrganizationID, ScopeKind: req.ScopeKind, ScopeID: req.ScopeID,
		Period: tokenusage.Period{StartDate: req.Start, EndDate: req.End}, TZOffsetMinutes: req.TZOffsetMinutes, Headline: row.Headline, Summary: row.Summary,
		SourceFingerprint: row.SourceFingerprint, Sessions: row.Sessions, Prompts: row.Prompts, SummarisedSessions: row.SummarisedSessions, Model: row.Model,
		GeneratedAt: row.GeneratedAt.UTC(), Highlights: []insightsummary.Highlight{}, Themes: []insightsummary.Theme{}, ByDay: []insightsummary.DayLine{}}
	_ = json.Unmarshal([]byte(row.Highlights), &d.Highlights)
	_ = json.Unmarshal([]byte(row.Themes), &d.Themes)
	_ = json.Unmarshal([]byte(row.ByDay), &d.ByDay)
	if d.Highlights == nil {
		d.Highlights = []insightsummary.Highlight{}
	}
	if d.Themes == nil {
		d.Themes = []insightsummary.Theme{}
	}
	if d.ByDay == nil {
		d.ByDay = []insightsummary.DayLine{}
	}
	// summarised_sessions is the count AT GENERATION: the service
	// compares it with the current count to decide whether the cache holds.
	return d, nil
}

func (r *Repository) PutDigest(ctx context.Context, d *insightsummary.Digest) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	themes, _ := json.Marshal(d.Themes)
	highlights, _ := json.Marshal(d.Highlights)
	// Day lines are not stored with the period: their counters are read live
	// and their text lives in insights_day_digests.
	err := r.db.WithContext(ctx).Exec(`INSERT INTO insights_digests (organization_id, scope_kind, scope_id, tz_offset_minutes, period_start, period_end, headline, highlights, source_fingerprint,
   summary, themes, by_day, sessions, prompts, summarised_sessions, model, generated_at)
 VALUES (?,?,?,?,?,?,?,?::jsonb,?,?,?::jsonb,'[]'::jsonb,?,?,?,?,?)
 ON CONFLICT ON CONSTRAINT insights_digests_scope DO UPDATE SET headline = EXCLUDED.headline, highlights = EXCLUDED.highlights, source_fingerprint = EXCLUDED.source_fingerprint,
   summary = EXCLUDED.summary, themes = EXCLUDED.themes, by_day = EXCLUDED.by_day, sessions = EXCLUDED.sessions, prompts = EXCLUDED.prompts,
   summarised_sessions = EXCLUDED.summarised_sessions, model = EXCLUDED.model, generated_at = EXCLUDED.generated_at`,
		d.OrganizationID, string(d.ScopeKind), d.ScopeID, d.TZOffsetMinutes, d.Period.StartDate, d.Period.EndDate, d.Headline, string(highlights), d.SourceFingerprint,
		d.Summary, string(themes), d.Sessions, d.Prompts, d.SummarisedSessions, d.Model, d.GeneratedAt).Error
	if err != nil {
		return repoError(ctx, err)
	}
	return nil
}

func (r *Repository) GetDayDigests(ctx context.Context, req insightsummary.DigestRequest, days []string) (map[string]*insightsummary.DayDigest, error) {
	out := map[string]*insightsummary.DayDigest{}
	if len(days) == 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		Day                string
		Headline           string
		Bullets            string
		Themes             string
		Sessions           int64
		SummarisedSessions int64
		Model              string
		GeneratedAt        time.Time
	}
	err := r.db.WithContext(ctx).Raw(`SELECT to_char(day, 'YYYY-MM-DD') AS day, headline, bullets::text AS bullets, themes::text AS themes, sessions, summarised_sessions, model, generated_at
 FROM insights_day_digests WHERE organization_id = ? AND scope_kind = ? AND scope_id = ? AND tz_offset_minutes = ? AND day = ANY (?::date[])`,
		req.OrganizationID, string(req.ScopeKind), req.ScopeID, req.TZOffsetMinutes, pq.StringArray(days)).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	for _, row := range rows {
		d := &insightsummary.DayDigest{OrganizationID: req.OrganizationID, ScopeKind: req.ScopeKind, ScopeID: req.ScopeID, TZOffsetMinutes: req.TZOffsetMinutes,
			Day: row.Day, Headline: row.Headline, Sessions: row.Sessions, SummarisedSessions: row.SummarisedSessions, Model: row.Model, GeneratedAt: row.GeneratedAt.UTC()}
		_ = json.Unmarshal([]byte(row.Bullets), &d.Bullets)
		_ = json.Unmarshal([]byte(row.Themes), &d.Themes)
		out[row.Day] = d
	}
	return out, nil
}

func (r *Repository) PutDayDigest(ctx context.Context, d *insightsummary.DayDigest) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	bullets, _ := json.Marshal(nonNilStrings(d.Bullets))
	themes, _ := json.Marshal(nonNilStrings(d.Themes))
	err := r.db.WithContext(ctx).Exec(`INSERT INTO insights_day_digests (organization_id, scope_kind, scope_id, tz_offset_minutes, day, headline, bullets, themes, sessions, summarised_sessions, model, generated_at)
 VALUES (?,?,?,?,?::date,?,?::jsonb,?::jsonb,?,?,?,?)
 ON CONFLICT ON CONSTRAINT insights_day_digests_scope DO UPDATE SET headline = EXCLUDED.headline, bullets = EXCLUDED.bullets, themes = EXCLUDED.themes,
   sessions = EXCLUDED.sessions, summarised_sessions = EXCLUDED.summarised_sessions, model = EXCLUDED.model, generated_at = EXCLUDED.generated_at`,
		d.OrganizationID, string(d.ScopeKind), d.ScopeID, d.TZOffsetMinutes, d.Day, d.Headline, string(bullets), string(themes), d.Sessions, d.SummarisedSessions, d.Model, d.GeneratedAt).Error
	if err != nil {
		return repoError(ctx, err)
	}
	return nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// SweepCaptures drops prompt text past retention: unsummarised captures and
// staged request prompts never adopted. Adopted staged rows hold no
// text; they are the replay ledger and go only when their session row has.
func (r *Repository) SweepCaptures(ctx context.Context, before time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	res := r.db.WithContext(ctx).Exec(`DELETE FROM client_prompt_captures WHERE created_at < ?`, before)
	if res.Error != nil {
		return 0, repoError(ctx, res.Error)
	}
	staged := r.db.WithContext(ctx).Exec(`DELETE FROM request_prompt_captures WHERE adopted_at IS NULL AND created_at < ?`, before)
	if staged.Error != nil {
		return res.RowsAffected, repoError(ctx, staged.Error)
	}
	ledger := r.db.WithContext(ctx).Exec(`DELETE FROM request_prompt_captures r WHERE r.adopted_at IS NOT NULL AND r.created_at < ?
   AND NOT EXISTS (SELECT 1 FROM client_sessions s WHERE s.id = r.session_row_id)`, before)
	if ledger.Error != nil {
		return res.RowsAffected + staged.RowsAffected, repoError(ctx, ledger.Error)
	}
	return res.RowsAffected + staged.RowsAffected, nil
}

// PromptsWaiting reports whether a summary may still come: a captured
// prompt, a staged request prompt not yet adopted, or a session with
// telemetry, whose prompts can arrive with a later export. Only a
// request-derived session with none of these has no prompt source.
func (r *Repository) PromptsWaiting(ctx context.Context, organizationID uint, sessionID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var waiting bool
	err := r.db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM client_prompt_captures WHERE session_row_id = ? AND organization_id = ?)
 OR EXISTS (SELECT 1 FROM request_prompt_captures WHERE session_row_id = ? AND organization_id = ? AND adopted_at IS NULL)
 OR EXISTS (SELECT 1 FROM client_sessions WHERE id = ? AND organization_id = ? AND source <> 'api')`,
		sessionID, organizationID, sessionID, organizationID, sessionID, organizationID).Scan(&waiting).Error
	if err != nil {
		return false, repoError(ctx, err)
	}
	return waiting, nil
}

// adoptBatch bounds one adoption pass.
const adoptBatch = 2000

// AdoptRequestPrompts moves staged request prompts whose session row
// now exists into client_prompt_captures, where the summariser reads them,
// marks them adopted and blanks their text. The text-free staged row stays as
// the replay ledger: the same turn resent later conflicts on event_id there
// and is never adopted twice.
//
// A prompt sent while a telemetry session of the same owner and key was open
// (the reconciler's window rule: started_at <= t < last_seen_at + slack) is
// that session's to summarise from its own export, so it is retired — marked
// and blanked — without becoming a capture. Its request window-joins that
// session, and summarising it again on a conversation session would count
// the work twice.
// A session that already has a summary gets its pending count raised, as an
// ingested telemetry prompt does, so the summariser revisits it.
func (r *Repository) AdoptRequestPrompts(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	adopted := 0
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		var rows []struct {
			SessionRowID string
			N            int
		}
		err := tx.Raw(`WITH picked AS (
   SELECT r.event_id, r.organization_id, r.user_id, r.session_row_id, r.occurred_at, r.prompt,
          EXISTS (SELECT 1 FROM client_sessions t
                   WHERE t.organization_id = s.organization_id AND t.user_id = s.user_id AND t.api_key_id = s.api_key_id
                     AND t.source <> 'api' AND r.occurred_at >= t.started_at
                     AND r.occurred_at < t.last_seen_at + make_interval(secs => ?)) AS covered
     FROM request_prompt_captures r
     JOIN client_sessions s ON s.id = r.session_row_id AND s.organization_id = r.organization_id AND s.user_id = r.user_id
    WHERE r.adopted_at IS NULL
    ORDER BY r.created_at
    LIMIT ? FOR UPDATE OF r SKIP LOCKED),
 marked AS (
   UPDATE request_prompt_captures r SET adopted_at = now(), prompt = NULL FROM picked p WHERE r.event_id = p.event_id),
 stored AS (
   INSERT INTO client_prompt_captures (event_id, organization_id, user_id, session_row_id, occurred_at, prompt)
   SELECT event_id, organization_id, user_id, session_row_id, occurred_at, prompt FROM picked WHERE NOT covered
   ON CONFLICT (event_id) DO NOTHING RETURNING session_row_id)
 SELECT session_row_id, count(*)::int AS n FROM stored GROUP BY session_row_id ORDER BY session_row_id`,
			clientsessions.AttributionSlack.Seconds(), adoptBatch).Scan(&rows).Error
		if err != nil {
			return err
		}
		for _, row := range rows {
			adopted += row.N
			if err := tx.Exec(`UPDATE client_session_summaries SET prompts_pending = prompts_pending + ?, updated_at = now() WHERE session_row_id = ?`, row.N, row.SessionRowID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, repoError(ctx, err)
	}
	return adopted, nil
}
