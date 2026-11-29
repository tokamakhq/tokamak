// Package persondirectoryrepo is the Postgres half of the People directory.
//
// Two rules shape every query here.
//
//  1. token_usage.user_id is varchar, and the fact table is partitioned by
//     created_at. Every cast is guarded by `user_id ~ '^[0-9]+$'` — an
//     unguarded CAST aborts the whole statement on the first non-numeric
//     principal id (service accounts write those) — and every scan over the
//     fact table carries a created_at bound so partition pruning applies.
//     Window totals come from token_usage_daily, which is small; only the
//     things a rollup cannot answer (status codes, client names, the last few
//     minutes) touch token_usage itself, and then only over a short window.
//
//  2. Auth owns keys, leases and suspension. Nothing in this file reads them.
package persondirectoryrepo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/persondirectory"
)

type Repository struct {
	db *gorm.DB
}

var _ persondirectory.Repository = (*Repository)(nil)

func New(db *gorm.DB) persondirectory.Repository {
	return &Repository{db: db}
}

// recentWindow is how far back the queries that need minute precision are
// allowed to scan the fact table. Anything older is answered from the daily
// rollup at day precision, which is all the UI renders for it anyway
// ("16 d ago").
const recentWindow = 7 * 24 * time.Hour

// ─── login history ───────────────────────────────────────────────────

// RecordLogin appends a session start unless an equivalent one landed inside
// window.
//
// The de-duplication is a conditional INSERT rather than a read-then-write:
// two tabs bootstrapping at the same instant would both see "no recent row"
// and both insert. `WHERE NOT EXISTS` inside the INSERT makes the check and
// the write one statement, so the loser writes nothing.
func (r *Repository) RecordLogin(ctx context.Context, ev persondirectory.LoginEvent, window time.Duration) (bool, error) {
	if r == nil || r.db == nil || ev.UserID == 0 {
		return false, nil
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = time.Now().UTC()
	}
	// The dedupe guard is decided HERE rather than in SQL. Passing the window
	// as a parameter (`WHERE ? <= 0 OR NOT EXISTS ...`) made Postgres infer
	// int4 for it, and a Duration in nanoseconds overflows that — the insert
	// failed for every caller that asked for de-duplication at all.
	insert := `
INSERT INTO login_events (user_id, occurred_at, method, provider, client_name, ip_hash, user_agent, actor_user_id)
SELECT ?, ?, ?, ?, ?, ?, ?, ?`
	args := []any{
		ev.UserID, ev.OccurredAt, ev.Method, ev.Provider,
		ev.ClientName, ev.IPHash, ev.UserAgent, ev.ActorUserID,
	}
	if window > 0 {
		// One statement, not read-then-write: two tabs bootstrapping at the
		// same instant would both see "no recent row" and both insert.
		insert += `
WHERE NOT EXISTS (
    SELECT 1 FROM login_events e
    WHERE e.user_id = ?
      AND e.method = ?
      AND e.occurred_at >= ?
)`
		args = append(args, ev.UserID, ev.Method, ev.OccurredAt.Add(-window))
	}

	tx := r.db.WithContext(ctx).Exec(insert, args...)
	if tx.Error != nil {
		return false, fmt.Errorf("record login event: %w", tx.Error)
	}
	return tx.RowsAffected > 0, nil
}

func (r *Repository) EarliestLogin(ctx context.Context) (*time.Time, error) {
	if r == nil || r.db == nil {
		return nil, nil
	}
	var out *time.Time
	if err := r.db.WithContext(ctx).
		Raw(`SELECT MIN(occurred_at) FROM login_events`).
		Scan(&out).Error; err != nil {
		return nil, fmt.Errorf("earliest login event: %w", err)
	}
	return out, nil
}

func (r *Repository) ListLoginEvents(ctx context.Context, userID uint, from, to time.Time, limit int) ([]persondirectory.LoginEvent, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	type row struct {
		ID          int64
		UserID      uint
		OccurredAt  time.Time
		Method      string
		Provider    string
		ClientName  string
		IPHash      string
		UserAgent   string
		ActorUserID *uint
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT id, user_id, occurred_at, method, provider, client_name, ip_hash, user_agent, actor_user_id
FROM login_events
WHERE user_id = ? AND occurred_at >= ? AND occurred_at <= ?
ORDER BY occurred_at DESC
LIMIT ?`, userID, from, to, limit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("list login events: %w", err)
	}
	out := make([]persondirectory.LoginEvent, 0, len(rows))
	for _, x := range rows {
		out = append(out, persondirectory.LoginEvent(x))
	}
	return out, nil
}

func (r *Repository) LoginCounts(ctx context.Context, userIDs []uint, from, to time.Time) (map[uint]int64, error) {
	out := map[uint]int64{}
	if r == nil || r.db == nil || len(userIDs) == 0 {
		return out, nil
	}
	type row struct {
		UserID uint
		N      int64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT user_id, COUNT(*) AS n
FROM login_events
WHERE user_id IN ? AND occurred_at >= ? AND occurred_at <= ?
GROUP BY user_id`, userIDs, from, to).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("login counts: %w", err)
	}
	for _, x := range rows {
		out[x.UserID] = x.N
	}
	return out, nil
}

// ─── the directory list ──────────────────────────────────────────────

// personRow is the flat projection the list and detail queries share.
type personRow struct {
	ID            uint
	Email         string
	Username      string
	Name          string
	Picture       string
	Provider      string
	CreatedAt     time.Time
	LastLoginAt   *time.Time
	LastRequestAt *time.Time
	LastSessionAt *time.Time
	LastClient    string
	// OrgDisabledAt is set only by the list query with an org filter.
	OrgDisabledAt *time.Time
}

