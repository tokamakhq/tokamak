// Package insightlinkrepo is the persistence side of the Insights reconciler
// (domain/insightlink): bounded lookups over token_usage, client_sessions and
// client_telemetry_events, and one transactional writer for the link ledger
// and the metered rollup. It never writes token_usage.
package insightlinkrepo

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/insightlink"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) insightlink.Repository { return &Repository{db: db} }

const queryTimeout = 60 * time.Second

func repoError(ctx context.Context, err error) error {
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "insights link persistence failed", "9c4d2b7e-1a3f-4e8b-9d6c-5f0a2b3c4d5e")
}

// insightsOptInSQL mirrors clientsessionsrepo: only organizations that switched
// Insights on get sessions built and links recorded.
const insightsOptInSQL = `SELECT o.id FROM organizations o WHERE COALESCE((o.enabled_features->>'insights')::boolean, false)`

// requestColumns reads a metered row into insightlink.Request; user_id is text
// on token_usage and is admitted only when it is a number.
const requestColumns = `tu.id, tu.created_at, tu.organization_id, tu.user_id::bigint AS user_id, tu.team_id,
 COALESCE(tu.api_key_id::text, '') AS api_key_id, COALESCE(tu.client_name, '') AS client_name, COALESCE(tu.user_agent, '') AS user_agent, COALESCE(tu.model, '') AS model,
 COALESCE(tu.launch_id, '') AS launch_id, COALESCE(tu.client_session_id, '') AS client_session_id,
 COALESCE(tu.upstream_request_id, '') AS upstream_request_id, COALESCE(tu.request_id, '') AS request_id`

type requestRow struct {
	ID                int64
	CreatedAt         time.Time
	OrganizationID    uint
	UserID            uint
	TeamID            *uint
	APIKeyID          string
	ClientName        string
	UserAgent         string
	Model             string
	LaunchID          string
	ClientSessionID   string
	UpstreamRequestID string
	RequestID         string
	PriorSession      string
	PriorTier         string
}

func (r requestRow) toRequest() insightlink.Request {
	return insightlink.Request{ID: r.ID, CreatedAt: r.CreatedAt.UTC(), OrganizationID: r.OrganizationID, UserID: r.UserID, TeamID: r.TeamID,
		APIKeyID: r.APIKeyID, ClientName: r.ClientName, UserAgent: r.UserAgent, Model: r.Model, LaunchID: r.LaunchID, ClientSessionID: r.ClientSessionID,
		UpstreamRequestID: r.UpstreamRequestID, RequestID: r.RequestID, PriorSession: r.PriorSession, PriorTier: insightlink.Tier(r.PriorTier)}
}

// tickLockKey names the reconciler's deployment-wide hold. It is keyed by the
// schema as well, so two deployments sharing one database (or two test
// schemas) do not exclude each other; every replica of one deployment uses
// the same search_path and so the same key.
const tickLockKey = `hashtextextended('tokamak-core:insights-link:' || current_schema(), 0)`

// unlockTimeout bounds the release, which runs even when the tick's context
// has already expired.
const unlockTimeout = 10 * time.Second

// Exclusive takes a SESSION advisory lock with pg_try_advisory_lock (never
// waits) on one pinned pool connection and runs the whole tick on that same
// connection, so the lock and the work share one backend and the tick needs
// one connection, not two. A transaction-scoped lock would instead hold a
// transaction (and its snapshot) open for the whole tick. The lock is
// released on the same session; if the release cannot be confirmed the
// connection is discarded, which ends the session and with it the lock,
// rather than being returned to the pool still holding it.
func (r *Repository) Exclusive(ctx context.Context, fn func(insightlink.Repository) error) (bool, error) {
	acquired := false
	var tickErr error
	err := r.db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		pinned := conn.Session(&gorm.Session{NewDB: true})
		lockCtx, cancel := context.WithTimeout(ctx, queryTimeout)
		err := pinned.WithContext(lockCtx).Raw(`SELECT pg_try_advisory_lock(` + tickLockKey + `)`).Scan(&acquired).Error
		cancel()
		if err != nil || !acquired {
			return err
		}
		defer func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
			defer cancel()
			released := false
			if err := pinned.WithContext(unlockCtx).Raw(`SELECT pg_advisory_unlock(` + tickLockKey + `)`).Scan(&released).Error; err != nil || !released {
				discard(conn)
			}
		}()
		// The tick's own error is returned as it is; only a failure to pin
		// the connection or take the lock is this method's to wrap.
		tickErr = fn(&Repository{db: pinned})
		return nil
	})
	if err != nil {
		return acquired, repoError(ctx, err)
	}
	return acquired, tickErr
}

