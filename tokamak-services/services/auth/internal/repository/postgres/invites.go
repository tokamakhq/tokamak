package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/invite"
)

// CreateInvite inserts a fresh pending invite. Returns invite.ErrAlreadyExists
// if a pending invite already exists for the same email.
func (s *Store) CreateInvite(ctx context.Context, in invite.Invite) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("begin invite insert: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var existingID string
	err = tx.QueryRowContext(ctx, `
SELECT id FROM invite_requests
WHERE lower(email) = lower($1) AND status = 'pending' AND deleted_at IS NULL
LIMIT 1`, in.Email).Scan(&existingID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// no conflict
	case err != nil:
		return invite.Invite{}, fmt.Errorf("check existing invite: %w", err)
	default:
		return invite.Invite{}, invite.ErrAlreadyExists
	}

	row := tx.QueryRowContext(ctx, `
INSERT INTO invite_requests (id, email, status, notes)
VALUES ($1, lower($2), 'pending', NULLIF($3, ''))
RETURNING id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
          expires_at, used_at, COALESCE(notes, ''), created_at, updated_at`, in.ID, in.Email, in.Notes,
	)
	out, err := scanInviteRow(row)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("insert invite: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return invite.Invite{}, fmt.Errorf("commit invite insert: %w", err)
	}
	tx = nil
	return out, nil
}

// HasApprovedInvite reports whether email has an active (non-deleted) invite
// that has been approved. A consumed invite (status 'used') still counts: the
// approval is what grants access, and the recipient flips the row to 'used'
// only after accepting — locking them out at that point would be wrong. This
// is the canonical source the cross-service gate consults (Core's own
// tokamak_core.invite_requests is legacy compat and no longer approved into).
// Email match is case-insensitive to mirror the insert/approve path.
func (s *Store) HasApprovedInvite(ctx context.Context, email string) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM invite_requests
  WHERE lower(email) = $1 AND status IN ('approved', 'used') AND deleted_at IS NULL
)`, email).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check approved invite: %w", err)
	}
	return exists, nil
}

// FindInviteByID returns the invite row by primary key.
func (s *Store) FindInviteByID(ctx context.Context, id string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return invite.Invite{}, invite.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
       expires_at, used_at, COALESCE(notes, ''), created_at, updated_at
FROM invite_requests
WHERE id = $1 AND deleted_at IS NULL`, id)
	out, err := scanInviteRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return invite.Invite{}, invite.ErrNotFound
		}
		return invite.Invite{}, fmt.Errorf("load invite: %w", err)
	}
	return out, nil
}

// FindInviteByToken returns an invite that holds the given approval token.
// Used by the public token-validation endpoint.
func (s *Store) FindInviteByToken(ctx context.Context, token string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return invite.Invite{}, invite.ErrInvalidToken
	}
	row := s.db.QueryRowContext(ctx, `
SELECT id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
       expires_at, used_at, COALESCE(notes, ''), created_at, updated_at
FROM invite_requests
WHERE invite_token = $1 AND deleted_at IS NULL`, token)
	out, err := scanInviteRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return invite.Invite{}, invite.ErrInvalidToken
		}
		return invite.Invite{}, fmt.Errorf("load invite by token: %w", err)
	}
	return out, nil
}

// ListInvites returns invites optionally filtered by status. Pass an empty
// status to return every non-deleted row, ordered by requested_at DESC.
func (s *Store) ListInvites(ctx context.Context, status invite.Status) ([]invite.Invite, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	q := strings.Builder{}
	q.WriteString(`
SELECT id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
       expires_at, used_at, COALESCE(notes, ''), created_at, updated_at
FROM invite_requests
WHERE deleted_at IS NULL`)
	args := []any{}
	if status != "" {
		q.WriteString(" AND status = $1")
		args = append(args, string(status))
	}
	q.WriteString(" ORDER BY requested_at DESC LIMIT 500")
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list invites: %w", err)
	}
	defer rows.Close()
	var out []invite.Invite
	for rows.Next() {
		row, err := scanInviteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan invite row: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate invites: %w", err)
	}
	return out, nil
}