// listCTE is the shared prelude: the three "when were they last seen" sources
// and the 24-hour failure counter the errors filter needs.
//
// The three sources are kept separate rather than pre-merged because the row
// has to say WHAT the person was last doing, not just when — "3 min ago ·
// request · Claude Code" is the useful cell, and a single GREATEST would lose
// which branch won.
const listCTE = `
WITH recent_requests AS (
    SELECT CAST(user_id AS BIGINT) AS uid,
           MAX(created_at)         AS last_at,
           (ARRAY_AGG(COALESCE(NULLIF(client_name, ''), '') ORDER BY created_at DESC))[1] AS last_client
    FROM token_usage
    WHERE created_at >= @recent_from
      AND user_id ~ '^[0-9]+$'
    GROUP BY 1
),
recent_sessions AS (
    SELECT user_id AS uid,
           MAX(last_seen_at) AS last_at,
           (ARRAY_AGG(client_name ORDER BY last_seen_at DESC))[1] AS last_client
    FROM client_sessions
    WHERE last_seen_at >= @recent_from
    GROUP BY 1
),
window_usage AS (
    SELECT CAST(user_id AS BIGINT) AS uid,
           MAX(usage_date)        AS last_day,
           SUM(request_count)     AS requests
    FROM token_usage_daily
    WHERE usage_date >= CAST(@window_from AS date)
      AND usage_date <= CAST(@window_to AS date)
      AND user_id ~ '^[0-9]+$'
    GROUP BY 1
),
failures AS (
    SELECT CAST(user_id AS BIGINT) AS uid,
           COUNT(*)                                  AS total,
           COUNT(*) FILTER (WHERE status >= 400)     AS failed
    FROM token_usage
    WHERE created_at >= @errors_from
      AND user_id ~ '^[0-9]+$'
    GROUP BY 1
)`

func (r *Repository) List(ctx context.Context, q persondirectory.ListQuery) (persondirectory.ListResult, error) {
	var out persondirectory.ListResult
	if r == nil || r.db == nil {
		return out, nil
	}

	where, args := listPredicate(q)
	args["recent_from"] = time.Now().UTC().Add(-recentWindow)
	args["errors_from"] = time.Now().UTC().Add(-24 * time.Hour)
	args["window_from"] = q.Window.Start
	args["window_to"] = q.Window.End

	countSQL := listCTE + `
SELECT COUNT(*)
FROM users u
LEFT JOIN recent_requests rr ON rr.uid = u.id
LEFT JOIN recent_sessions rs ON rs.uid = u.id
LEFT JOIN window_usage wu ON wu.uid = u.id
LEFT JOIN failures f ON f.uid = u.id
WHERE ` + where
	if err := r.db.WithContext(ctx).Raw(countSQL, args).Scan(&out.Total).Error; err != nil {
		return out, fmt.Errorf("count directory: %w", err)
	}
	if out.Total == 0 {
		out.People = []persondirectory.Person{}
		return out, nil
	}

	args["limit"] = q.Limit
	args["offset"] = q.Offset

	// With an org filter the row also carries the person's membership state
	// there.
	orgState := "CAST(NULL AS timestamptz)"
	if q.OrgID > 0 {
		orgState = `(SELECT om.disabled_at FROM organization_members om
        WHERE om.user_id = u.id AND om.organization_id = @org_id)`
	}

	pageSQL := listCTE + `
SELECT u.id,
       COALESCE(u.email, '')          AS email,
       COALESCE(u.username, '')       AS username,
       COALESCE(u.name, '')           AS name,
       COALESCE(u.picture, '')        AS picture,
       COALESCE(u.auth_provider, '')  AS provider,
       u.created_at,
       u.last_login_at,
       GREATEST(rr.last_at, CAST(wu.last_day AS timestamptz)) AS last_request_at,
       rs.last_at                                     AS last_session_at,
       COALESCE(NULLIF(rr.last_client, ''), rs.last_client, '') AS last_client,
       ` + orgState + ` AS org_disabled_at
FROM users u
LEFT JOIN recent_requests rr ON rr.uid = u.id
LEFT JOIN recent_sessions rs ON rs.uid = u.id
LEFT JOIN window_usage wu ON wu.uid = u.id
LEFT JOIN failures f ON f.uid = u.id
WHERE ` + where + `
ORDER BY ` + listOrder(q.Sort) + `
LIMIT @limit OFFSET @offset`

	var rows []personRow
	if err := r.db.WithContext(ctx).Raw(pageSQL, args).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("list directory: %w", err)
	}

	out.People = make([]persondirectory.Person, 0, len(rows))
	for _, x := range rows {
		p := toPerson(x)
		if q.OrgID > 0 {
			p.OrgState = &persondirectory.OrgMemberState{Disabled: x.OrgDisabledAt != nil, DisabledAt: x.OrgDisabledAt}
		}
		out.People = append(out.People, p)
	}
	return out, nil
}