// discard marks the pinned connection bad so database/sql closes it instead
// of pooling it: a session that may still hold the lock must end.
func discard(conn *gorm.DB) {
	if c, ok := conn.Statement.ConnPool.(*sql.Conn); ok {
		_ = c.Raw(func(any) error { return driver.ErrBadConn })
	}
}

func (r *Repository) Unlinked(ctx context.Context, since time.Time, afterID int64, limit int) ([]insightlink.Request, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	// An incremental scan (afterID > 0) adds an id bound: every partition's
	// primary key (id, created_at) serves it, so a quiet tick reads only the
	// rows above the floor instead of anti-joining the retention window.
	idBound, args := "", []any{since}
	if afterID > 0 {
		idBound, args = " AND tu.id > ?", append(args, afterID)
	}
	args = append(args, limit)
	var rows []requestRow
	err := r.db.WithContext(ctx).Raw(`SELECT `+requestColumns+`, '' AS prior_session
 FROM token_usage tu
 LEFT JOIN session_usage_links l ON l.token_usage_id = tu.id
 WHERE tu.created_at >= ?`+idBound+` AND l.token_usage_id IS NULL
   AND tu.organization_id IS NOT NULL AND tu.user_id ~ '^[0-9]+$'
   AND tu.source IN ('proxy','passthrough','image')
   AND tu.organization_id IN (`+insightsOptInSQL+`)
 ORDER BY tu.created_at, tu.id LIMIT ?`, args...).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	return toRequests(rows), nil
}

// optInFingerprintSQL names the opted-in organization set: a change (one
// switching Insights on, or off) makes the next tick a full scan.
const optInFingerprintSQL = `SELECT COALESCE(md5(string_agg(x.id::text, ',' ORDER BY x.id)), '') FROM (` + insightsOptInSQL + `) x`

type scanStateRow struct {
	Now              time.Time
	Top              int64
	OptIn            string
	Stored           bool
	ScanFloor        int64
	PendingFloor     int64
	PendingAt        *time.Time
	OptinFingerprint string
	FullScanAt       *time.Time
}

// ScanState reads the cursor and the frontier in one statement, so the clock,
// the id ceiling and the opt-in set come from one snapshot taken before the
// scan they bound. max(id) is one backward probe of each partition's primary
// key.
func (r *Repository) ScanState(ctx context.Context) (insightlink.ScanCursor, insightlink.ScanFrontier, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []scanStateRow
	err := r.db.WithContext(ctx).Raw(`SELECT now() AS now,
   (SELECT COALESCE(max(id), 0) FROM token_usage) AS top,
   (` + optInFingerprintSQL + `) AS opt_in,
   c.id IS NOT NULL AS stored, COALESCE(c.scan_floor, 0) AS scan_floor, COALESCE(c.pending_floor, 0) AS pending_floor,
   c.pending_at, COALESCE(c.optin_fingerprint, '') AS optin_fingerprint, c.full_scan_at
 FROM (SELECT 1 AS id) one LEFT JOIN insights_link_cursor c ON c.id = one.id`).Scan(&rows).Error
	if err != nil {
		return insightlink.ScanCursor{}, insightlink.ScanFrontier{}, repoError(ctx, err)
	}
	if len(rows) != 1 {
		return insightlink.ScanCursor{}, insightlink.ScanFrontier{}, repoError(ctx, fmt.Errorf("scan state returned %d rows", len(rows)))
	}
	row := rows[0]
	c := insightlink.ScanCursor{Stored: row.Stored, Floor: row.ScanFloor, PendingFloor: row.PendingFloor, OptIn: row.OptinFingerprint}
	if row.PendingAt != nil {
		c.PendingAt = row.PendingAt.UTC()
	}
	if row.FullScanAt != nil {
		c.FullScanAt = row.FullScanAt.UTC()
	}
	return c, insightlink.ScanFrontier{Now: row.Now.UTC(), Top: row.Top, OptIn: row.OptIn}, nil
}