// ApproveInvite stamps the invite as approved, attaching the supplied token
// and expiry. Returns invite.ErrAlreadyReviewed when not in pending state.
func (s *Store) ApproveInvite(ctx context.Context, id, token string, expiresAt time.Time, reviewerID int64, notes string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE invite_requests
SET status = 'approved',
    invite_token = $2,
    expires_at = $3,
    reviewed_at = now(),
    reviewed_by = NULLIF($4, 0),
    notes = COALESCE(NULLIF($5, ''), notes),
    updated_at = now()
WHERE id = $1 AND status = 'pending' AND deleted_at IS NULL
RETURNING id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
          expires_at, used_at, COALESCE(notes, ''), created_at, updated_at`, id, token, expiresAt.UTC(), reviewerID, notes,
	)
	out, err := scanInviteRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Distinguish missing vs. already-reviewed.
			existing, lookupErr := s.FindInviteByID(ctx, id)
			if lookupErr != nil {
				return invite.Invite{}, lookupErr
			}
			if existing.Status != invite.StatusPending {
				return invite.Invite{}, invite.ErrAlreadyReviewed
			}
			return invite.Invite{}, invite.ErrNotFound
		}
		return invite.Invite{}, fmt.Errorf("approve invite: %w", err)
	}
	return out, nil
}

// RejectInvite stamps the invite as rejected.
func (s *Store) RejectInvite(ctx context.Context, id string, reviewerID int64, notes string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE invite_requests
SET status = 'rejected',
    reviewed_at = now(),
    reviewed_by = NULLIF($2, 0),
    notes = COALESCE(NULLIF($3, ''), notes),
    updated_at = now()
WHERE id = $1 AND status = 'pending' AND deleted_at IS NULL
RETURNING id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
          expires_at, used_at, COALESCE(notes, ''), created_at, updated_at`, id, reviewerID, notes,
	)
	out, err := scanInviteRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			existing, lookupErr := s.FindInviteByID(ctx, id)
			if lookupErr != nil {
				return invite.Invite{}, lookupErr
			}
			if existing.Status != invite.StatusPending {
				return invite.Invite{}, invite.ErrAlreadyReviewed
			}
			return invite.Invite{}, invite.ErrNotFound
		}
		return invite.Invite{}, fmt.Errorf("reject invite: %w", err)
	}
	return out, nil
}

// MarkInviteUsed stamps the invite as used when the recipient consumes the
// token. Returns invite.ErrExpired or invite.ErrAlreadyUsed as appropriate.
func (s *Store) MarkInviteUsed(ctx context.Context, token string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	existing, err := s.FindInviteByToken(ctx, token)
	if err != nil {
		return invite.Invite{}, err
	}
	if existing.Status == invite.StatusUsed {
		return existing, invite.ErrAlreadyUsed
	}
	if existing.ExpiresAt != nil && time.Now().After(*existing.ExpiresAt) {
		return existing, invite.ErrExpired
	}
	if existing.Status != invite.StatusApproved {
		return existing, invite.ErrInvalidToken
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE invite_requests
SET status = 'used', used_at = now(), updated_at = now()
WHERE id = $1 AND status = 'approved' AND deleted_at IS NULL
RETURNING id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
          expires_at, used_at, COALESCE(notes, ''), created_at, updated_at`, existing.ID,
	)
	out, err := scanInviteRow(row)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("mark invite used: %w", err)
	}
	return out, nil
}

// SoftDeleteInvite stamps deleted_at on the row.
func (s *Store) SoftDeleteInvite(ctx context.Context, id string) error {
	if s == nil {
		return ErrNoCredential
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE invite_requests SET deleted_at = now(), updated_at = now()
WHERE id = $1 AND deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("soft delete invite: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		return invite.ErrNotFound
	}
	return nil
}

// CountPendingInvites returns the number of pending invites for admin
// dashboard badges.
func (s *Store) CountPendingInvites(ctx context.Context) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	var count int64
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM invite_requests
WHERE status = 'pending' AND deleted_at IS NULL`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count pending invites: %w", err)
	}
	return count, nil
}

