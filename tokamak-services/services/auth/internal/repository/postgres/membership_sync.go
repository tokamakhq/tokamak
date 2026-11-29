package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/rbac"
)

// Membership-driven RBAC writes. These are the ONLY channel through which
// core's business flows (org enrollment, team rosters, team creation,
// entity deletion) produce RBAC state. Core keeps its rosters as business
// data; authorization-as-data lives here, written exactly once.
//
// Semantics mirror the retired core-side rbac mirrors:
//   - replace-at-scope: a principal holds at most one role per scope; role
//     changes wipe the prior grant instead of accumulating.
//   - owners are never downgraded by routine member sync; ownership moves
//     only through SyncTeamOwner / explicit transfer.
//   - the owner-floor invariant (R8) is enforced for org and team scopes on
//     removal: the last healthy Owner of a live scope cannot be removed.
//   - entity deletion purges every assignment at the scope (the cascade the
//     core-side DB triggers used to provide).

// ErrUnknownPrincipal marks a membership fact about a user id with no auth
// identity row. Pre-consolidation core rows for humans who never logged in
// reference ids that will never authenticate (first login mints a fresh
// auth id and re-emits enrollment under it), so the dispatcher records and
// skips these instead of retrying forever.
var ErrUnknownPrincipal = errors.New("rbac: unknown principal (no auth identity)")

// principalExists reports whether a live auth users row backs the id.
func (s *Store) principalExists(ctx context.Context, userID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NULL)`, userID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check principal exists: %w", err)
	}
	return exists, nil
}

// SyncTeamMember upserts a user's team-scope role. roleName must be one of
// the team system roles (admin/manager/member). A user who currently owns
// the team is left untouched — ownership is not demotable via member sync.
func (s *Store) SyncTeamMember(ctx context.Context, teamID, userID, orgID int64, roleName string) error {
	if s == nil {
		return ErrNoCredential
	}
	roleName = strings.ToLower(strings.TrimSpace(roleName))
	if teamID <= 0 || userID <= 0 || roleName == "" {
		return rbac.ErrInvalidScopeID
	}
	if exists, err := s.principalExists(ctx, userID); err != nil {
		return err
	} else if !exists {
		return ErrUnknownPrincipal
	}
	principalID := strconv.FormatInt(userID, 10)

	isOwner, err := s.principalHoldsRoleAtScope(ctx, principalID, "team", teamID, "owner")
	if err != nil {
		return err
	}
	if isOwner {
		return nil
	}

	roleID, err := s.systemRoleID(ctx, "team", roleName)
	if err != nil {
		return fmt.Errorf("%w: team/%s", rbac.ErrInvalidRole, roleName)
	}
	return s.replacePrincipalAtScope(ctx, principalID, roleID, "team", teamID, orgID)
}

// SyncTeamOwner upserts a user's team-scope role to Owner. Called from the
// team-create path (and ownership backfills) so a fresh team always has a
// healthy owner before its first member sync — otherwise the owner floor
// would reject that first member write.
func (s *Store) SyncTeamOwner(ctx context.Context, teamID, userID, orgID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if teamID <= 0 || userID <= 0 {
		return rbac.ErrInvalidScopeID
	}
	if exists, err := s.principalExists(ctx, userID); err != nil {
		return err
	} else if !exists {
		return ErrUnknownPrincipal
	}
	roleID, err := s.systemRoleID(ctx, "team", "owner")
	if err != nil {
		return err
	}
	return s.replacePrincipalAtScope(ctx, strconv.FormatInt(userID, 10), roleID, "team", teamID, orgID)
}

// SyncTeamMemberRemoval drops the user's team-scope assignments. Refuses to
// remove the team's last healthy Owner (rbac.ErrScopeOwnerFloor) — delete
// the team (PurgeScopeAssignments) or transfer ownership first.
func (s *Store) SyncTeamMemberRemoval(ctx context.Context, teamID, userID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if teamID <= 0 || userID <= 0 {
		return rbac.ErrInvalidScopeID
	}
	return s.removePrincipalAtScope(ctx, strconv.FormatInt(userID, 10), "team", teamID)
}

// SyncOrgMemberRemoval drops the user's membership row and org-scope
// assignments. Refuses to remove the org's last healthy Owner.
func (s *Store) SyncOrgMemberRemoval(ctx context.Context, orgID, userID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if orgID <= 0 || userID <= 0 {
		return rbac.ErrInvalidScopeID
	}
	principalID := strconv.FormatInt(userID, 10)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin org member removal: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return err
	}
	// One transaction, in the lock order SyncMembershipMirrorState uses: the
	// membership row, the owner rows, the user's org-bound keys, sessions,
	// the users row, rbac_meta. Deleting the membership first is safe: the
	// owner floor does not read memberships, and a floor refusal rolls the
	// whole removal back.
	if _, err := tx.ExecContext(ctx, `
DELETE FROM memberships WHERE organization_id = $1 AND user_id = $2`, orgID, userID); err != nil {
		return fmt.Errorf("delete membership mirror: %w", err)
	}
	orphans, err := wouldOrphanScope(ctx, tx, principalID, "org", orgID)
	if err != nil {
		return err
	}
	if orphans {
		return rbac.ErrScopeOwnerFloor
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'org' AND scope_id = $2`,
		principalID, orgID); err != nil {
		return fmt.Errorf("delete assignments at scope: %w", err)
	}
	// Keys follow the membership: the user's keys bound to this org
	// stop working now and are never re-enabled automatically; keys bound to
	// their personal org or any other org are untouched.
	if err := disableOrgBoundKeysTx(ctx, tx, orgID, userID, apikey.DisabledReasonOrgMembershipRemoved); err != nil {
		return err
	}
	if err := endOrgSessionsTx(ctx, tx, orgID, userID); err != nil {
		return err
	}
	if err := bumpRBACVersionTx(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit org member removal: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "membership.remove", TargetKind: "org", TargetID: orgID,
		Before: jsonObject(map[string]any{"principal_id": principalID})})
	return nil
}