func (r *Repository) Find(ctx context.Context, userID uint) (*persondirectory.Person, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	args := map[string]any{
		"recent_from": time.Now().UTC().Add(-recentWindow),
		"errors_from": time.Now().UTC().Add(-24 * time.Hour),
		// Detail reads the whole history for "last seen", not one window:
		// the page must be able to say "last request 4 months ago" rather
		// than showing a blank because the selected window is 30 days.
		"window_from": time.Now().UTC().AddDate(-5, 0, 0),
		"window_to":   time.Now().UTC(),
		"user_id":     userID,
	}
	sql := listCTE + `
SELECT u.id,
       COALESCE(u.email, '')          AS email,
       COALESCE(u.username, '')       AS username,
       COALESCE(u.name, '')           AS name,
       COALESCE(u.picture, '')        AS picture,
       COALESCE(u.auth_provider, '')  AS provider,
       u.created_at,
       u.last_login_at,
       GREATEST(rr.last_at, CAST(wu.last_day AS timestamptz)) AS last_request_at,
       rs.last_at                                     AS last_session_at,
       COALESCE(NULLIF(rr.last_client, ''), rs.last_client, '') AS last_client
FROM users u
LEFT JOIN recent_requests rr ON rr.uid = u.id
LEFT JOIN recent_sessions rs ON rs.uid = u.id
LEFT JOIN window_usage wu ON wu.uid = u.id
WHERE u.id = @user_id AND u.deleted_at IS NULL
LIMIT 1`

	var rows []personRow
	if err := r.db.WithContext(ctx).Raw(sql, args).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("find person: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	p := toPerson(rows[0])
	return &p, nil
}

// listPredicate builds the WHERE clause and its named arguments.
func listPredicate(q persondirectory.ListQuery) (string, map[string]any) {
	args := map[string]any{}
	// An organization's agent is mirrored here as its backing
	// principal; it is not a person, so the directory never lists it.
	clauses := []string{"u.deleted_at IS NULL", "u.auth_provider IS DISTINCT FROM 'service_account'"}

	if s := strings.TrimSpace(q.Search); s != "" {
		args["search"] = "%" + strings.ToLower(s) + "%"
		clauses = append(clauses, `(
    LOWER(COALESCE(u.email, '')) LIKE @search
 OR LOWER(COALESCE(u.username, '')) LIKE @search
 OR LOWER(COALESCE(u.name, '')) LIKE @search
)`)
	}

	if q.OrgID > 0 {
		args["org_id"] = q.OrgID
		// A member disabled in that organization is left out unless
		// the caller asks for them; every other filter (org_role, team) is
		// ANDed with this, so it narrows those too.
		active := "\n      AND om.disabled_at IS NULL"
		if q.IncludeDisabled {
			active = ""
		}
		clauses = append(clauses, `EXISTS (
    SELECT 1 FROM organization_members om
    WHERE om.user_id = u.id AND om.organization_id = @org_id`+active+`
)`)
	}

	if q.PersonalOnly {
		// "Individual" means: belongs to no real company. Someone with no
		// membership at all counts — they are as individual as it gets — so
		// this is a NOT EXISTS on non-personal orgs rather than an EXISTS on
		// personal ones.
		clauses = append(clauses, `NOT EXISTS (
    SELECT 1 FROM organization_members om
    JOIN organizations o ON o.id = om.organization_id
    WHERE om.user_id = u.id
      AND o.is_personal = false
      -- archived_at, not deleted_at: core's organizations table retires a
      -- tenant by archiving it and has no soft-delete column at all.
      AND o.archived_at IS NULL
)`)
	}

	// Suspension is auth's fact, handed in as a complete id set so the filter
	// lands in SQL rather than on an already-paginated page.
	if q.Suspended != nil {
		switch {
		case *q.Suspended && len(q.SuspendedIDs) == 0:
			// Nobody is suspended, so "suspended only" is the empty set. An
			// absent predicate here would return everybody.
			clauses = append(clauses, "false")
		case *q.Suspended:
			args["suspended_ids"] = q.SuspendedIDs
			// No parentheses around the placeholder: GORM expands a slice
			// named argument to `(1,2,3)` itself, and wrapping it again makes
			// a row constructor — Postgres then reports `integer = record`.
			clauses = append(clauses, "u.id IN @suspended_ids")
		case len(q.SuspendedIDs) > 0:
			args["suspended_ids"] = q.SuspendedIDs
			clauses = append(clauses, "u.id NOT IN @suspended_ids")
			// "enabled only" with nothing suspended needs no predicate at all.
		}
	}

	clauses = append(clauses, directoryFilterClauses(q, args)...)

	switch q.Activity {
	case persondirectory.FilterActiveToday:
		clauses = append(clauses,
			`GREATEST(u.last_login_at, rr.last_at, rs.last_at) >= date_trunc('day', now())`)
	case persondirectory.FilterIdle14d:
		clauses = append(clauses,
			`COALESCE(GREATEST(u.last_login_at, rr.last_at, rs.last_at, CAST(wu.last_day AS timestamptz)), u.created_at) < now() - interval '14 days'`)
	case persondirectory.FilterNeverLoggedIn:
		clauses = append(clauses, `u.last_login_at IS NULL
 AND NOT EXISTS (SELECT 1 FROM login_events le WHERE le.user_id = u.id)`)
	case persondirectory.FilterNeverRequested:
		clauses = append(clauses, `wu.uid IS NULL AND rr.uid IS NULL`)
	case persondirectory.FilterErrors24h:
		// A quarter of a person's traffic failing is the threshold the strip
		// counts and the chip filters on; below that a handful of 429s is
		// ordinary backpressure, not a fault worth surfacing.
		clauses = append(clauses, `f.failed > 0 AND f.failed::float8 / NULLIF(f.total, 0) >= 0.25`)
	}

	return strings.Join(clauses, "\n  AND "), args
}

func listOrder(sort string) string {
	switch sort {
	case persondirectory.SortCreated:
		return "u.created_at DESC NULLS LAST, u.id DESC"
	case persondirectory.SortRequests:
		return "COALESCE(wu.requests, 0) DESC, u.id DESC"
	case persondirectory.SortName:
		return "LOWER(COALESCE(NULLIF(u.name, ''), u.email, u.username, '')) ASC, u.id ASC"
	default:
		// NULLS LAST matters: people who have never been seen would otherwise
		// sort to the top of a "most recently active" list.
		return "GREATEST(u.last_login_at, rr.last_at, rs.last_at, CAST(wu.last_day AS timestamptz)) DESC NULLS LAST, u.id DESC"
	}
}

func toPerson(x personRow) persondirectory.Person {
	p := persondirectory.Person{
		ID:          x.ID,
		Email:       x.Email,
		Username:    x.Username,
		Name:        x.Name,
		Picture:     x.Picture,
		Provider:    x.Provider,
		CreatedAt:   x.CreatedAt,
		LastLoginAt: x.LastLoginAt,
		Enabled:     true,
	}
	p.LastActivity = latestActivity(x)
	return p
}

// latestActivity picks the most recent of the three sources and names it.
// A request beats a login at the same instant: "made a request" is the
// stronger statement about someone being at work.
func latestActivity(x personRow) persondirectory.Activity {
	var out persondirectory.Activity
	consider := func(at *time.Time, kind, client string) {
		if at == nil || at.IsZero() {
			return
		}
		if out.At == nil || at.After(*out.At) {
			t := *at
			out = persondirectory.Activity{At: &t, Kind: kind, Client: client}
		}
	}
	consider(x.LastLoginAt, persondirectory.KindLogin, "")
	consider(x.LastSessionAt, persondirectory.KindSession, x.LastClient)
	consider(x.LastRequestAt, persondirectory.KindRequest, x.LastClient)
	return out
}

// ─── enrichment ──────────────────────────────────────────────────────

func (r *Repository) Memberships(ctx context.Context, userIDs []uint) (map[uint][]persondirectory.Membership, error) {
	out := map[uint][]persondirectory.Membership{}
	if r == nil || r.db == nil || len(userIDs) == 0 {
		return out, nil
	}
	type row struct {
		UserID         uint
		OrganizationID uint
		PublicID       string
		Name           string
		Slug           string
		Role           string
		IsPersonal     bool
		IsOwner        bool
		JoinedAt       *time.Time
	}
	var rows []row
	// organizations.owner_id is the ownership fact, not the roster role
	// — a member row saying 'owner' and the org's owner_id
	// can disagree, and the column wins.
	if err := r.db.WithContext(ctx).Raw(`
SELECT om.user_id,
       o.id            AS organization_id,
       o.public_id,
       o.name,
       COALESCE(o.slug, '') AS slug,
       om.role,
       o.is_personal,
       (o.owner_id = om.user_id) AS is_owner,
       om.joined_at
FROM organization_members om
JOIN organizations o ON o.id = om.organization_id
WHERE om.user_id IN ?
ORDER BY o.is_personal ASC, o.name ASC`, userIDs).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("memberships: %w", err)
	}
	for _, x := range rows {
		out[x.UserID] = append(out[x.UserID], persondirectory.Membership{
			OrganizationID: x.OrganizationID,
			PublicID:       x.PublicID,
			Name:           x.Name,
			Slug:           x.Slug,
			Role:           x.Role,
			IsPersonal:     x.IsPersonal,
			IsOwner:        x.IsOwner,
			JoinedAt:       x.JoinedAt,
		})
	}
	return out, nil
}

