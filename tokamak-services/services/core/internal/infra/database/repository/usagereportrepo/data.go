package usagereportrepo

import (
	"context"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/usagereport"
)

// Every usage read below is confined to one organization and one half-open
// month on the raw fact table, which the monthly token_usage partitions
// prune to a single partition.

func (r *Repository) Organization(ctx context.Context, orgID uint) (usagereport.OrgInfo, error) {
	var rows []struct {
		ID        uint
		PublicID  string
		Name      string
		CreatedAt time.Time
		Members   int64
	}
	if err := r.conn(ctx).Raw(`
		SELECT o.id, o.public_id, o.name, o.created_at,
		       (SELECT count(*) FROM organization_members m WHERE m.organization_id = o.id) AS members
		  FROM organizations o WHERE o.id = ?`, orgID).Scan(&rows).Error; err != nil {
		return usagereport.OrgInfo{}, err
	}
	if len(rows) == 0 {
		return usagereport.OrgInfo{}, usagereport.ErrNotFound
	}
	o := rows[0]
	return usagereport.OrgInfo{ID: o.ID, PublicID: o.PublicID, Name: o.Name, CreatedAt: o.CreatedAt, Members: o.Members}, nil
}

func (r *Repository) Totals(ctx context.Context, orgID uint, start, end time.Time) (usagereport.Totals, error) {
	var t usagereport.Totals
	// Active members are people: an organization's agents are
	// counted apart, since the roster they are compared with has no agents.
	err := r.conn(ctx).Raw(`
		WITH principals AS (
			SELECT DISTINCT user_id FROM token_usage
			 WHERE organization_id = ? AND created_at >= ? AND created_at < ? AND COALESCE(user_id, '') <> ''),
		agents AS (
			SELECT count(*) AS n FROM principals p JOIN users u ON u.id::text = p.user_id
			 WHERE u.auth_provider = 'service_account')
		SELECT count(*) AS requests,
		       COALESCE(sum(prompt_tokens), 0) AS input_tokens,
		       COALESCE(sum(completion_tokens), 0) AS output_tokens,
		       COALESCE(sum(total_tokens), 0) AS total_tokens,
		       COALESCE(sum(cache_read_tokens), 0) AS cache_read_tokens,
		       COALESCE(sum(cache_creation_tokens), 0) AS cache_write_tokens,
		       COALESCE(sum(estimated_cost_usd), 0) AS cost_usd,
		       count(DISTINCT NULLIF(user_id, '')) - (SELECT n FROM agents) AS active_members,
		       (SELECT n FROM agents) AS active_agents,
		       count(DISTINCT api_key_id) AS active_keys,
		       count(DISTINCT model) AS model_ids,
		       count(api_key_id) AS key_rows,
		       count(team_id) AS team_rows,
		       count(duration_ms) AS latency_rows
		  FROM token_usage
		 WHERE organization_id = ? AND created_at >= ? AND created_at < ?`, orgID, start, end, orgID, start, end).Scan(&t).Error
	return t, err
}

func (r *Repository) Daily(ctx context.Context, orgID uint, start, end time.Time) ([]usagereport.DayRow, error) {
	var rows []usagereport.DayRow
	err := r.conn(ctx).Raw(`
		SELECT date_trunc('day', created_at AT TIME ZONE 'UTC') AS day, count(*) AS requests,
		       COALESCE(sum(estimated_cost_usd), 0) AS cost_usd
		  FROM token_usage
		 WHERE organization_id = ? AND created_at >= ? AND created_at < ?
		 GROUP BY 1 ORDER BY 1`, orgID, start, end).Scan(&rows).Error
	for i := range rows {
		d := rows[i].Day
		rows[i].Day = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	}
	return rows, err
}

func (r *Repository) Teams(ctx context.Context, orgID uint, start, end time.Time) ([]usagereport.TeamUsage, error) {
	var rows []usagereport.TeamUsage
	err := r.conn(ctx).Raw(`
		SELECT COALESCE(t.team_id, 0) AS team_id, COALESCE(tm.name, '') AS name, count(*) AS requests,
		       COALESCE(sum(t.total_tokens), 0) AS tokens, COALESCE(sum(t.estimated_cost_usd), 0) AS cost_usd,
		       count(DISTINCT NULLIF(t.user_id, '')) AS members_using
		  FROM token_usage t LEFT JOIN teams tm ON tm.id = t.team_id
		 WHERE t.organization_id = ? AND t.created_at >= ? AND t.created_at < ?
		 GROUP BY 1, 2 ORDER BY 5 DESC`, orgID, start, end).Scan(&rows).Error
	return rows, err
}

func (r *Repository) TeamRoster(ctx context.Context, orgID uint) ([]usagereport.TeamRoster, error) {
	var rows []usagereport.TeamRoster
	err := r.conn(ctx).Raw(`
		SELECT t.id AS team_id, t.name, count(m.user_id) AS members
		  FROM teams t LEFT JOIN team_members m ON m.team_id = t.id
		 WHERE t.organization_id = ? AND t.archived_at IS NULL
		 GROUP BY t.id, t.name ORDER BY t.name`, orgID).Scan(&rows).Error
	return rows, err
}

