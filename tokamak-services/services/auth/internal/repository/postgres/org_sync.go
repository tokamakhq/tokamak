package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tokamak/auth/internal/domain/rbac"
)

// OrgMirror is the subset of a core organization mirrored into the auth store.
type OrgMirror struct {
	ID         int64
	PublicID   string
	Slug       string
	Name       string
	ArchivedAt *time.Time
	// IsPersonal mirrors core's organizations.is_personal (auth
	// the schema). The handler derives it from the slug shape when an older core
	// sends a payload without the field.
	IsPersonal bool
}

// SyncOrganizationMirror upserts an organization mirrored from core, preserving
// the core id so memberships and users.active_organization_id stay aligned.
func (s *Store) SyncOrganizationMirror(ctx context.Context, in OrgMirror) error {
	if s == nil {
		return ErrNoCredential
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO organizations (id, public_id, slug, name, archived_at, is_personal, created_at, updated_at)
VALUES ($1, $2, NULLIF($3, ''), $4, $5, $6, now(), now())
ON CONFLICT (id) DO UPDATE SET
  public_id = EXCLUDED.public_id,
  slug = EXCLUDED.slug,
  name = EXCLUDED.name,
  archived_at = EXCLUDED.archived_at,
  is_personal = EXCLUDED.is_personal,
  updated_at = now()`,
		in.ID, in.PublicID, in.Slug, in.Name, in.ArchivedAt, in.IsPersonal); err != nil {
		return fmt.Errorf("sync organization mirror: %w", err)
	}
	return nil
}

// SyncMembershipMirror upserts a membership mirrored from core and replaces the
// user's org-scope RBAC assignment so the gateway (which authorizes from auth's
// rbac_assignments) recognizes the member. Idempotent. The membership upsert
// and the assignment replacement commit in one transaction so a crash can't
// record the membership while leaving the member grant-less (same discipline
// as replacePrincipalAtScope on the team path).
func (s *Store) SyncMembershipMirror(ctx context.Context, orgID, userID int64, roleName string) error {
	return s.SyncMembershipMirrorState(ctx, orgID, userID, roleName, nil)
}

// SyncMembershipMirrorState routes one org.member.upsert fact. A STATE fact
// (disabled non-nil, disable / re-enable) goes to SyncMembershipState and
// its role, if any, is ignored: auth never replaces the role from a state fact,
// so a disable decided on an older read cannot write that
// older role back. Otherwise it is a role fact (syncMembershipRole).
func (s *Store) SyncMembershipMirrorState(ctx context.Context, orgID, userID int64, roleName string, disabled *bool, teamIDs ...int64) error {
	if disabled != nil {
		return s.SyncMembershipState(ctx, orgID, userID, *disabled, teamIDs...)
	}
	return s.syncMembershipRole(ctx, orgID, userID, roleName)
}

// syncMembershipRole upserts the membership row and replaces the org-scope
// assignment. It never changes the disabled state: a disabled membership keeps
// status 'disabled' through a role write.
func (s *Store) syncMembershipRole(ctx context.Context, orgID, userID int64, roleName string) error {
	if s == nil {
		return ErrNoCredential
	}
	if exists, err := s.principalExists(ctx, userID); err != nil {
		return err
	} else if !exists {
		return ErrUnknownPrincipal
	}

	// Resolve the org-scope system role by name. A missing role is not an
	// error: the membership row alone is then the whole write.
	var roleID int64
	haveRole := true
	err := s.db.QueryRowContext(ctx, `
SELECT id FROM rbac_role_definitions
WHERE scope_kind = 'org' AND name = $1
ORDER BY COALESCE(is_system, false) DESC, id ASC
LIMIT 1`, roleName).Scan(&roleID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("resolve org role for sync: %w", err)
		}
		haveRole = false
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin membership sync: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return err
	}
	// A disabled membership keeps status 'disabled' through a role write: the
	// state changes only through SyncMembershipState.
	if _, err := tx.ExecContext(ctx, `
INSERT INTO memberships (organization_id, user_id, role_name, status, created_at, updated_at)
VALUES ($1, $2, $3, 'active', now(), now())
ON CONFLICT (organization_id, user_id) DO UPDATE SET
  role_name = EXCLUDED.role_name,
  status = CASE WHEN memberships.disabled_at IS NULL THEN 'active' ELSE 'disabled' END,
  updated_at = now()`, orgID, userID, roleName); err != nil {
		return fmt.Errorf("sync membership mirror: %w", err)
	}

	principalID := strconv.FormatInt(userID, 10)
	replacedAssignment := false
	if haveRole {
		var alreadyExact bool
		if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM rbac_assignments
  WHERE principal_kind = 'user' AND principal_id = $1
    AND scope_kind = 'org' AND scope_id = $2 AND role_id = $3
)`, principalID, orgID, roleID).Scan(&alreadyExact); err != nil {
			return fmt.Errorf("check existing org assignment: %w", err)
		}
		if !alreadyExact {
			// Owner floor (R8) before the replace. This path deletes the
			// user's prior org assignment outright, so a roster sync that
			// demotes the org's last owner (owner -> member) would leave the
			// org ownerless — the same gap Store.Revoke had at org scope.
			//
			// Uses the shared LOCKED predicate. The first version of this
			// check was a plain SELECT EXISTS, which is not equivalent: under
			// READ COMMITTED two sessions demoting the last two owners each
			// read the other as remaining and both proceed. The lock is part
			// of the predicate, not an optimisation.
			//
			// Ownership transfer does not trip this: it promotes first, so a
			// second live owner exists by the time the demote runs.
			if roleName != "owner" {
				orphans, err := wouldOrphanScope(ctx, tx, principalID, "org", orgID)
				if err != nil {
					return err
				}
				if orphans {
					return rbac.ErrScopeOwnerFloor
				}
			}
			// Replace any prior org-scope assignment for this user at this org
			// so a role change (e.g. member -> admin) doesn't leave a stale
			// grant.
			if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'org' AND scope_id = $2`,
				principalID, orgID); err != nil {
				return fmt.Errorf("clear prior org assignment for sync: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
VALUES ($1, 'user', $2, $3, 'org', $4, (SELECT id FROM organizations WHERE id = $5))`,
				newRBACPublicID("rba"), principalID, roleID, orgID, orgID); err != nil {
				return fmt.Errorf("assign org role for sync: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
				return fmt.Errorf("bump auth rbac version: %w", err)
			}
			replacedAssignment = true
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit membership sync: %w", err)
	}
	tx = nil
	if replacedAssignment {
		s.recordAudit(ctx, auditEntry{Action: "membership.role.set", TargetKind: "org", TargetID: orgID,
			After: jsonObject(map[string]any{"principal_id": principalID, "role_id": roleID})})
	}
	return nil
}
