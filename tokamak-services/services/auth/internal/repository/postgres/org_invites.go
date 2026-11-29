package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"tokamak/auth/internal/domain/invite"
)

// orgInviteColumns is the projection for rows that carry the organization
// fields. Kept separate from the platform access-request queries so those
// keep their existing column list and scanner untouched.
const orgInviteColumns = `id, email, status, invite_token, requested_at, reviewed_at, reviewed_by,
          expires_at, used_at, COALESCE(notes, ''), created_at, updated_at,
          organization_id, COALESCE(role_name, 'member'), invited_by_user_id,
          organization_name, team_ids, delivery_status, delivery_attempts,
          delivery_error, delivered_at, accepted_by_user_id, acceptance_completed_at`

func scanOrgInviteRow(scanner rowScanner) (invite.Invite, error) {
	var (
		out        invite.Invite
		token      sql.NullString
		reviewedAt sql.NullTime
		reviewedBy sql.NullInt64
		expiresAt  sql.NullTime
		usedAt     sql.NullTime
		statusStr  string
		orgID      sql.NullInt64
		roleName   string
		invitedBy  sql.NullInt64
		teamIDs    []byte
	)
	if err := scanner.Scan(
		&out.ID, &out.Email, &statusStr, &token, &out.RequestedAt,
		&reviewedAt, &reviewedBy, &expiresAt, &usedAt, &out.Notes,
		&out.CreatedAt, &out.UpdatedAt,
		&orgID, &roleName, &invitedBy,
		&out.OrganizationName, &teamIDs, &out.DeliveryStatus, &out.DeliveryAttempts,
		&out.DeliveryError, &out.DeliveredAt, &out.AcceptedByUserID, &out.AcceptanceCompletedAt,
	); err != nil {
		return invite.Invite{}, err
	}
	if err := json.Unmarshal(teamIDs, &out.TeamIDs); err != nil {
		return invite.Invite{}, fmt.Errorf("decode invitation team selection: %w", err)
	}
	out.Status = invite.Status(statusStr)
	out.RoleName = invite.Role(roleName)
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
	if orgID.Valid {
		v := orgID.Int64
		out.OrganizationID = &v
	}
	if invitedBy.Valid {
		v := invitedBy.Int64
		out.InvitedByUserID = &v
	}
	return out, nil
}

// CreateOrgInvite inserts an organization invitation, already approved and
// carrying its single-use token.
//
// Born approved on purpose: a platform access request is submitted by the
// prospective user and needs an admin to approve it, but this one IS the
// admin's act — there is nobody left to approve. That also means the row
// satisfies HasApprovedInvite, so inviting an external address into an
// organization grants them platform access in the same step rather than
// stranding them at the access gate.
//
// Returns invite.ErrAlreadyExists when a live invitation for the same
// (organization, email) already exists — surfaced from the partial unique
// index rather than a read-then-write, so two concurrent invites cannot both
// pass the check.
func (s *Store) CreateOrgInvite(ctx context.Context, in invite.Invite) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	if in.OrganizationID == nil || *in.OrganizationID <= 0 {
		return invite.Invite{}, invite.ErrInvalidOrg
	}
	var invitedBy any
	if in.InvitedByUserID != nil && *in.InvitedByUserID > 0 {
		invitedBy = *in.InvitedByUserID
	}
	var expiresAt any
	if in.ExpiresAt != nil {
		expiresAt = *in.ExpiresAt
	}
	if in.TeamIDs == nil {
		in.TeamIDs = []int64{}
	}
	teamIDs, err := json.Marshal(in.TeamIDs)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("encode invitation teams: %w", err)
	}
	if in.DeliveryStatus == "" {
		in.DeliveryStatus = "not_configured"
	}
	row := s.db.QueryRowContext(ctx, `
INSERT INTO invite_requests
  (id, email, status, invite_token, notes, organization_id, role_name, invited_by_user_id,
   reviewed_at, reviewed_by, expires_at, organization_name, team_ids, delivery_status)
VALUES ($1, lower($2), 'approved', $3, NULLIF($4, ''), $5, $6, $7, now(), $7, $8, $9, $10::jsonb, $11)
RETURNING `+orgInviteColumns,
		in.ID, in.Email, in.InviteToken, in.Notes, *in.OrganizationID, string(in.RoleName), invitedBy, expiresAt,
		in.OrganizationName, string(teamIDs), in.DeliveryStatus,
	)
	out, err := scanOrgInviteRow(row)
	if err != nil {
		if isUniqueViolation(err) {
			return invite.Invite{}, invite.ErrAlreadyExists
		}
		return invite.Invite{}, fmt.Errorf("insert org invite: %w", err)
	}
	return out, nil
}