func (r *Repository) UsageStats(ctx context.Context, userIDs []uint, w persondirectory.Window) (map[uint]persondirectory.UsageStat, error) {
	out := map[uint]persondirectory.UsageStat{}
	if r == nil || r.db == nil || len(userIDs) == 0 {
		return out, nil
	}
	type row struct {
		UID          int64
		Requests     int64
		Tokens       int64
		PromptTokens int64
		OutputTokens int64
		CostUSD      float64
		ActiveDays   int
		LastDay      *time.Time
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT CAST(user_id AS BIGINT)               AS uid,
       COALESCE(SUM(request_count), 0)       AS requests,
       COALESCE(SUM(total_tokens), 0)        AS tokens,
       COALESCE(SUM(total_prompt_tokens), 0) AS prompt_tokens,
       COALESCE(SUM(total_completion_tokens), 0) AS output_tokens,
       COALESCE(SUM(estimated_cost_usd), 0)  AS cost_usd,
       COUNT(DISTINCT usage_date)            AS active_days,
       MAX(usage_date)::timestamptz          AS last_day
FROM token_usage_daily
WHERE user_id ~ '^[0-9]+$'
  AND CAST(user_id AS BIGINT) IN ?
  AND usage_date >= ?::date
  AND usage_date <= ?::date
GROUP BY 1`, toInt64s(userIDs), w.Start, w.End).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("usage stats: %w", err)
	}
	for _, x := range rows {
		out[uint(x.UID)] = persondirectory.UsageStat{ //nolint:gosec // G115: database IDs are non-negative identity values
			Requests:     x.Requests,
			Tokens:       x.Tokens,
			PromptTokens: x.PromptTokens,
			OutputTokens: x.OutputTokens,
			CostUSD:      x.CostUSD,
			ActiveDays:   x.ActiveDays,
			LastRequest:  x.LastDay,
		}
	}
	return out, nil
}

func (r *Repository) ErrorStats(ctx context.Context, userIDs []uint, since time.Time) (map[uint]persondirectory.ErrorStat, error) {
	out := map[uint]persondirectory.ErrorStat{}
	if r == nil || r.db == nil || len(userIDs) == 0 {
		return out, nil
	}
	type row struct {
		UID            int64
		Total          int64
		Failed         int64
		DominantClass  string
		DominantStatus int
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT CAST(user_id AS BIGINT)            AS uid,
       COUNT(*)                            AS total,
       COUNT(*) FILTER (WHERE status >= 400) AS failed,
       COALESCE((ARRAY_AGG(COALESCE(error_class, '') ORDER BY created_at DESC)
                 FILTER (WHERE status >= 400 AND COALESCE(error_class, '') <> ''))[1], '') AS dominant_class,
       COALESCE((ARRAY_AGG(status ORDER BY created_at DESC)
                 FILTER (WHERE status >= 400))[1], 0) AS dominant_status
FROM token_usage
WHERE created_at >= ?
  AND user_id ~ '^[0-9]+$'
  AND CAST(user_id AS BIGINT) IN ?
GROUP BY 1`, since, toInt64s(userIDs)).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("error stats: %w", err)
	}
	for _, x := range rows {
		out[uint(x.UID)] = persondirectory.ErrorStat{ //nolint:gosec // G115: database IDs are non-negative identity values
			Total:          x.Total,
			Failed:         x.Failed,
			DominantClass:  x.DominantClass,
			DominantStatus: x.DominantStatus,
		}
	}
	return out, nil
}

