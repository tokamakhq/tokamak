package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"tokamak/auth/internal/domain/rbac"
)

// EnsurePlatformOwnerByEmail grants the platform/owner system role to every
// non-deleted user matching email (case-insensitive). Used by the
// SYSTEM_ADMIN_EMAIL startup seed so allowlisted operators hold a real RBAC
// assignment in the authoritative store, not just the env-list bypass.
//
// Owner (not Admin) keeps the owner-floor invariant satisfiable from a cold
// start: platform Owner and Admin grant the same permissions, but the floor
// counts owner-capable grants, so seeding Owner can never deadlock a fresh
// deployment (same reasoning as the historical core-side seed).
//
// Matching by email may return several user rows — duplicate accounts from
// the pre-consolidation identity-sync era share an email. All of them get
// the grant so admin standing survives whichever row a session resolves to.
//
// Returns the number of users that received a new grant. Users that already
// hold a platform owner/admin assignment are skipped (idempotent re-runs).
func (s *Store) EnsurePlatformOwnerByEmail(ctx context.Context, email string) (int, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return 0, nil
	}

	rows, err := s.db.QueryContext(ctx, `
SELECT id FROM users
WHERE lower(email) = $1 AND deleted_at IS NULL
ORDER BY id`, email)
	if err != nil {
		return 0, fmt.Errorf("find users for platform-owner seed: %w", err)
	}
	defer rows.Close()
	var userIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, fmt.Errorf("scan user for platform-owner seed: %w", err)
		}
		userIDs = append(userIDs, id)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate users for platform-owner seed: %w", err)
	}
	if len(userIDs) == 0 {
		return 0, nil
	}

	roleID, err := s.systemRoleID(ctx, "platform", "owner")
	if err != nil {
		return 0, err
	}

	granted := 0
	for _, userID := range userIDs {
		principalID := strconv.FormatInt(userID, 10)
		has, err := s.hasPlatformOwnerOrAdmin(ctx, principalID)
		if err != nil {
			return granted, err
		}
		if has {
			continue
		}
		if _, err := s.Assign(ctx, rbac.AssignInput{
			PrincipalKind: rbac.PrincipalKindUser,
			PrincipalID:   principalID,
			RoleID:        roleID,
			ScopeKind:     "platform",
		}); err != nil {
			return granted, fmt.Errorf("assign platform owner to user %d: %w", userID, err)
		}
		granted++
	}
	return granted, nil
}

// EnsurePlatformOwnerByUserID grants the platform/owner system role to
// exactly one user, through the same audited RBAC write path the
// SYSTEM_ADMIN_EMAIL seed uses. Unlike that seed it requires a DURABLE Owner
// assignment: a platform Admin is not an Owner and still receives the grant,
// and an Owner assignment with an expiry is made permanent (Assign upserts
// the platform row with expires_at cleared), because the caller records a
// permanent outcome on the strength of it. It reports whether an assignment
// was written. The operator CLI (bootstrap-admin and
// set-password --platform-owner) uses it, always with an ID resolved by the
// provisioning store, never an email.
func (s *Store) EnsurePlatformOwnerByUserID(ctx context.Context, userID int64) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin platform owner grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	granted, err := s.EnsurePlatformOwnerTx(ctx, tx, userID)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit platform owner grant: %w", err)
	}
	return granted, nil
}

// EnsurePlatformOwnerTx is EnsurePlatformOwnerByUserID inside the caller's
// transaction: the exact durable-Owner check and, when needed, AssignTx (the
// audited write with its version bump), committed with the caller's other
// writes.
func (s *Store) EnsurePlatformOwnerTx(ctx context.Context, tx *sql.Tx, userID int64) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	if userID <= 0 {
		return false, ErrInvalidCredential
	}
	roleID, err := systemRoleIDOn(ctx, tx, "platform", "owner")
	if err != nil {
		return false, err
	}
	principalID := strconv.FormatInt(userID, 10)
	has, err := hasDurablePlatformRole(ctx, tx, principalID, roleID)
	if err != nil {
		return false, err
	}
	if has {
		return false, nil
	}
	if _, err := s.AssignTx(ctx, tx, rbac.AssignInput{
		PrincipalKind: rbac.PrincipalKindUser,
		PrincipalID:   principalID,
		RoleID:        roleID,
		ScopeKind:     "platform",
	}); err != nil {
		return false, fmt.Errorf("assign platform owner to user %d: %w", userID, err)
	}
	return true, nil
}

// systemRoleID resolves a system role by (scope_kind, name). Catalog rows are
// seeded by the schema; a missing role means the store predates the
// seed, which is a deployment error worth surfacing loudly.
func (s *Store) systemRoleID(ctx context.Context, scopeKind, name string) (int64, error) {
	return systemRoleIDOn(ctx, s.db, scopeKind, name)
}

// systemRoleIDOn is systemRoleID through a pool or a transaction.
func systemRoleIDOn(ctx context.Context, q rowQuerier, scopeKind, name string) (int64, error) {
	var roleID int64
	err := q.QueryRowContext(ctx, `
SELECT id FROM rbac_role_definitions
WHERE scope_kind = $1 AND name = $2 AND organization_id IS NULL
ORDER BY COALESCE(is_system, false) DESC, id ASC
LIMIT 1`, scopeKind, name).Scan(&roleID)
	if err != nil {
		return 0, fmt.Errorf("resolve system role %s/%s: %w", scopeKind, name, err)
	}
	return roleID, nil
}

// hasDurablePlatformRole reports whether the principal holds a platform-scope
// assignment of exactly roleID with no expiry.
func (s *Store) hasDurablePlatformRole(ctx context.Context, principalID string, roleID int64) (bool, error) {
	return hasDurablePlatformRole(ctx, s.db, principalID, roleID)
}

func hasDurablePlatformRole(ctx context.Context, q rowQuerier, principalID string, roleID int64) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM rbac_assignments a
  WHERE a.principal_kind = 'user'
    AND a.principal_id = $1
    AND a.scope_kind = 'platform'
    AND a.role_id = $2
    AND a.expires_at IS NULL
)`, principalID, roleID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check existing platform role: %w", err)
	}
	return exists, nil
}

// hasPlatformOwnerOrAdmin reports whether the principal already holds a live
// platform-scope owner or admin assignment. Both roles grant the identical
// permission set at platform scope, so either satisfies the seed.
func (s *Store) hasPlatformOwnerOrAdmin(ctx context.Context, principalID string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1
  FROM rbac_assignments a
  JOIN rbac_role_definitions r ON r.id = a.role_id
  WHERE a.principal_kind = 'user'
    AND a.principal_id = $1
    AND a.scope_kind = 'platform'
    AND r.name IN ('owner', 'admin')
    AND (a.expires_at IS NULL OR a.expires_at > now())
)`, principalID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check existing platform grant: %w", err)
	}
	return exists, nil
}