// ListOrgInvites returns an organization's invitations, newest first.
// Revoked rows are excluded; consumed ones are kept so an admin can see who
// has joined through an invitation.
func (s *Store) ListOrgInvites(ctx context.Context, orgID int64) ([]invite.Invite, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	if orgID <= 0 {
		return nil, invite.ErrInvalidOrg
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT `+orgInviteColumns+`
FROM invite_requests
WHERE organization_id = $1 AND deleted_at IS NULL
ORDER BY created_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list org invites: %w", err)
	}
	defer rows.Close()

	out := make([]invite.Invite, 0)
	for rows.Next() {
		item, err := scanOrgInviteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan org invite: %w", err)
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate org invites: %w", err)
	}
	return out, nil
}

// FindOrgInviteByToken resolves a live organization invitation by its token.
// Returns invite.ErrNotFound when the token is unknown, revoked, or belongs to
// a platform access request rather than an organization invitation.
func (s *Store) FindOrgInviteByToken(ctx context.Context, token string) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return invite.Invite{}, invite.ErrInvalidToken
	}
	row := s.db.QueryRowContext(ctx, `
SELECT `+orgInviteColumns+`
FROM invite_requests
WHERE invite_token = $1 AND organization_id IS NOT NULL AND deleted_at IS NULL`, token)
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return invite.Invite{}, invite.ErrNotFound
	}
	if err != nil {
		return invite.Invite{}, fmt.Errorf("find org invite by token: %w", err)
	}
	return out, nil
}