func (r *Repository) Sparklines(ctx context.Context, userIDs []uint, days int) (map[uint][]int64, error) {
	out := map[uint][]int64{}
	if r == nil || r.db == nil || len(userIDs) == 0 {
		return out, nil
	}
	if days <= 0 || days > 60 {
		days = 7
	}
	from := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)
	type row struct {
		UID      int64
		Day      time.Time
		Requests int64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT CAST(user_id AS BIGINT)         AS uid,
       usage_date::timestamptz         AS day,
       COALESCE(SUM(request_count), 0) AS requests
FROM token_usage_daily
WHERE user_id ~ '^[0-9]+$'
  AND CAST(user_id AS BIGINT) IN ?
  AND usage_date >= ?::date
GROUP BY 1, 2`, toInt64s(userIDs), from).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("sparklines: %w", err)
	}
	// Dense series: the console draws a bar per day and a gap must read as
	// "nothing that day", not as a shorter chart.
	index := map[uint]map[string]int64{}
	for _, x := range rows {
		uid := uint(x.UID) //nolint:gosec // G115: database IDs are non-negative identity values
		if index[uid] == nil {
			index[uid] = map[string]int64{}
		}
		index[uid][x.Day.UTC().Format("2006-01-02")] = x.Requests
	}
	for _, id := range userIDs {
		series := make([]int64, 0, days)
		for i := 0; i < days; i++ {
			key := from.AddDate(0, 0, i).Format("2006-01-02")
			series = append(series, index[id][key])
		}
		out[id] = series
	}
	return out, nil
}

func (r *Repository) Daily(ctx context.Context, userID uint, w persondirectory.Window) ([]persondirectory.DayPoint, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	type row struct {
		Day      time.Time
		Requests int64
		Tokens   int64
		CostUSD  float64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT usage_date::timestamptz            AS day,
       COALESCE(SUM(request_count), 0)    AS requests,
       COALESCE(SUM(total_tokens), 0)     AS tokens,
       COALESCE(SUM(estimated_cost_usd),0) AS cost_usd
FROM token_usage_daily
WHERE user_id = ?
  AND usage_date >= ?::date
  AND usage_date <= ?::date
GROUP BY 1
ORDER BY 1`, fmt.Sprintf("%d", userID), w.Start, w.End).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("daily usage: %w", err)
	}
	out := make([]persondirectory.DayPoint, 0, len(rows))
	for _, x := range rows {
		out = append(out, persondirectory.DayPoint{
			Day: x.Day, Requests: x.Requests, Tokens: x.Tokens, CostUSD: x.CostUSD,
		})
	}
	return out, nil
}

func (r *Repository) Breakdown(ctx context.Context, userID uint, w persondirectory.Window) (persondirectory.Breakdown, error) {
	var out persondirectory.Breakdown
	if r == nil || r.db == nil || userID == 0 {
		return out, nil
	}
	uid := fmt.Sprintf("%d", userID)

	// Models come from the rollup (cheap, exact over the window). Clients and
	// keys are not in the rollup, so they read the fact table — bounded to the
	// recent window so the scan stays partition-pruned, and labelled as such
	// by the caller.
	type named struct {
		Name     string
		Requests int64
		Tokens   int64
		CostUSD  float64
	}
	var models []named
	if err := r.db.WithContext(ctx).Raw(`
SELECT model                              AS name,
       COALESCE(SUM(request_count), 0)    AS requests,
       COALESCE(SUM(total_tokens), 0)     AS tokens,
       COALESCE(SUM(estimated_cost_usd),0) AS cost_usd
FROM token_usage_daily
WHERE user_id = ? AND usage_date >= ?::date AND usage_date <= ?::date
GROUP BY 1
ORDER BY 3 DESC
LIMIT 12`, uid, w.Start, w.End).Scan(&models).Error; err != nil {
		return out, fmt.Errorf("breakdown by model: %w", err)
	}
	for _, m := range models {
		out.ByModel = append(out.ByModel, persondirectory.NamedCount(m))
	}

	recentFrom := maxTime(w.Start, time.Now().UTC().Add(-recentWindow))
	var clients []named
	if err := r.db.WithContext(ctx).Raw(`
SELECT COALESCE(NULLIF(client_name, ''), 'unknown') AS name,
       COUNT(*)                                     AS requests,
       COALESCE(SUM(total_tokens), 0)               AS tokens,
       COALESCE(SUM(estimated_cost_usd), 0)         AS cost_usd
FROM token_usage
WHERE user_id = ? AND created_at >= ? AND created_at <= ?
GROUP BY 1
ORDER BY 2 DESC
LIMIT 12`, uid, recentFrom, w.End).Scan(&clients).Error; err != nil {
		return out, fmt.Errorf("breakdown by client: %w", err)
	}
	for _, c := range clients {
		out.ByClient = append(out.ByClient, persondirectory.NamedCount(c))
	}

	var keys []named
	if err := r.db.WithContext(ctx).Raw(`
SELECT COALESCE(NULLIF(api_key_id::text, ''), 'session') AS name,
       COUNT(*)                                    AS requests,
       COALESCE(SUM(total_tokens), 0)              AS tokens,
       COALESCE(SUM(estimated_cost_usd), 0)        AS cost_usd
FROM token_usage
WHERE user_id = ? AND created_at >= ? AND created_at <= ?
GROUP BY 1
ORDER BY 2 DESC
LIMIT 12`, uid, recentFrom, w.End).Scan(&keys).Error; err != nil {
		return out, fmt.Errorf("breakdown by key: %w", err)
	}
	for _, k := range keys {
		out.ByKey = append(out.ByKey, persondirectory.NamedCount(k))
	}

	var peak *int
	if err := r.db.WithContext(ctx).Raw(`
SELECT EXTRACT(HOUR FROM created_at)::int AS hour
FROM token_usage
WHERE user_id = ? AND created_at >= ? AND created_at <= ?
GROUP BY 1
ORDER BY COUNT(*) DESC
LIMIT 1`, uid, recentFrom, w.End).Scan(&peak).Error; err == nil {
		out.PeakHour = peak
	}
	return out, nil
}