// EnsureApprovedInvite upserts an approved invite for email so the
// internal/invited access gate admits it. Idempotent: an existing approved or
// used invite is returned unchanged; a pending/rejected one is flipped to
// approved; otherwise a fresh approved row is inserted under newID. Wrapped in
// a transaction so the lookup and write stay consistent.
func (s *Store) EnsureApprovedInvite(ctx context.Context, newID, email string, reviewerID int64) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return invite.Invite{}, invite.ErrInvalidEmail
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("begin ensure-approved: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	out, err := ensureApprovedInviteTx(ctx, tx, newID, email, reviewerID)
	if err != nil {
		return invite.Invite{}, err
	}
	if err := tx.Commit(); err != nil {
		return invite.Invite{}, fmt.Errorf("commit ensure-approved: %w", err)
	}
	tx = nil
	return out, nil
}

// EnsureApprovedInviteTx is EnsureApprovedInvite inside the caller's
// transaction: the same lookup and write, committed (or rolled back) with
// the caller's other writes.
func (s *Store) EnsureApprovedInviteTx(ctx context.Context, tx *sql.Tx, newID, email string, reviewerID int64) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return invite.Invite{}, invite.ErrInvalidEmail
	}
	return ensureApprovedInviteTx(ctx, tx, newID, email, reviewerID)
}

// ensureApprovedInviteTx is the single implementation behind both: email is
// already normalised.
func ensureApprovedInviteTx(ctx context.Context, tx *sql.Tx, newID, email string, reviewerID int64) (invite.Invite, error) {
	var existingID, existingStatus string
	err := tx.QueryRowContext(ctx, `
SELECT id, status FROM invite_requests
WHERE lower(email) = $1 AND deleted_at IS NULL
ORDER BY requested_at DESC
LIMIT 1`, email).Scan(&existingID, &existingStatus)

	targetID := newID
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, insErr := tx.ExecContext(ctx, `
INSERT INTO invite_requests (id, email, status, reviewed_at, reviewed_by, notes)
VALUES ($1, lower($2), 'approved', now(), NULLIF($3, 0), 'auto-approved (pre-assignment)')`,
			newID, email, reviewerID); insErr != nil {
			return invite.Invite{}, fmt.Errorf("insert approved invite: %w", insErr)
		}
	case err != nil:
		return invite.Invite{}, fmt.Errorf("lookup invite: %w", err)
	default:
		targetID = existingID
		if existingStatus != string(invite.StatusApproved) && existingStatus != string(invite.StatusUsed) {
			if _, updErr := tx.ExecContext(ctx, `
UPDATE invite_requests
SET status = 'approved',
    reviewed_at = COALESCE(reviewed_at, now()),
    reviewed_by = COALESCE(reviewed_by, NULLIF($2, 0)),
    updated_at = now()
WHERE id = $1`, existingID, reviewerID); updErr != nil {
				return invite.Invite{}, fmt.Errorf("approve existing invite: %w", updErr)
			}
		}
	}

	row := tx.QueryRowContext(ctx, `
SELECT id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
       expires_at, used_at, COALESCE(notes, ''), created_at, updated_at
FROM invite_requests WHERE id = $1`, targetID)
	out, err := scanInviteRow(row)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("reload ensured invite: %w", err)
	}
	return out, nil
}

func scanInviteRow(scanner rowScanner) (invite.Invite, error) {
	var (
		out         invite.Invite
		token       sql.NullString
		reviewedAt  sql.NullTime
		reviewedBy  sql.NullInt64
		expiresAt   sql.NullTime
		usedAt      sql.NullTime
		statusStr   string
	)
	if err := scanner.Scan(
		&out.ID, &out.Email, &statusStr, &token, &out.RequestedAt,
		&reviewedAt, &reviewedBy, &expiresAt, &usedAt, &out.Notes,
		&out.CreatedAt, &out.UpdatedAt,
	); err != nil {
		return invite.Invite{}, err
	}
	out.Status = invite.Status(statusStr)
	if token.Valid {
		out.InviteToken = token.String
	}
	if reviewedAt.Valid {
		t := reviewedAt.Time
		out.ReviewedAt = &t
	}
	if reviewedBy.Valid {
		v := reviewedBy.Int64
		out.ReviewedBy = &v
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		out.ExpiresAt = &t
	}
	if usedAt.Valid {
		t := usedAt.Time
		out.UsedAt = &t
	}
	return out, nil
}
