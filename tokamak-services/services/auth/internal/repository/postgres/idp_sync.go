package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tokamak/auth/internal/domain/idpsync"
)

// idpSyncLockKey names the session advisory lock that keeps the lifecycle
// sync to one replica. The schema is part of the key so two auth schemas on
// one server (test schemas, a side-by-side cutover) do not block each other.
const idpSyncLockKey = `hashtextextended('tokamak-auth:idp-sync:' || current_schema(), 0)`

// idpSyncRunRetention bounds idp_sync_runs: about a week at the default
// five-minute interval.
const idpSyncRunRetention = 2000

// AcquireIdPSyncLock takes the sweep lock on a dedicated connection without
// waiting. A session lock (not a transaction lock) because a run spans many
// short transactions and minutes of directory reads; the connection is held
// for the run and closed by release, which also drops the lock if the unlock
// itself fails.
func (s *Store) AcquireIdPSyncLock(ctx context.Context) (func(), bool, error) {
	if s == nil {
		return nil, false, ErrNoCredential
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("idp sync lock connection: %w", err)
	}
	var acquired bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(`+idpSyncLockKey+`)`).Scan(&acquired); err != nil {
		_ = conn.Close()
		return nil, false, fmt.Errorf("idp sync lock: %w", err)
	}
	if !acquired {
		_ = conn.Close()
		return nil, false, nil
	}
	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(ctx, `SELECT pg_advisory_unlock(`+idpSyncLockKey+`)`)
		_ = conn.Close()
	}
	return release, true, nil
}

// StartIdPSyncRun records a run as running and returns its id.
func (s *Store) StartIdPSyncRun(ctx context.Context, trigger string, startedAt time.Time) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	var id int64
	if err := s.db.QueryRowContext(ctx,
		`INSERT INTO idp_sync_runs (trigger, started_at) VALUES ($1, $2) RETURNING id`, trigger, startedAt).Scan(&id); err != nil {
		return 0, fmt.Errorf("start idp sync run: %w", err)
	}
	return id, nil
}

// FinishIdPSyncRun records the report and prunes old runs.
func (s *Store) FinishIdPSyncRun(ctx context.Context, r idpsync.Report) error {
	if s == nil {
		return ErrNoCredential
	}
	if _, err := s.db.ExecContext(ctx, `
UPDATE idp_sync_runs
SET finished_at = $2, outcome = $3, checked = $4, planned_suspensions = $5,
    suspended = $6, restored = $7, errors = $8, detail = $9
WHERE id = $1`,
		r.RunID, r.FinishedAt, string(r.Outcome), r.Checked, r.PlannedSuspensions,
		r.Suspended, r.Restored, r.Errors, r.Detail); err != nil {
		return fmt.Errorf("finish idp sync run: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
DELETE FROM idp_sync_runs
WHERE id < (SELECT id FROM idp_sync_runs ORDER BY id DESC OFFSET $1 LIMIT 1)`, idpSyncRunRetention-1); err != nil {
		return fmt.Errorf("prune idp sync runs: %w", err)
	}
	return nil
}