// ─── timeline sources ────────────────────────────────────────────────

// RequestEvents returns the person's failures individually and their
// successes folded into hourly rows.
//
// A busy day is thousands of successful requests; listing them would bury
// every other kind of event. Failures are what an operator is looking for, so
// they stay one line each, newest first.
func (r *Repository) RequestEvents(ctx context.Context, userID uint, w persondirectory.Window, limit int) ([]persondirectory.ActivityEvent, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	uid := fmt.Sprintf("%d", userID)
	from := maxTime(w.Start, time.Now().UTC().Add(-recentWindow))

	type failRow struct {
		At         time.Time
		Model      string
		ClientName string
		Status     int
		ErrorClass string
		RequestID  string
		APIKeyID   string
	}
	var fails []failRow
	if err := r.db.WithContext(ctx).Raw(`
SELECT created_at                             AS at,
       COALESCE(model, '')                    AS model,
       COALESCE(client_name, '')              AS client_name,
       COALESCE(status, 0)                    AS status,
       COALESCE(error_class, '')              AS error_class,
       COALESCE(request_id, '')               AS request_id,
       COALESCE(api_key_id::text, '')         AS api_key_id
FROM token_usage
WHERE user_id = ? AND created_at >= ? AND created_at <= ? AND status >= 400
ORDER BY created_at DESC
LIMIT ?`, uid, from, w.End, limit).Scan(&fails).Error; err != nil {
		return nil, fmt.Errorf("request failures: %w", err)
	}

	out := make([]persondirectory.ActivityEvent, 0, len(fails)+limit)
	for _, f := range fails {
		detail := strings.Join(nonBlank(f.ClientName, keyRef(f.APIKeyID)), " · ")
		title := fmt.Sprintf("Request failed · %d", f.Status)
		if f.ErrorClass != "" {
			title = fmt.Sprintf("Request failed · %d %s", f.Status, f.ErrorClass)
		}
		if f.Model != "" {
			title += " · " + f.Model
		}
		ref := map[string]string{}
		if f.RequestID != "" {
			ref["request_id"] = f.RequestID
		}
		if f.APIKeyID != "" {
			ref["api_key_id"] = f.APIKeyID
		}
		if len(ref) == 0 {
			ref = nil
		}
		out = append(out, persondirectory.ActivityEvent{
			At: f.At, Kind: persondirectory.KindRequest, Title: title,
			Detail: detail, Severity: persondirectory.SeverityError, Ref: ref,
		})
	}

	type hourRow struct {
		At       time.Time
		Requests int64
		Tokens   int64
		Models   string
		Clients  string
	}
	var hours []hourRow
	if err := r.db.WithContext(ctx).Raw(`
SELECT date_trunc('hour', created_at)                        AS at,
       COUNT(*)                                              AS requests,
       COALESCE(SUM(total_tokens), 0)                        AS tokens,
       STRING_AGG(DISTINCT COALESCE(model, ''), ', ')         AS models,
       STRING_AGG(DISTINCT COALESCE(NULLIF(client_name,''), ''), ', ') AS clients
FROM token_usage
WHERE user_id = ? AND created_at >= ? AND created_at <= ? AND status < 400
GROUP BY 1
ORDER BY 1 DESC
LIMIT ?`, uid, from, w.End, limit).Scan(&hours).Error; err != nil {
		return out, nil
	}
	for _, h := range hours {
		title := fmt.Sprintf("%d requests", h.Requests)
		if h.Requests == 1 {
			title = "1 request"
		}
		if h.Models != "" {
			title += " · " + h.Models
		}
		out = append(out, persondirectory.ActivityEvent{
			At:       h.At,
			Kind:     persondirectory.KindRequest,
			Title:    title,
			Detail:   strings.Join(nonBlank(h.Clients, fmt.Sprintf("%d tokens", h.Tokens)), " · "),
			Severity: persondirectory.SeverityInfo,
			Count:    int(h.Requests),
		})
	}
	return out, nil
}