// PurgeScopeAssignments removes every assignment at a scope. The cascade for
// entity deletion: when core deletes a team/project/board the scope ceases to
// exist, so the owner floor does not apply. Platform scope is never purgeable.
func (s *Store) PurgeScopeAssignments(ctx context.Context, scopeKind string, scopeID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	scopeKind = strings.ToLower(strings.TrimSpace(scopeKind))
	if scopeKind == "" || scopeKind == "platform" || !rbac.IsValidScopeKind(scopeKind) {
		return rbac.ErrInvalidScopeKind
	}
	if scopeID <= 0 {
		return rbac.ErrInvalidScopeID
	}
	if _, err := s.db.ExecContext(ctx, `
DELETE FROM rbac_assignments WHERE scope_kind = $1 AND scope_id = $2`, scopeKind, scopeID); err != nil {
		return fmt.Errorf("purge scope assignments: %w", err)
	}
	s.recordAudit(ctx, auditEntry{Action: "scope.purge", TargetKind: scopeKind, TargetID: scopeID})
	return s.bumpRBACVersion(ctx)
}

// replacePrincipalAtScope wipes the principal's assignments at the scope and
// inserts the target role, in one transaction so a crash can't leave the
// principal role-less. No-ops when the principal already holds exactly the
// target role.
func (s *Store) replacePrincipalAtScope(ctx context.Context, principalID string, roleID int64, scopeKind string, scopeID, orgID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin replace-at-scope: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	// organization_id is part of "exact" even though it is only denormalized
	// context, because the insert below degrades it to NULL when the org mirror
	// row has not arrived yet (outbox events are independent and unordered).
	// Matching on principal/scope/role alone made that degradation PERMANENT: a
	// later re-sync of the same role short-circuited here and never repaired the
	// NULL. Readers that scope by organization — the API key's derived default
	// team, and per-org custom roles — then see nothing for that grant and
	// cannot tell it from "no grant at all".
	var alreadyExact bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1 FROM rbac_assignments
  WHERE principal_kind = 'user' AND principal_id = $1
    AND scope_kind = $2 AND scope_id = $3 AND role_id = $4
    AND organization_id IS NOT DISTINCT FROM (SELECT id FROM organizations WHERE id = $5)
)`, principalID, scopeKind, scopeID, roleID, orgRef(orgID)).Scan(&alreadyExact); err != nil {
		return fmt.Errorf("check existing assignment: %w", err)
	}
	if alreadyExact {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = $2 AND scope_id = $3`,
		principalID, scopeKind, scopeID); err != nil {
		return fmt.Errorf("clear prior assignments at scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, organization_id)
VALUES ($1, 'user', $2, $3, $4, $5, (SELECT id FROM organizations WHERE id = $6))`,
		newRBACPublicID("rba"), principalID, roleID, scopeKind, scopeID, orgRef(orgID)); err != nil {
		return fmt.Errorf("insert assignment at scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit replace-at-scope: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "membership.role.set", TargetKind: scopeKind, TargetID: scopeID,
		After: jsonObject(map[string]any{"principal_id": principalID, "role_id": roleID})})
	return nil
}

// removePrincipalAtScope deletes the principal's assignments at the scope,
// refusing when that would strip the scope's last healthy Owner (R8).
func (s *Store) removePrincipalAtScope(ctx context.Context, principalID, scopeKind string, scopeID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin remove-at-scope: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	// Owner floor (R8). The locked read, the liveness predicate and the
	// principal-kind filter all live in lockScopeOwners so this path cannot
	// drift from the RBAC-admin and roster-sync paths.
	orphans, err := wouldOrphanScope(ctx, tx, principalID, scopeKind, scopeID)
	if err != nil {
		return err
	}
	if orphans {
		return rbac.ErrScopeOwnerFloor
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = $2 AND scope_id = $3`,
		principalID, scopeKind, scopeID); err != nil {
		return fmt.Errorf("delete assignments at scope: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit remove-at-scope: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "membership.remove", TargetKind: scopeKind, TargetID: scopeID,
		Before: jsonObject(map[string]any{"principal_id": principalID})})
	return nil
}

// principalHoldsRoleAtScope reports whether the principal holds a live
// assignment of the named system role at the scope.
func (s *Store) principalHoldsRoleAtScope(ctx context.Context, principalID, scopeKind string, scopeID int64, roleName string) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1
  FROM rbac_assignments a
  JOIN rbac_role_definitions r ON r.id = a.role_id
  WHERE a.principal_kind = 'user' AND a.principal_id = $1
    AND a.scope_kind = $2 AND a.scope_id = $3
    AND r.name = $4
    AND (a.expires_at IS NULL OR a.expires_at > now())
)`, principalID, scopeKind, scopeID, roleName).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check role at scope: %w", err)
	}
	return exists, nil
}

// orgRef renders an organization id for a nullable organization_id column:
// anything non-positive becomes NULL rather than 0, which has no FK target.
//
// It is a helper rather than two inline blocks because the INSERT and the
// "is this assignment already exact" check must agree about what the column
// holds — when they disagreed, a grant written with a NULL org could never be
// recognised as needing repair.
func orgRef(orgID int64) any {
	if orgID > 0 {
		return orgID
	}
	return nil
}