// ListIdPSyncCandidates implements application.IdPSyncStore: live humans of
// the issuer that are active, or suspended by the sync. An operator's
// suspension (any other source, including the pre-sync NULL) is excluded, so
// no decision about it can even be formed.
func (s *Store) ListIdPSyncCandidates(ctx context.Context, issuer string, afterUserID int64, limit int) ([]idpsync.Candidate, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, subject, COALESCE(email, ''), disabled_at IS NOT NULL
FROM users
WHERE issuer = $1
  AND deleted_at IS NULL
  AND principal_kind = 'human'
  AND id > $2
  AND (disabled_at IS NULL OR disabled_source = 'idp_sync')
ORDER BY id
LIMIT $3`, issuer, afterUserID, limit)
	if err != nil {
		return nil, fmt.Errorf("list idp sync candidates: %w", err)
	}
	defer rows.Close()
	var out []idpsync.Candidate
	for rows.Next() {
		var c idpsync.Candidate
		if err := rows.Scan(&c.UserID, &c.Subject, &c.Email, &c.IdPSuspended); err != nil {
			return nil, fmt.Errorf("scan idp sync candidate: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ApplyIdPSyncChange implements application.IdPSyncStore.
//
// Each change is one transaction: the conditional update, the refresh-token
// revocation (suspensions only) and the audit row commit together or not at
// all. The WHERE clauses re-check everything the decision rested on, so an
// operator who suspended, re-activated or deleted the user while the run was
// reading the directory wins and the change is a no-op.
func (s *Store) ApplyIdPSyncChange(ctx context.Context, issuer string, runID int64, change idpsync.Change) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin idp sync change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	c := change.Candidate
	var (
		res    sql.Result
		action string
		before map[string]any
		after  map[string]any
	)
	switch change.Action {
	case idpsync.ActionSuspend:
		res, err = tx.ExecContext(ctx, `
UPDATE users SET disabled_at = now(), disabled_source = 'idp_sync', updated_at = now()
WHERE id = $1 AND issuer = $2 AND subject = $3
  AND deleted_at IS NULL AND principal_kind = 'human' AND disabled_at IS NULL`, c.UserID, issuer, c.Subject)
		action = "user.idp_suspended"
		before = map[string]any{"disabled": false}
		after = map[string]any{"disabled": true, "disabled_source": idpsync.SourceIdPSync}
	case idpsync.ActionRestore:
		res, err = tx.ExecContext(ctx, `
UPDATE users SET disabled_at = NULL, disabled_source = NULL, updated_at = now()
WHERE id = $1 AND issuer = $2 AND subject = $3
  AND deleted_at IS NULL AND disabled_at IS NOT NULL AND disabled_source = 'idp_sync'`, c.UserID, issuer, c.Subject)
		action = "user.idp_restored"
		before = map[string]any{"disabled": true, "disabled_source": idpsync.SourceIdPSync}
		after = map[string]any{"disabled": false}
	default:
		return false, fmt.Errorf("idp sync change: unknown action %q", change.Action)
	}
	if err != nil {
		return false, fmt.Errorf("apply idp sync %s: %w", change.Action, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("apply idp sync %s rows: %w", change.Action, err)
	}
	if n == 0 {
		return false, nil
	}
	if change.Action == idpsync.ActionSuspend {
		// RotateRefreshToken already refuses a suspended user; revoking as
		// well means a later restoration does not revive old sessions —
		// the person signs in again, and API keys simply resume.
		if _, err := tx.ExecContext(ctx,
			`UPDATE refresh_tokens SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL`, c.UserID); err != nil {
			return false, fmt.Errorf("revoke refresh tokens on idp suspension: %w", err)
		}
	}
	after["directory_state"] = change.State.String()
	beforeJSON, _ := json.Marshal(before)
	afterJSON, _ := json.Marshal(after)
	if _, err := tx.ExecContext(ctx, `
INSERT INTO rbac_audit_log (actor_kind, actor_id, action, target_kind, target_id, before, after, reason, request_id)
VALUES ('system', NULL, $1, 'user', $2, $3::jsonb, $4::jsonb, $5, $6)`,
		action, c.UserID, string(beforeJSON), string(afterJSON), change.Reason(), "idp-sync-run:"+strconv.FormatInt(runID, 10)); err != nil {
		return false, fmt.Errorf("audit idp sync change: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit idp sync change: %w", err)
	}
	return true, nil
}

// IdPSyncRun is one recorded run, for the status surface.
type IdPSyncRun struct {
	ID                 int64      `json:"id"`
	Trigger            string     `json:"trigger"`
	StartedAt          time.Time  `json:"started_at"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
	Outcome            string     `json:"outcome"`
	Checked            int        `json:"checked"`
	PlannedSuspensions int        `json:"planned_suspensions"`
	Suspended          int        `json:"suspended"`
	Restored           int        `json:"restored"`
	Errors             int        `json:"errors"`
	Detail             string     `json:"detail,omitempty"`
}

// IdPSuspendedUser is a user currently suspended by the sync.
type IdPSuspendedUser struct {
	ID         int64     `json:"id,string"`
	Email      string    `json:"email,omitempty"`
	Subject    string    `json:"subject"`
	DisabledAt time.Time `json:"disabled_at"`
}

// RecentIdPSyncRuns returns the newest runs first.
func (s *Store) RecentIdPSyncRuns(ctx context.Context, limit int) ([]IdPSyncRun, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, trigger, started_at, finished_at, outcome, checked, planned_suspensions, suspended, restored, errors, detail
FROM idp_sync_runs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list idp sync runs: %w", err)
	}
	defer rows.Close()
	var out []IdPSyncRun
	for rows.Next() {
		var r IdPSyncRun
		var finished sql.NullTime
		if err := rows.Scan(&r.ID, &r.Trigger, &r.StartedAt, &finished, &r.Outcome, &r.Checked,
			&r.PlannedSuspensions, &r.Suspended, &r.Restored, &r.Errors, &r.Detail); err != nil {
			return nil, fmt.Errorf("scan idp sync run: %w", err)
		}
		if finished.Valid {
			t := finished.Time
			r.FinishedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// IdPSuspendedUsers lists users the sync currently holds suspended, newest
// first, with the total count.
func (s *Store) IdPSuspendedUsers(ctx context.Context, limit int) ([]IdPSuspendedUser, int, error) {
	if s == nil {
		return nil, 0, ErrNoCredential
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM users
WHERE deleted_at IS NULL AND disabled_at IS NOT NULL AND disabled_source = 'idp_sync'`).Scan(&total); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("count idp suspended users: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, COALESCE(email, ''), subject, disabled_at
FROM users
WHERE deleted_at IS NULL AND disabled_at IS NOT NULL AND disabled_source = 'idp_sync'
ORDER BY disabled_at DESC, id DESC
LIMIT $1`, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("list idp suspended users: %w", err)
	}
	defer rows.Close()
	var out []IdPSuspendedUser
	for rows.Next() {
		var u IdPSuspendedUser
		if err := rows.Scan(&u.ID, &u.Email, &u.Subject, &u.DisabledAt); err != nil {
			return nil, 0, fmt.Errorf("scan idp suspended user: %w", err)
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}