// SessionEvents reads Insights client sessions. The summary line is included
// only where the organization opted into prompt summaries — the join simply
// finds no row otherwise, so no switch is needed here.
func (r *Repository) SessionEvents(ctx context.Context, userID uint, w persondirectory.Window, limit int) ([]persondirectory.ActivityEvent, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	type row struct {
		At         time.Time
		ClientName string
		SessionID  string
		Prompts    int64
		Summary    string
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT cs.started_at                 AS at,
       cs.client_name,
       cs.session_id,
       COALESCE(cs.prompts, 0)       AS prompts,
       COALESCE(LEFT(sum.summary, 240), '') AS summary
FROM client_sessions cs
LEFT JOIN client_session_summaries sum ON sum.session_row_id = cs.id
WHERE cs.user_id = ? AND cs.started_at >= ? AND cs.started_at <= ?
ORDER BY cs.started_at DESC
LIMIT ?`, userID, w.Start, w.End, limit).Scan(&rows).Error; err != nil {
		// Insights tables are present in every deployment that ran the schema, but a
		// timeline is worth rendering without them.
		return nil, nil
	}
	out := make([]persondirectory.ActivityEvent, 0, len(rows))
	for _, x := range rows {
		title := "Session started"
		if x.ClientName != "" {
			title = "Session started · " + x.ClientName
		}
		detail := x.Summary
		if detail == "" && x.Prompts > 0 {
			detail = fmt.Sprintf("%d prompts", x.Prompts)
		}
		ref := map[string]string{}
		if x.SessionID != "" {
			ref["session_id"] = x.SessionID
		}
		if len(ref) == 0 {
			ref = nil
		}
		out = append(out, persondirectory.ActivityEvent{
			At: x.At, Kind: persondirectory.KindSession, Title: title,
			Detail: detail, Severity: persondirectory.SeverityInfo, Ref: ref,
		})
	}
	return out, nil
}

// AuditEvents returns admin actions taken ON this person and BY this person.
//
// Both directions matter: "who suspended them" and "what did this operator
// do" are the two halves of an investigation, and audit_logs records the
// actor as admin_user_id and the subject as resource_id.
func (r *Repository) AuditEvents(ctx context.Context, userID uint, w persondirectory.Window, limit int) ([]persondirectory.ActivityEvent, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	uid := fmt.Sprintf("%d", userID)
	type row struct {
		At         time.Time
		Action     string
		AdminEmail string
		AdminID    string
		Resource   string
		ResourceID string
		StatusCode int
		ErrMessage string
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT created_at                  AS at,
       action,
       COALESCE(admin_email, '')   AS admin_email,
       COALESCE(admin_user_id, '') AS admin_id,
       COALESCE(resource_type, '') AS resource,
       COALESCE(resource_id, '')   AS resource_id,
       COALESCE(status_code, 0)    AS status_code,
       COALESCE(error_message, '') AS err_message
FROM audit_logs
WHERE created_at >= ? AND created_at <= ?
  AND (admin_user_id = ? OR (resource_type = 'user' AND resource_id = ?))
ORDER BY created_at DESC
LIMIT ?`, w.Start, w.End, uid, uid, limit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("audit events: %w", err)
	}
	out := make([]persondirectory.ActivityEvent, 0, len(rows))
	for _, x := range rows {
		onThem := x.Resource == "user" && x.ResourceID == uid
		title := humanAction(x.Action)
		if onThem && x.AdminEmail != "" {
			title += " · by " + x.AdminEmail
		}
		severity := persondirectory.SeverityInfo
		detail := ""
		if x.StatusCode >= 400 || x.ErrMessage != "" {
			severity = persondirectory.SeverityError
			detail = strings.TrimSpace(x.ErrMessage)
		} else if !onThem && x.Resource != "" {
			detail = strings.TrimSpace(x.Resource + " " + x.ResourceID)
		}
		out = append(out, persondirectory.ActivityEvent{
			At: x.At, Kind: persondirectory.KindAdmin, Title: title,
			Detail: detail, Severity: severity,
		})
	}
	return out, nil
}