// RevokeOrgInvite soft-deletes an invitation, scoped to the organization that
// issued it.
//
// The orgID predicate is the authorization boundary, not a convenience: the
// caller is an admin of ONE organization, and without it an id from another
// org would be revocable by anyone who could guess it.
func (s *Store) RevokeOrgInvite(ctx context.Context, orgID int64, id string) error {
	if s == nil {
		return ErrNoCredential
	}
	if orgID <= 0 {
		return invite.ErrInvalidOrg
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE invite_requests
SET deleted_at = now(), updated_at = now()
WHERE id = $1 AND organization_id = $2 AND deleted_at IS NULL
  AND (used_at IS NULL OR acceptance_completed_at IS NULL)`, strings.TrimSpace(id), orgID)
	if err != nil {
		return fmt.Errorf("revoke org invite: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("revoke org invite rows: %w", err)
	}
	if affected == 0 {
		return invite.ErrNotFound
	}
	return nil
}

// MarkOrgInviteAccepted consumes an invitation: it stamps used_at and flips
// the status to 'used'.
//
// Consumption is atomic and binds the record to one recipient. That same
// recipient can resume interrupted grants; other identities cannot reuse it.
func (s *Store) MarkOrgInviteAccepted(ctx context.Context, token string, acceptedBy int64) (invite.Invite, error) {
	if s == nil {
		return invite.Invite{}, ErrNoCredential
	}
	token = strings.TrimSpace(token)
	if token == "" || acceptedBy <= 0 {
		return invite.Invite{}, invite.ErrInvalidToken
	}
	var acceptor any
	if acceptedBy > 0 {
		acceptor = acceptedBy
	}
	row := s.db.QueryRowContext(ctx, `
UPDATE invite_requests
SET status = 'used', used_at = now(), updated_at = now(),
    accepted_by_user_id = $2
WHERE invite_token = $1
  AND organization_id IS NOT NULL
  AND deleted_at IS NULL
  AND used_at IS NULL
  AND status = 'approved'
  AND (expires_at IS NULL OR expires_at > now())
RETURNING `+orgInviteColumns, token, acceptor)
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		// Either the token never existed, or somebody already consumed it.
		// Distinguish the two so the caller can say which.
		existing, findErr := s.FindOrgInviteByToken(ctx, token)
		if findErr != nil {
			return invite.Invite{}, findErr
		}
		if existing.UsedAt != nil {
			if existing.AcceptedByUserID != nil && *existing.AcceptedByUserID == acceptedBy {
				return existing, nil
			}
			return invite.Invite{}, invite.ErrAlreadyUsed
		}
		if existing.ExpiresAt != nil {
			return invite.Invite{}, invite.ErrExpired
		}
		return invite.Invite{}, invite.ErrNotFound
	}
	if err != nil {
		return invite.Invite{}, fmt.Errorf("mark org invite accepted: %w", err)
	}
	return out, nil
}

// FindOrgInviteByID is scoped even though only the trusted service API reaches
// it. Returned tokens stay internal for delivery; HTTP listings omit them.
func (s *Store) FindOrgInviteByID(ctx context.Context, orgID int64, id string) (invite.Invite, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+orgInviteColumns+`
FROM invite_requests WHERE id = $1 AND organization_id = $2 AND deleted_at IS NULL`, id, orgID)
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return invite.Invite{}, invite.ErrNotFound
	}
	if err != nil {
		return invite.Invite{}, fmt.Errorf("find scoped org invite: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateOrgInviteTeams(ctx context.Context, orgID int64, id string, ids []int64) (invite.Invite, error) {
	if err := invite.ValidateTeamIDs(ids); err != nil {
		return invite.Invite{}, err
	}
	if ids == nil {
		ids = []int64{}
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return invite.Invite{}, fmt.Errorf("encode invitation teams: %w", err)
	}
	row := s.db.QueryRowContext(ctx, `UPDATE invite_requests
SET team_ids = $3::jsonb, updated_at = now()
WHERE id = $1 AND organization_id = $2 AND deleted_at IS NULL
  AND status = 'approved' AND used_at IS NULL
  AND (expires_at IS NULL OR expires_at > now())
RETURNING `+orgInviteColumns, id, orgID, string(encoded))
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return invite.Invite{}, invite.ErrAlreadyUsed
	}
	if err != nil {
		return invite.Invite{}, fmt.Errorf("update invitation teams: %w", err)
	}
	return out, nil
}

// ClaimOrgInviteDelivery serializes retries with a short lease. A process crash
// can leave an uncertain SMTP outcome; a later retry sends the same link.
func (s *Store) ClaimOrgInviteDelivery(ctx context.Context, orgID int64, id string) (invite.Invite, bool, error) {
	row := s.db.QueryRowContext(ctx, `UPDATE invite_requests
SET delivery_status = 'pending', delivery_attempts = delivery_attempts + 1,
    delivery_error = '', updated_at = now()
WHERE id = $1 AND organization_id = $2 AND deleted_at IS NULL
  AND status = 'approved' AND used_at IS NULL
  AND (expires_at IS NULL OR expires_at > now())
  AND (delivery_status IN ('not_configured', 'failed')
       OR (delivery_status = 'pending' AND updated_at < now() - interval '1 minute'))
RETURNING `+orgInviteColumns, id, orgID)
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		existing, findErr := s.FindOrgInviteByID(ctx, orgID, id)
		return existing, false, findErr
	}
	if err != nil {
		return invite.Invite{}, false, fmt.Errorf("claim invitation delivery: %w", err)
	}
	return out, true, nil
}

func (s *Store) RecordOrgInviteDelivery(ctx context.Context, orgID int64, id string, attempt int, delivered bool) (invite.Invite, error) {
	status, detail := "failed", "Email delivery could not be confirmed. Retry delivery or share the invitation link."
	if delivered {
		status, detail = "delivered", ""
	}
	row := s.db.QueryRowContext(ctx, `UPDATE invite_requests
SET delivery_status = $4, delivery_error = $5,
    delivered_at = CASE WHEN $4 = 'delivered' THEN now() ELSE delivered_at END,
    updated_at = now()
WHERE id = $1 AND organization_id = $2 AND delivery_attempts = $3
RETURNING `+orgInviteColumns, id, orgID, attempt, status, detail)
	out, err := scanOrgInviteRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s.FindOrgInviteByID(ctx, orgID, id)
	}
	if err != nil {
		return invite.Invite{}, fmt.Errorf("record invitation delivery: %w", err)
	}
	return out, nil
}

func (s *Store) CompleteOrgInviteAcceptance(ctx context.Context, token string, userID int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE invite_requests
SET acceptance_completed_at = COALESCE(acceptance_completed_at, now()), updated_at = now()
WHERE invite_token = $1 AND accepted_by_user_id = $2 AND status = 'used'
  AND organization_id IS NOT NULL AND deleted_at IS NULL`, token, userID)
	if err != nil {
		return fmt.Errorf("complete invitation acceptance: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("complete invitation rows: %w", err)
	}
	if count != 1 {
		return invite.ErrNotFound
	}
	return nil
}