func (r *Repository) Models(ctx context.Context, orgID uint, start, end time.Time) ([]usagereport.ModelUsage, error) {
	var rows []struct {
		Model            string
		Providers        string
		Requests         int64
		InputTokens      int64
		OutputTokens     int64
		CacheReadTokens  int64
		CacheWriteTokens int64
		CostUSD          decimal.Decimal
	}
	err := r.conn(ctx).Raw(`
		SELECT COALESCE(model, '') AS model, COALESCE(string_agg(DISTINCT provider, ','), '') AS providers, count(*) AS requests,
		       COALESCE(sum(prompt_tokens), 0) AS input_tokens, COALESCE(sum(completion_tokens), 0) AS output_tokens,
		       COALESCE(sum(cache_read_tokens), 0) AS cache_read_tokens,
		       COALESCE(sum(cache_creation_tokens), 0) AS cache_write_tokens,
		       COALESCE(sum(estimated_cost_usd), 0) AS cost_usd
		  FROM token_usage
		 WHERE organization_id = ? AND created_at >= ? AND created_at < ?
		 GROUP BY 1`, orgID, start, end).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]usagereport.ModelUsage, 0, len(rows))
	for _, m := range rows {
		var providers []string
		if m.Providers != "" {
			providers = strings.Split(m.Providers, ",")
		}
		out = append(out, usagereport.ModelUsage{Model: m.Model, Providers: providers, Requests: m.Requests,
			InputTokens: m.InputTokens, OutputTokens: m.OutputTokens, CacheReadTokens: m.CacheReadTokens,
			CacheWriteTokens: m.CacheWriteTokens, CostUSD: m.CostUSD})
	}
	return out, nil
}

func (r *Repository) Members(ctx context.Context, orgID uint, start, end time.Time) ([]usagereport.MemberUsage, error) {
	var rows []usagereport.MemberUsage
	err := r.conn(ctx).Raw(`
		WITH s AS (
			SELECT user_id, count(*) AS requests, COALESCE(sum(total_tokens), 0) AS total_tokens,
			       COALESCE(sum(cache_read_tokens), 0) AS cache_read_tokens,
			       COALESCE(sum(estimated_cost_usd), 0) AS cost_usd,
			       mode() WITHIN GROUP (ORDER BY team_id) AS team_id
			  FROM token_usage
			 WHERE organization_id = ? AND created_at >= ? AND created_at < ? AND COALESCE(user_id, '') <> ''
			 GROUP BY user_id)
		SELECT s.user_id, COALESCE(u.name, '') AS name, COALESCE(u.email, '') AS email, COALESCE(tm.name, '') AS team,
		       COALESCE(u.auth_provider = 'service_account', false) AS agent,
		       s.requests, s.total_tokens, s.cache_read_tokens, s.cost_usd
		  FROM s
		  LEFT JOIN users u ON u.id::text = s.user_id
		  LEFT JOIN teams tm ON tm.id = s.team_id`, orgID, start, end).Scan(&rows).Error
	return rows, err
}

func (r *Repository) Sessions(ctx context.Context, orgID uint, start, end time.Time) (usagereport.SessionTotals, error) {
	// Scanned flat: gorm reads the Clients slice as a relation and refuses it.
	var row struct {
		Sessions       int64
		Members        int64
		Commits        int64
		PullRequests   int64
		LinesAdded     int64
		ActiveSeconds  float64
		RebuiltFromAPI int64
		MeteredCostUSD decimal.Decimal
	}
	err := r.conn(ctx).Raw(`
		SELECT count(*) AS sessions, count(DISTINCT user_id) AS members,
		       COALESCE(sum(commits), 0) AS commits, COALESCE(sum(pull_requests), 0) AS pull_requests,
		       COALESCE(sum(lines_added), 0) AS lines_added, COALESCE(sum(active_seconds), 0) AS active_seconds,
		       count(*) FILTER (WHERE source = 'api') AS rebuilt_from_api,
		       COALESCE(sum(metered_cost_usd), 0) AS metered_cost_usd
		  FROM client_sessions
		 WHERE organization_id = ? AND started_at >= ? AND started_at < ?`, orgID, start, end).Scan(&row).Error
	st := usagereport.SessionTotals{Sessions: row.Sessions, Members: row.Members, Commits: row.Commits, PullRequests: row.PullRequests,
		LinesAdded: row.LinesAdded, ActiveSeconds: row.ActiveSeconds, RebuiltFromAPI: row.RebuiltFromAPI, MeteredCostUSD: row.MeteredCostUSD}
	if err != nil {
		return st, err
	}
	var clients []usagereport.ClientUsage
	err = r.conn(ctx).Raw(`
		SELECT COALESCE(NULLIF(client_name, ''), 'unknown') AS client, count(*) AS sessions,
		       count(DISTINCT user_id) AS members, COALESCE(sum(metered_cost_usd), 0) AS metered_cost
		  FROM client_sessions
		 WHERE organization_id = ? AND started_at >= ? AND started_at < ?
		 GROUP BY 1 ORDER BY 2 DESC`, orgID, start, end).Scan(&clients).Error
	st.Clients = clients
	return st, err
}
