package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strconv"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/contract/utils/platformerrors"
)

// The membership fact must name the same organization as the key's immutable
// payer. A team grant from another organization is never a valid attribution.
// Fixed role names are not consulted: a live team.view grant is required.
const defaultTeamMembershipQuery = `
SELECT a.id FROM rbac_assignments a
JOIN memberships m ON m.user_id = $1 AND m.organization_id = $2
JOIN organizations o ON o.id = m.organization_id
WHERE a.principal_kind = 'user' AND a.principal_id = $4
 AND a.scope_kind = 'team' AND a.scope_id = $3 AND a.organization_id = $2
 AND (a.expires_at IS NULL OR a.expires_at > now())
 AND m.status = 'active' AND m.deleted_at IS NULL
 AND o.archived_at IS NULL AND o.deleted_at IS NULL
 AND EXISTS (SELECT 1 FROM rbac_role_grants g JOIN rbac_permission_catalog p ON p.id = g.permission_id
             WHERE g.role_id = a.role_id AND p.name = 'team.view')
LIMIT 1`

func (s *Store) IsDefaultTeamMember(ctx context.Context, userID, orgID, teamID int64) (bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, defaultTeamMembershipQuery, userID, orgID, teamID, strconv.FormatInt(userID, 10)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to verify key team membership", "9eac0e5f-9017-443b-b26f-abec791f31b9")
	}
	return true, nil
}

func (s *Store) createDefaultTeamKey(ctx context.Context, key apikey.Key) (apikey.Key, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return apikey.Key{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to begin team key creation", "3e1701bc-a9b4-43b2-b888-3d0eb5d32ddd")
	}
	defer func() { _ = tx.Rollback() }() // no-op once committed
	var id int64
	err = tx.QueryRowContext(ctx, defaultTeamMembershipQuery+" FOR SHARE OF a, m, o", key.UserID, key.OrganizationID, key.DefaultTeamID, strconv.FormatInt(key.UserID, 10)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return apikey.Key{}, apikey.ErrDefaultTeamUnavailable
	}
	if err != nil {
		return apikey.Key{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to lock key team membership", "56e4a8c1-d04d-4776-a65a-365b803a1544")
	}
	out, err := insertAPIKey(ctx, tx, key)
	if err != nil {
		return apikey.Key{}, err
	}
	if err = tx.Commit(); err != nil {
		return apikey.Key{}, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to commit team key creation", "1c4a2315-1aa7-4205-bda2-58f4a7c6ca95")
	}
	return out, nil
}