// SaveScanCursor upserts the one cursor row.
func (r *Repository) SaveScanCursor(ctx context.Context, c insightlink.ScanCursor) error {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	err := r.db.WithContext(ctx).Exec(`INSERT INTO insights_link_cursor (id, scan_floor, pending_floor, pending_at, optin_fingerprint, full_scan_at, updated_at)
 VALUES (1, ?, ?, ?, ?, ?, now())
 ON CONFLICT (id) DO UPDATE SET scan_floor = EXCLUDED.scan_floor, pending_floor = EXCLUDED.pending_floor, pending_at = EXCLUDED.pending_at,
   optin_fingerprint = EXCLUDED.optin_fingerprint, full_scan_at = EXCLUDED.full_scan_at, updated_at = now()`,
		c.Floor, c.PendingFloor, nullableTime(c.PendingAt), c.OptIn, nullableTime(c.FullScanAt)).Error
	if err != nil {
		return repoError(ctx, err)
	}
	return nil
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (r *Repository) Stale(ctx context.Context, since, decidedBefore time.Time, limit int) ([]insightlink.Request, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []requestRow
	// The same opt-in as Unlinked: an organization that switched Insights off
	// has its links left as they are (the sweep ages them out), not rebuilt.
	err := r.db.WithContext(ctx).Raw(`SELECT `+requestColumns+`, COALESCE(l.session_row_id, '') AS prior_session, l.tier AS prior_tier
 FROM session_usage_links l
 JOIN token_usage tu ON tu.id = l.token_usage_id AND tu.created_at = l.usage_created_at
 LEFT JOIN client_sessions cs ON cs.id = l.session_row_id
 WHERE l.usage_created_at >= ? AND l.linked_at < ?
   AND (l.tier IN ('none','window') OR cs.source = 'api')
   AND tu.user_id ~ '^[0-9]+$'
   AND l.organization_id IN (`+insightsOptInSQL+`)
 ORDER BY l.linked_at, l.token_usage_id LIMIT ?`, since, decidedBefore, limit).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	return toRequests(rows), nil
}

func toRequests(rows []requestRow) []insightlink.Request {
	out := make([]insightlink.Request, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toRequest())
	}
	return out
}

// rowIDSQL is clientsessions.RowID in SQL: sha256("org|user|session_id").
const rowIDSQL = `encode(sha256(convert_to(e.organization_id::text || '|' || e.user_id::text || '|' || e.session_id, 'UTF8')), 'hex')`

