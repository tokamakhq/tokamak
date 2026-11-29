package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/clisession"
)

const cliLoginSessionColumns = `id, user_code, code_challenge, COALESCE(client_name, ''), status,
       COALESCE(user_id, 0), approved_at, claimed_at, expires_at, created_at, updated_at, COALESCE(installation_id::text,''),COALESCE(organization_id,0),COALESCE(default_team_id,0),COALESCE(replace_key_id::text,'')`

// CreateCLILoginSession inserts a fresh pending session. A user_code
// collision (unique constraint) returns clisession.ErrUserCodeTaken so the
// caller can regenerate and retry.
func (s *Store) CreateCLILoginSession(ctx context.Context, in clisession.Session) (clisession.Session, error) {
	if s == nil {
		return clisession.Session{}, ErrNoCredential
	}
	row := s.db.QueryRowContext(ctx, `
INSERT INTO cli_login_sessions (user_code, code_challenge, client_name, status, expires_at, installation_id, organization_id, default_team_id)
VALUES ($1, $2, NULLIF($3, ''), 'pending', $4, NULLIF($5,'')::uuid,NULLIF($6,0),NULLIF($7,0))
RETURNING `+cliLoginSessionColumns,
		in.UserCode, in.CodeChallenge, in.ClientName, in.ExpiresAt, in.InstallationID, in.OrganizationID, in.DefaultTeamID)
	out, err := scanCLILoginSession(row)
	if err != nil {
		if strings.Contains(err.Error(), "cli_login_sessions_user_code_key") {
			return clisession.Session{}, clisession.ErrUserCodeTaken
		}
		return clisession.Session{}, fmt.Errorf("insert cli login session: %w", err)
	}
	return out, nil
}

// FindCLILoginSessionByID looks a session up by primary key.
func (s *Store) FindCLILoginSessionByID(ctx context.Context, id string) (clisession.Session, bool, error) {
	return s.findCLILoginSession(ctx, `id = $1`, id)
}

// FindCLILoginSessionByUserCode looks a session up by its normalized human
// code.
func (s *Store) FindCLILoginSessionByUserCode(ctx context.Context, userCode string) (clisession.Session, bool, error) {
	return s.findCLILoginSession(ctx, `user_code = $1`, userCode)
}

func (s *Store) findCLILoginSession(ctx context.Context, where string, arg any) (clisession.Session, bool, error) {
	if s == nil {
		return clisession.Session{}, false, ErrNoCredential
	}
	//nolint:gosec // G202: only package-level column lists and fixed placeholders are concatenated; values are bound parameters
	row := s.db.QueryRowContext(ctx, `
SELECT `+cliLoginSessionColumns+`
FROM cli_login_sessions
WHERE `+where+`
LIMIT 1`, arg)
	out, err := scanCLILoginSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return clisession.Session{}, false, nil
	}
	if err != nil {
		return clisession.Session{}, false, fmt.Errorf("find cli login session: %w", err)
	}
	return out, true, nil
}

// DecideCLILoginSession settles a pending, unexpired session as approved or
// denied, recording the deciding user. It reports false when the session was
// not in a decidable state (already settled, expired, or missing).
func (s *Store) DecideCLILoginSession(ctx context.Context, id string, approved bool, userID int64, at time.Time, approval ...clisession.Approval) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	selected := clisession.Approval{}
	if len(approval) > 0 {
		selected = approval[0]
	}
	status := clisession.StatusDenied
	if approved {
		status = clisession.StatusApproved
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE cli_login_sessions
SET status = $2, user_id = $3, approved_at = $4, updated_at = now(), organization_id=NULLIF($5,0),default_team_id=NULLIF($6,0),replace_key_id=NULLIF($7,'')::uuid
WHERE id = $1 AND status = 'pending' AND expires_at > $4`,
		id, status, userID, at, selected.OrganizationID, selected.DefaultTeamID, selected.ReplaceKeyID)
	if err != nil {
		return false, fmt.Errorf("decide cli login session: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("decide cli login session rows: %w", err)
	}
	return affected > 0, nil
}

// ClaimCLILoginSession atomically flips an approved, unexpired, unclaimed
// session to claimed and returns it. The WHERE guard makes the claim
// one-time: a raced second claim reports false.
func (s *Store) ClaimCLILoginSession(ctx context.Context, id string, at time.Time) (clisession.Session, bool, error) {
	if s == nil {
		return clisession.Session{}, false, ErrNoCredential
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE cli_login_sessions
SET status = 'claimed', claimed_at = $2, updated_at = now()
WHERE id = $1 AND status = 'approved' AND claimed_at IS NULL AND expires_at > $2
RETURNING `+cliLoginSessionColumns,
		id, at)
	out, err := scanCLILoginSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return clisession.Session{}, false, nil
	}
	if err != nil {
		return clisession.Session{}, false, fmt.Errorf("claim cli login session: %w", err)
	}
	return out, true, nil
}

// DeleteExpiredCLILoginSessions removes rows whose expiry has passed. Settled
// rows expire too, so this is the only cleanup the table needs.
func (s *Store) DeleteExpiredCLILoginSessions(ctx context.Context, before time.Time) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM cli_login_sessions WHERE expires_at <= $1`, before)
	if err != nil {
		return 0, fmt.Errorf("delete expired cli login sessions: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("delete expired cli login sessions rows: %w", err)
	}
	return affected, nil
}

func scanCLILoginSession(row rowScanner) (clisession.Session, error) {
	var out clisession.Session
	var approvedAt, claimedAt sql.NullTime
	if err := row.Scan(
		&out.ID, &out.UserCode, &out.CodeChallenge, &out.ClientName, &out.Status,
		&out.UserID, &approvedAt, &claimedAt, &out.ExpiresAt, &out.CreatedAt, &out.UpdatedAt, &out.InstallationID, &out.OrganizationID, &out.DefaultTeamID, &out.ReplaceKeyID,
	); err != nil {
		return clisession.Session{}, err
	}
	if approvedAt.Valid {
		out.ApprovedAt = &approvedAt.Time
	}
	if claimedAt.Valid {
		out.ClaimedAt = &claimedAt.Time
	}
	return out, nil
}