// MembershipEvents reports when the person joined each organization. Core's
// organization_members carries joined_at; there is no leave record, so this is
// a joins-only stream and says so by its titles.
func (r *Repository) MembershipEvents(ctx context.Context, userID uint, w persondirectory.Window, limit int) ([]persondirectory.ActivityEvent, error) {
	if r == nil || r.db == nil || userID == 0 {
		return nil, nil
	}
	type row struct {
		At         time.Time
		Name       string
		Role       string
		IsPersonal bool
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT om.joined_at AS at, o.name, om.role, o.is_personal
FROM organization_members om
JOIN organizations o ON o.id = om.organization_id
WHERE om.user_id = ? AND om.joined_at >= ? AND om.joined_at <= ?
ORDER BY om.joined_at DESC
LIMIT ?`, userID, w.Start, w.End, limit).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("membership events: %w", err)
	}
	out := make([]persondirectory.ActivityEvent, 0, len(rows))
	for _, x := range rows {
		title := fmt.Sprintf("Joined %q as %s", x.Name, x.Role)
		detail := ""
		if x.IsPersonal {
			detail = "personal organization, provisioned automatically"
		}
		out = append(out, persondirectory.ActivityEvent{
			At: x.At, Kind: persondirectory.KindMembership, Title: title,
			Detail: detail, Severity: persondirectory.SeverityInfo,
		})
	}
	return out, nil
}

// ─── header strip and audit reader ───────────────────────────────────

// Stats counts the same people the directory lists: an organization's agents
// (service principals) are excluded here as in listPredicate.
func (r *Repository) Stats(ctx context.Context, now time.Time) (persondirectory.Stats, error) {
	var out persondirectory.Stats
	if r == nil || r.db == nil {
		return out, nil
	}
	type row struct {
		Total          int64
		ActiveToday    int64
		Idle14d        int64
		NeverRequested int64
		NeverLoggedIn  int64
		WithErrors24h  int64
	}
	// Positional parameters, not named ones: GORM leaves a named parameter
	// that sits directly in front of a `::` cast unsubstituted, and Postgres
	// then reports the placeholder as a missing column. Ordinals have no such
	// ambiguity, and the argument order is fixed by the query text below.
	var rows []row
	recentFrom := now.Add(-recentWindow)
	errorsFrom := now.Add(-24 * time.Hour)
	if err := r.db.WithContext(ctx).Raw(`
WITH recent_requests AS (
    SELECT CAST(user_id AS BIGINT) AS uid, MAX(created_at) AS last_at
    FROM token_usage
    WHERE created_at >= ? AND user_id ~ '^[0-9]+$'
    GROUP BY 1
),
ever_requested AS (
    SELECT DISTINCT CAST(user_id AS BIGINT) AS uid
    FROM token_usage_daily
    WHERE user_id ~ '^[0-9]+$'
),
failures AS (
    SELECT CAST(user_id AS BIGINT) AS uid,
           COUNT(*) AS total,
           COUNT(*) FILTER (WHERE status >= 400) AS failed
    FROM token_usage
    WHERE created_at >= ? AND user_id ~ '^[0-9]+$'
    GROUP BY 1
)
SELECT COUNT(*) AS total,
       COUNT(*) FILTER (
           WHERE GREATEST(u.last_login_at, rr.last_at) >= date_trunc('day', ?::timestamptz)
       ) AS active_today,
       COUNT(*) FILTER (
           WHERE COALESCE(GREATEST(u.last_login_at, rr.last_at), u.created_at) < ?::timestamptz - interval '14 days'
       ) AS idle14d,
       COUNT(*) FILTER (WHERE er.uid IS NULL) AS never_requested,
       COUNT(*) FILTER (WHERE u.last_login_at IS NULL) AS never_logged_in,
       COUNT(*) FILTER (
           WHERE f.failed > 0 AND f.failed::float8 / NULLIF(f.total, 0) >= 0.25
       ) AS with_errors24h
FROM users u
LEFT JOIN recent_requests rr ON rr.uid = u.id
LEFT JOIN ever_requested er ON er.uid = u.id
LEFT JOIN failures f ON f.uid = u.id
WHERE u.deleted_at IS NULL AND u.auth_provider IS DISTINCT FROM 'service_account'`, recentFrom, errorsFrom, now, now).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("directory stats: %w", err)
	}
	if len(rows) == 0 {
		return out, nil
	}
	out = persondirectory.Stats{
		Total:          rows[0].Total,
		ActiveToday:    rows[0].ActiveToday,
		Idle14d:        rows[0].Idle14d,
		NeverRequested: rows[0].NeverRequested,
		NeverLoggedIn:  rows[0].NeverLoggedIn,
		WithErrors24h:  rows[0].WithErrors24h,
	}
	return out, nil
}

func (r *Repository) ListAudit(ctx context.Context, q persondirectory.AuditQuery) ([]persondirectory.AuditEntry, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, nil
	}
	clauses := []string{"1 = 1"}
	args := map[string]any{}
	if !q.From.IsZero() {
		clauses = append(clauses, "created_at >= @from")
		args["from"] = q.From
	}
	if !q.To.IsZero() {
		clauses = append(clauses, "created_at <= @to")
		args["to"] = q.To
	}
	if s := strings.TrimSpace(q.Actor); s != "" {
		clauses = append(clauses, "(admin_user_id = @actor OR LOWER(admin_email) = LOWER(@actor))")
		args["actor"] = s
	}
	if s := strings.TrimSpace(q.Action); s != "" {
		clauses = append(clauses, "action = @action")
		args["action"] = s
	}
	if s := strings.TrimSpace(q.Resource); s != "" {
		clauses = append(clauses, "resource_type = @resource")
		args["resource"] = s
	}
	if s := strings.TrimSpace(q.ResourceID); s != "" {
		clauses = append(clauses, "resource_id = @resource_id")
		args["resource_id"] = s
	}
	where := strings.Join(clauses, " AND ")

	// GORM rejects an argument list for a statement with no placeholders, and
	// an unfiltered audit read has none — so the args are passed only when the
	// predicate actually used some.
	var total int64
	countQuery := r.db.WithContext(ctx)
	countSQL := `SELECT COUNT(*) FROM audit_logs WHERE ` + where
	var countTx *gorm.DB
	if len(args) == 0 {
		countTx = countQuery.Raw(countSQL)
	} else {
		countTx = countQuery.Raw(countSQL, args)
	}
	if err := countTx.Scan(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count audit log: %w", err)
	}

	args["limit"] = q.Limit
	args["offset"] = q.Offset
	type row struct {
		ID         string
		At         time.Time
		AdminID    string
		AdminEmail string
		Action     string
		Resource   string
		ResourceID string
		StatusCode int
		ErrMessage string
		IPAddress  string
		UserAgent  string
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT id::text                    AS id,
       created_at                  AS at,
       COALESCE(admin_user_id, '') AS admin_id,
       COALESCE(admin_email, '')   AS admin_email,
       action,
       COALESCE(resource_type, '') AS resource,
       COALESCE(resource_id, '')   AS resource_id,
       COALESCE(status_code, 0)    AS status_code,
       COALESCE(error_message, '') AS err_message,
       COALESCE(ip_address, '')    AS ip_address,
       COALESCE(user_agent, '')    AS user_agent
FROM audit_logs
WHERE `+where+`
ORDER BY created_at DESC
LIMIT @limit OFFSET @offset`, args).Scan(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("list audit log: %w", err)
	}
	out := make([]persondirectory.AuditEntry, 0, len(rows))
	for _, x := range rows {
		out = append(out, persondirectory.AuditEntry{
			ID: x.ID, At: x.At, AdminID: x.AdminID, AdminEmail: x.AdminEmail,
			Action: x.Action, Resource: x.Resource, ResourceID: x.ResourceID,
			StatusCode: x.StatusCode, Error: x.ErrMessage,
			IPAddress: x.IPAddress, UserAgent: x.UserAgent,
		})
	}
	return out, total, nil
}

// ─── helpers ─────────────────────────────────────────────────────────

func toInt64s(ids []uint) []int64 {
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		out = append(out, int64(id)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func nonBlank(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func keyRef(id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	if len(id) <= 8 {
		return "key " + id
	}
	return "key …" + id[len(id)-8:]
}

// humanAction turns an audit action slug into the sentence the timeline
// shows. Unknown actions fall through as themselves with separators relaxed,
// so a newly added action is readable before anyone updates this map.
func humanAction(action string) string {
	switch action {
	case "activate_user":
		return "Account re-activated"
	case "deactivate_user":
		return "Account suspended"
	case "assign_role":
		return "Granted the platform admin role"
	case "remove_role":
		return "Platform admin role revoked"
	case "impersonate_user":
		return "Impersonated by an operator"
	case "revoke_user_sessions":
		return "Signed out of every session by an operator"
	}
	pretty := strings.ReplaceAll(strings.ReplaceAll(action, "_", " "), ".", " · ")
	if pretty == "" {
		return "Admin action"
	}
	return strings.ToUpper(pretty[:1]) + pretty[1:]
}