func (r *Repository) RequestMatches(ctx context.Context, reqs []insightlink.Request) (map[int64]string, error) {
	if len(reqs) == 0 {
		return map[int64]string{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	ids := make([]int64, 0, len(reqs))
	orgs := make([]int64, 0, len(reqs))
	users := make([]int64, 0, len(reqs))
	ref1 := make([]string, 0, len(reqs))
	ref2 := make([]string, 0, len(reqs))
	at := make([]time.Time, 0, len(reqs))
	for _, q := range reqs {
		ids = append(ids, q.ID)
		orgs = append(orgs, int64(q.OrganizationID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		users = append(users, int64(q.UserID))       //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		ref1 = append(ref1, q.UpstreamRequestID)
		ref2 = append(ref2, q.RequestID)
		at = append(at, q.CreatedAt)
	}
	var rows []struct {
		ID           int64
		SessionRowID string
	}
	err := r.db.WithContext(ctx).Raw(`SELECT c.id, m.session_row_id
 FROM unnest(?::bigint[], ?::bigint[], ?::bigint[], ?::text[], ?::text[], ?::timestamptz[]) AS c(id, organization_id, user_id, ref1, ref2, created_at)
 JOIN LATERAL (
   SELECT `+rowIDSQL+` AS session_row_id
     FROM client_telemetry_events e
    WHERE e.user_id = c.user_id AND e.organization_id = c.organization_id AND e.session_id IS NOT NULL
      AND e.request_ref IS NOT NULL AND e.request_ref IN (c.ref1, c.ref2) AND e.request_ref <> ''
      AND e.occurred_at BETWEEN c.created_at - make_interval(secs => ?) AND c.created_at + make_interval(secs => ?)
    ORDER BY e.occurred_at LIMIT 1) m ON true
 JOIN client_sessions cs ON cs.id = m.session_row_id`,
		pq.Array(ids), pq.Array(orgs), pq.Array(users), pq.Array(ref1), pq.Array(ref2), pq.Array(at),
		insightlink.RequestRefWindow.Seconds(), insightlink.RequestRefWindow.Seconds()).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.SessionRowID
	}
	return out, nil
}

func (r *Repository) SessionSources(ctx context.Context, rowIDs []string) (map[string]string, error) {
	if len(rowIDs) == 0 {
		return map[string]string{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var rows []struct {
		ID     string
		Source string
	}
	if err := r.db.WithContext(ctx).Raw(`SELECT id, source FROM client_sessions WHERE id = ANY(?::text[])`, pq.Array(rowIDs)).Scan(&rows).Error; err != nil {
		return nil, repoError(ctx, err)
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.Source
	}
	return out, nil
}

func (r *Repository) LaunchMatches(ctx context.Context, reqs []insightlink.Request) (map[int64]string, error) {
	if len(reqs) == 0 {
		return map[int64]string{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	ids := make([]int64, 0, len(reqs))
	orgs := make([]int64, 0, len(reqs))
	users := make([]int64, 0, len(reqs))
	launches := make([]string, 0, len(reqs))
	at := make([]time.Time, 0, len(reqs))
	for _, q := range reqs {
		ids = append(ids, q.ID)
		orgs = append(orgs, int64(q.OrganizationID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		users = append(users, int64(q.UserID))       //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		launches = append(launches, q.LaunchID)
		at = append(at, q.CreatedAt)
	}
	var rows []struct {
		ID           int64
		SessionRowID string
	}
	// Scoped by organization AND user like every other tier: a person belongs
	// to several organizations under one user id, and a request of one must
	// never roll into a session of another. Prefer the telemetry session whose
	// window holds the request; else the one that started closest to it (one
	// launch can hold several sessions: /clear in Claude Code starts a new
	// session id in the same process).
	err := r.db.WithContext(ctx).Raw(`SELECT c.id, m.id AS session_row_id
 FROM unnest(?::bigint[], ?::bigint[], ?::bigint[], ?::text[], ?::timestamptz[]) AS c(id, organization_id, user_id, launch_id, created_at)
 JOIN LATERAL (
   SELECT cs.id FROM client_sessions cs
    WHERE cs.organization_id = c.organization_id AND cs.user_id = c.user_id AND cs.launch_id = c.launch_id AND cs.source <> 'api'
    ORDER BY (c.created_at >= cs.started_at - interval '2 minutes' AND c.created_at <= cs.last_seen_at + interval '2 minutes') DESC,
             ABS(EXTRACT(EPOCH FROM (cs.started_at - c.created_at))) LIMIT 1) m ON true`,
		pq.Array(ids), pq.Array(orgs), pq.Array(users), pq.Array(launches), pq.Array(at)).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.SessionRowID
	}
	return out, nil
}

func (r *Repository) WindowMatches(ctx context.Context, reqs []insightlink.Request, slack time.Duration) (map[int64]string, error) {
	if len(reqs) == 0 {
		return map[int64]string{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	ids := make([]int64, 0, len(reqs))
	orgs := make([]int64, 0, len(reqs))
	users := make([]int64, 0, len(reqs))
	keys := make([]string, 0, len(reqs))
	at := make([]time.Time, 0, len(reqs))
	for _, q := range reqs {
		ids = append(ids, q.ID)
		orgs = append(orgs, int64(q.OrganizationID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		users = append(users, int64(q.UserID))       //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		keys = append(keys, q.APIKeyID)
		at = append(at, q.CreatedAt)
	}
	var rows []struct {
		ID           int64
		SessionRowID string
	}
	// The most recently started telemetry session of the owner (organization,
	// user) on that key whose window (plus slack) holds the request.
	err := r.db.WithContext(ctx).Raw(`SELECT c.id, m.id AS session_row_id
 FROM unnest(?::bigint[], ?::bigint[], ?::bigint[], ?::text[], ?::timestamptz[]) AS c(id, organization_id, user_id, api_key_id, created_at)
 JOIN LATERAL (
   SELECT cs.id FROM client_sessions cs
    WHERE cs.organization_id = c.organization_id AND cs.user_id = c.user_id AND cs.api_key_id = c.api_key_id AND cs.source <> 'api'
      AND c.created_at >= cs.started_at AND c.created_at < cs.last_seen_at + make_interval(secs => ?)
    ORDER BY cs.started_at DESC LIMIT 1) m ON true`,
		pq.Array(ids), pq.Array(orgs), pq.Array(users), pq.Array(keys), pq.Array(at), slack.Seconds()).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make(map[int64]string, len(rows))
	for _, row := range rows {
		out[row.ID] = row.SessionRowID
	}
	return out, nil
}

func (r *Repository) APISessions(ctx context.Context, owners []insightlink.Owner, since time.Time) ([]insightlink.APISession, error) {
	if len(owners) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	orgs := make([]int64, 0, len(owners))
	users := make([]int64, 0, len(owners))
	keys := make([]string, 0, len(owners))
	for _, o := range owners {
		orgs = append(orgs, int64(o.OrganizationID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		users = append(users, int64(o.UserID))       //nolint:gosec // G115: database IDs are positive identity values far below 2^63
		keys = append(keys, o.APIKeyID)
	}
	var rows []struct {
		ID             string
		OrganizationID uint
		UserID         uint
		TeamID         *uint
		APIKeyID       *string
		SessionID      string
		ClientName     string
		LaunchID       *string
		StartedAt      time.Time
		LastSeenAt     time.Time
		Models         pq.StringArray `gorm:"type:text[]"`
	}
	err := r.db.WithContext(ctx).Raw(`SELECT cs.id, cs.organization_id, cs.user_id, cs.team_id, cs.api_key_id, cs.session_id, cs.client_name, cs.launch_id, cs.started_at, cs.last_seen_at, cs.models
 FROM client_sessions cs
 JOIN unnest(?::bigint[], ?::bigint[], ?::text[]) AS o(organization_id, user_id, api_key_id)
   ON o.organization_id = cs.organization_id AND o.user_id = cs.user_id AND o.api_key_id = COALESCE(cs.api_key_id, '')
 WHERE cs.source = 'api' AND cs.session_id LIKE ? AND cs.last_seen_at >= ?
 ORDER BY cs.started_at`, pq.Array(orgs), pq.Array(users), pq.Array(keys), insightlink.GapSessionPrefix+"%", since).Scan(&rows).Error
	if err != nil {
		return nil, repoError(ctx, err)
	}
	out := make([]insightlink.APISession, 0, len(rows))
	for _, row := range rows {
		a := insightlink.APISession{RowID: row.ID, OrganizationID: row.OrganizationID, UserID: row.UserID, TeamID: row.TeamID,
			SessionID: row.SessionID, ClientName: row.ClientName, StartedAt: row.StartedAt.UTC(), LastSeenAt: row.LastSeenAt.UTC(), Models: []string(row.Models)}
		if row.APIKeyID != nil {
			a.APIKeyID = *row.APIKeyID
		}
		if row.LaunchID != nil {
			a.LaunchID = *row.LaunchID
		}
		out = append(out, a)
	}
	return out, nil
}

// Apply is the one writer: request-derived sessions first (so the links'
// foreign key holds), then the links, then the rollup of every touched
// session, then the cleanup of request-derived rows nothing points at.
func (r *Repository) Apply(ctx context.Context, res insightlink.Resolution) error {
	if len(res.Links) == 0 && len(res.Sessions) == 0 && len(res.Touched) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := upsertSessions(tx, res.Sessions); err != nil {
			return err
		}
		var changed []insightlink.Link
		var unchanged []int64
		for _, l := range res.Links {
			if l.Unchanged {
				unchanged = append(unchanged, l.RequestID)
			} else {
				changed = append(changed, l)
			}
		}
		// A decision that stood is not rewritten; its decision time still
		// advances, so the oldest-decision-first rotation moves on to the next
		// stale rows instead of re-reading these every tick.
		if len(unchanged) > 0 {
			if err := tx.Exec(`UPDATE session_usage_links SET linked_at = now() WHERE token_usage_id = ANY(?::bigint[])`, pq.Array(unchanged)).Error; err != nil {
				return fmt.Errorf("refresh unchanged links: %w", err)
			}
		}
		if len(changed) > 0 {
			ids := make([]int64, 0, len(changed))
			at := make([]time.Time, 0, len(changed))
			orgs := make([]int64, 0, len(changed))
			targets := make([]*string, 0, len(changed))
			tiers := make([]string, 0, len(changed))
			for _, l := range changed {
				ids = append(ids, l.RequestID)
				at = append(at, l.CreatedAt)
				orgs = append(orgs, int64(l.OrganizationID)) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
				if l.SessionRowID == "" {
					targets = append(targets, nil)
				} else {
					id := l.SessionRowID
					targets = append(targets, &id)
				}
				tiers = append(tiers, string(l.Tier))
			}
			if err := tx.Exec(`INSERT INTO session_usage_links (token_usage_id, usage_created_at, organization_id, session_row_id, tier, linked_at)
 SELECT * FROM unnest(?::bigint[], ?::timestamptz[], ?::bigint[], ?::text[], ?::text[]) AS l(token_usage_id, usage_created_at, organization_id, session_row_id, tier), now()
 ON CONFLICT (token_usage_id) DO UPDATE SET session_row_id = EXCLUDED.session_row_id, tier = EXCLUDED.tier, linked_at = now()`,
				pq.Array(ids), pq.Array(at), pq.Array(orgs), pq.Array(targets), pq.Array(tiers)).Error; err != nil {
				return fmt.Errorf("record links: %w", err)
			}
		}
		return rollup(tx, res.Touched)
	})
	if err != nil {
		return repoError(ctx, err)
	}
	return nil
}

// apiSessionRow is one request-derived session as upsertSessions sends it.
type apiSessionRow struct {
	ID             string   `json:"id"`
	OrganizationID uint     `json:"organization_id"`
	UserID         uint     `json:"user_id"`
	TeamID         *uint    `json:"team_id"`
	APIKeyID       *string  `json:"api_key_id"`
	ClientName     string   `json:"client_name"`
	SessionID      string   `json:"session_id"`
	StartedAt      string   `json:"started_at"`
	LastSeenAt     string   `json:"last_seen_at"`
	Models         []string `json:"models"`
	LaunchID       *string  `json:"launch_id"`
}

// upsertSessions writes every request-derived session of a pass in one
// statement. The upsert widens the window and adds to the models, never
// narrows; a row it would leave as it is is not rewritten (the DO UPDATE
// WHERE), so re-evaluating requests a session already holds costs no write.
func upsertSessions(tx *gorm.DB, sessions []insightlink.APISession) error {
	if len(sessions) == 0 {
		return nil
	}
	rows := make([]apiSessionRow, 0, len(sessions))
	for _, a := range sessions {
		models := a.Models
		if models == nil {
			models = []string{}
		}
		rows = append(rows, apiSessionRow{ID: a.RowID, OrganizationID: a.OrganizationID, UserID: a.UserID, TeamID: a.TeamID,
			APIKeyID: nullableString(a.APIKeyID), ClientName: clientName(a.ClientName), SessionID: a.SessionID,
			StartedAt: a.StartedAt.UTC().Format(time.RFC3339Nano), LastSeenAt: a.LastSeenAt.UTC().Format(time.RFC3339Nano),
			Models: models, LaunchID: nullableString(a.LaunchID)})
	}
	payload, err := json.Marshal(rows)
	if err != nil {
		return fmt.Errorf("encode api sessions: %w", err)
	}
	if err := tx.Exec(`INSERT INTO client_sessions
 (id, organization_id, user_id, team_id, api_key_id, client_name, session_id, started_at, last_seen_at, models, launch_id, source, link_quality)
 SELECT s.id, s.organization_id, s.user_id, s.team_id, s.api_key_id, s.client_name, s.session_id, s.started_at, s.last_seen_at, s.models, s.launch_id, 'api', 'none'
   FROM jsonb_to_recordset(?::jsonb) AS s(id text, organization_id bigint, user_id bigint, team_id bigint, api_key_id text, client_name text,
        session_id text, started_at timestamptz, last_seen_at timestamptz, models text[], launch_id text)
  ORDER BY s.id
 ON CONFLICT (id) DO UPDATE SET
  started_at = LEAST(client_sessions.started_at, EXCLUDED.started_at),
  last_seen_at = GREATEST(client_sessions.last_seen_at, EXCLUDED.last_seen_at),
  team_id = COALESCE(client_sessions.team_id, EXCLUDED.team_id),
  api_key_id = COALESCE(client_sessions.api_key_id, EXCLUDED.api_key_id),
  launch_id = COALESCE(client_sessions.launch_id, EXCLUDED.launch_id),
  client_name = CASE WHEN client_sessions.client_name = 'unknown' THEN EXCLUDED.client_name ELSE client_sessions.client_name END,
  models = (SELECT COALESCE(array_agg(DISTINCT m ORDER BY m), '{}'::text[]) FROM unnest(client_sessions.models || EXCLUDED.models) AS m),
  updated_at = now()
 WHERE EXCLUDED.started_at < client_sessions.started_at
    OR EXCLUDED.last_seen_at > client_sessions.last_seen_at
    OR (client_sessions.team_id IS NULL AND EXCLUDED.team_id IS NOT NULL)
    OR (client_sessions.api_key_id IS NULL AND EXCLUDED.api_key_id IS NOT NULL)
    OR (client_sessions.launch_id IS NULL AND EXCLUDED.launch_id IS NOT NULL)
    OR (client_sessions.client_name = 'unknown' AND EXCLUDED.client_name <> 'unknown')
    OR NOT (EXCLUDED.models <@ client_sessions.models)`, string(payload)).Error; err != nil {
		return fmt.Errorf("upsert api sessions: %w", err)
	}
	return nil
}

// rollup recomputes the metered figures of every touched session from the
// ledger, resets a session left without links, and drops a request-derived
// row nothing points at. Every touched session is recomputed (so a figure
// that changed under an unchanged link, such as a cost settled after the
// link, is still picked up), but a row is written only when a figure, the
// link quality or the source actually differs. Every writer that changes links — Apply and Sweep —
// ends with it, so client_sessions.metered_* is always what the ledger says.
func rollup(tx *gorm.DB, sessionIDs []string) error {
	if len(sessionIDs) == 0 {
		return nil
	}
	touched := pq.Array(sessionIDs)
	{
		if err := tx.Exec(`WITH agg AS (
   SELECT l.session_row_id, COUNT(*) AS requests,
          COALESCE(SUM(tu.prompt_tokens),0) AS input, COALESCE(SUM(tu.completion_tokens),0) AS output,
          COALESCE(SUM(tu.cache_read_tokens),0) AS cache_read, COALESCE(SUM(tu.cache_creation_tokens),0) AS cache_creation,
          COALESCE(SUM(tu.total_tokens),0) AS total, COALESCE(SUM(tu.estimated_cost_usd),0) AS cost,
          CASE MIN(CASE l.tier WHEN 'request' THEN 1 WHEN 'session' THEN 2 WHEN 'launch' THEN 3 WHEN 'window' THEN 4 ELSE 5 END)
            WHEN 1 THEN 'request' WHEN 2 THEN 'session' WHEN 3 THEN 'launch' WHEN 4 THEN 'window' ELSE 'none' END AS quality
     FROM session_usage_links l
     JOIN token_usage tu ON tu.id = l.token_usage_id AND tu.created_at = l.usage_created_at
    WHERE l.session_row_id = ANY(?::text[])
    GROUP BY l.session_row_id)
 UPDATE client_sessions cs SET
   metered_requests = a.requests, metered_input_tokens = a.input, metered_output_tokens = a.output,
   metered_cache_read_tokens = a.cache_read, metered_cache_creation_tokens = a.cache_creation,
   metered_total_tokens = a.total, metered_cost_usd = a.cost,
   link_quality = a.quality,
   source = CASE WHEN cs.source = 'otel' THEN 'mixed' ELSE cs.source END,
   linked_at = now(), updated_at = now()
 FROM agg a WHERE cs.id = a.session_row_id
   AND (cs.source = 'otel' OR cs.linked_at IS NULL
        OR (cs.metered_requests, cs.metered_input_tokens, cs.metered_output_tokens, cs.metered_cache_read_tokens,
            cs.metered_cache_creation_tokens, cs.metered_total_tokens, cs.metered_cost_usd, cs.link_quality)
           IS DISTINCT FROM
           (a.requests, a.input, a.output, a.cache_read, a.cache_creation, a.total, a.cost::numeric(18,8), a.quality))`, touched).Error; err != nil {
			return fmt.Errorf("roll up sessions: %w", err)
		}
		// A touched session that lost its last link: back to no metered figures.
		if err := tx.Exec(`UPDATE client_sessions cs SET
   metered_requests = 0, metered_input_tokens = 0, metered_output_tokens = 0, metered_cache_read_tokens = 0,
   metered_cache_creation_tokens = 0, metered_total_tokens = 0, metered_cost_usd = 0, link_quality = 'none',
   source = CASE WHEN cs.source = 'mixed' THEN 'otel' ELSE cs.source END, linked_at = now(), updated_at = now()
 WHERE cs.id = ANY(?::text[]) AND NOT EXISTS (SELECT 1 FROM session_usage_links l WHERE l.session_row_id = cs.id)
   AND (cs.source = 'mixed'
        OR (cs.metered_requests, cs.metered_input_tokens, cs.metered_output_tokens, cs.metered_cache_read_tokens,
            cs.metered_cache_creation_tokens, cs.metered_total_tokens, cs.metered_cost_usd, cs.link_quality)
           IS DISTINCT FROM (0, 0, 0, 0, 0, 0, 0::numeric, 'none'))`, touched).Error; err != nil {
			return fmt.Errorf("reset unlinked sessions: %w", err)
		}
		// A request-derived row nothing points at any more says nothing.
		if err := tx.Exec(`DELETE FROM client_sessions cs
 WHERE cs.id = ANY(?::text[]) AND cs.source = 'api'
   AND NOT EXISTS (SELECT 1 FROM session_usage_links l WHERE l.session_row_id = cs.id)`, touched).Error; err != nil {
			return fmt.Errorf("drop empty api sessions: %w", err)
		}
	}
	return nil
}

// Sweep drops the ledger rows of requests older than `before` and rolls up
// every session they pointed at, so a session whose evidence aged out reads
// as having none (and a request-derived row with nothing left is deleted)
// rather than keeping the figures it had the moment before the sweep.
func (r *Repository) Sweep(ctx context.Context, before time.Time) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	var swept int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var targets []string
		if err := tx.Raw(`WITH gone AS (DELETE FROM session_usage_links WHERE usage_created_at < ? RETURNING session_row_id)
 SELECT COALESCE(session_row_id, '') FROM gone`, before).Scan(&targets).Error; err != nil {
			return err
		}
		swept = int64(len(targets))
		seen := map[string]bool{}
		touched := make([]string, 0, len(targets))
		for _, id := range targets {
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			touched = append(touched, id)
		}
		return rollup(tx, touched)
	})
	if err != nil {
		return 0, repoError(ctx, err)
	}
	return swept, nil
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func clientName(s string) string {
	if s == "" {
		return "unknown"
	}
	if len(s) > 32 {
		return s[:32]
	}
	return s
}
