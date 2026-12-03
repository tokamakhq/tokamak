package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/domain/rbac"
)

// roleClosureCTE expands every role id to itself plus everything it
// transitively inherits from. Joining grants through the closure makes
// custom roles (which hold permissions only via inheritance) resolve in the
// snapshot, the authorize gate, and the bulk scope reads alike.
const roleClosureCTE = `
role_closure AS (
  SELECT id AS root_id, id AS role_id FROM rbac_role_definitions
  UNION
  SELECT c.root_id, h.inherits_from_role_id
  FROM role_closure c
  JOIN rbac_role_hierarchy h ON h.role_id = c.role_id
)`

// --- Role hierarchy ----------------------------------------------------------

// RoleHierarchyEdge mirrors one inheritance edge.
type RoleHierarchyEdge struct {
	ID                 int64     `json:"id"`
	RoleID             int64     `json:"role_id"`
	InheritsFromRoleID int64     `json:"inherits_from_role_id"`
	CreatedAt          time.Time `json:"created_at"`
}

// ErrRoleHierarchyCycle is returned when an edge would create a cycle.
var ErrRoleHierarchyCycle = errors.New("rbac: role inheritance would create a cycle")

// AddRoleInheritance creates an inheritance edge after checking both roles
// exist, share a scope kind, and the edge does not close a cycle.
func (s *Store) AddRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID int64) (RoleHierarchyEdge, error) {
	if s == nil {
		return RoleHierarchyEdge{}, ErrNoCredential
	}
	if roleID <= 0 || inheritsFromRoleID <= 0 || roleID == inheritsFromRoleID {
		return RoleHierarchyEdge{}, rbac.ErrInvalidRole
	}
	var childScope, parentScope string
	var childSystem, parentSystem bool
	if err := s.db.QueryRowContext(ctx, `
SELECT
  (SELECT scope_kind FROM rbac_role_definitions WHERE id = $1),
  (SELECT scope_kind FROM rbac_role_definitions WHERE id = $2),
  (SELECT COALESCE(is_system, false) FROM rbac_role_definitions WHERE id = $1),
  (SELECT COALESCE(is_system, false) FROM rbac_role_definitions WHERE id = $2)`,
		roleID, inheritsFromRoleID).Scan(&childScope, &parentScope, &childSystem, &parentSystem); err != nil {
		return RoleHierarchyEdge{}, fmt.Errorf("load roles for inheritance: %w", err)
	}
	// Phase 2: a fixed role set whose members can be re-parented is not fixed.
	// Pointing `member` at `admin` changes what every member holds — a role
	// edit by another name, and exactly what the frozen enum prevents.
	//
	// Only the CHILD is guarded. A custom role inheriting FROM a system role
	// does not mutate the system role, and custom roles are themselves frozen,
	// so that direction cannot introduce anything new. The table holds zero
	// rows in production either way.
	if childSystem {
		return RoleHierarchyEdge{}, rbac.ErrRoleModelFrozen
	}
	_ = parentSystem
	if childScope == "" || parentScope == "" {
		return RoleHierarchyEdge{}, rbac.ErrInvalidRole
	}
	if childScope != parentScope {
		return RoleHierarchyEdge{}, fmt.Errorf("%w: cannot inherit across scope kinds (%s -> %s)",
			rbac.ErrInvalidScopeKind, childScope, parentScope)
	}

	// Cycle check: if anything the parent (transitively) inherits from is
	// the child, the new edge closes a loop.
	var cycles bool
	if err := s.db.QueryRowContext(ctx, `
WITH RECURSIVE up AS (
  SELECT inherits_from_role_id AS role_id FROM rbac_role_hierarchy WHERE role_id = $1
  UNION
  SELECT h.inherits_from_role_id FROM up u JOIN rbac_role_hierarchy h ON h.role_id = u.role_id
)
SELECT EXISTS (SELECT 1 FROM up WHERE role_id = $2)`, inheritsFromRoleID, roleID).Scan(&cycles); err != nil {
		return RoleHierarchyEdge{}, fmt.Errorf("check inheritance cycle: %w", err)
	}
	if cycles {
		return RoleHierarchyEdge{}, ErrRoleHierarchyCycle
	}

	var edge RoleHierarchyEdge
	if err := s.withVersionBump(ctx, "role inheritance add", func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
INSERT INTO rbac_role_hierarchy (role_id, inherits_from_role_id)
VALUES ($1, $2)
ON CONFLICT (role_id, inherits_from_role_id) DO UPDATE SET role_id = EXCLUDED.role_id
RETURNING id, role_id, inherits_from_role_id, created_at`,
			roleID, inheritsFromRoleID).Scan(&edge.ID, &edge.RoleID, &edge.InheritsFromRoleID, &edge.CreatedAt)
		if err != nil {
			return fmt.Errorf("insert role inheritance: %w", err)
		}
		return nil
	}); err != nil {
		return RoleHierarchyEdge{}, err
	}
	s.recordAudit(ctx, auditEntry{Action: "role.inheritance.add", TargetKind: "role", TargetID: roleID,
		After: jsonObject(map[string]any{"inherits_from_role_id": inheritsFromRoleID})})
	return edge, nil
}

// DeleteRoleInheritance removes an inheritance edge.
func (s *Store) DeleteRoleInheritance(ctx context.Context, roleID, inheritsFromRoleID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if err := s.withVersionBump(ctx, "role inheritance remove", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
DELETE FROM rbac_role_hierarchy WHERE role_id = $1 AND inherits_from_role_id = $2`,
			roleID, inheritsFromRoleID)
		if err != nil {
			return fmt.Errorf("delete role inheritance: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return rbac.ErrAssignmentNotFound
		}
		return nil
	}); err != nil {
		return err
	}
	s.recordAudit(ctx, auditEntry{Action: "role.inheritance.remove", TargetKind: "role", TargetID: roleID,
		Before: jsonObject(map[string]any{"inherits_from_role_id": inheritsFromRoleID})})
	return nil
}

// --- Role detail --------------------------------------------------------------

// RoleHierarchyRef is a compact role reference used by detail payloads.
type RoleHierarchyRef struct {
	RoleID      int64  `json:"role_id"`
	RoleName    string `json:"role_name"`
	DisplayName string `json:"display_name"`
	ScopeKind   string `json:"scope_kind"`
}

// RoleDetail extends a role definition with hierarchy + grant metadata —
// the shape the admin role editor renders.
type RoleDetail struct {
	rbac.RoleDefinition
	InheritsFrom           []RoleHierarchyRef `json:"inherits_from"`
	InheritedBy            []RoleHierarchyRef `json:"inherited_by"`
	DirectPermissionIDs    []int64            `json:"direct_permission_ids"`
	EffectivePermissionIDs []int64            `json:"effective_permission_ids"`
}

// GetRoleDetail returns one role with hierarchy + permission metadata.
func (s *Store) GetRoleDetail(ctx context.Context, roleID int64) (RoleDetail, error) {
	if s == nil {
		return RoleDetail{}, ErrNoCredential
	}
	var detail RoleDetail
	row := s.db.QueryRowContext(ctx, `
SELECT id, public_id, name, display_name, COALESCE(description, ''), scope_kind,
       is_system, organization_id, created_at, updated_at
FROM rbac_role_definitions WHERE id = $1`, roleID)
	if err := scanRoleDefinitionRow(row, &detail.RoleDefinition); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RoleDetail{}, rbac.ErrInvalidRole
		}
		return RoleDetail{}, fmt.Errorf("load role detail: %w", err)
	}

	var err error
	if detail.InheritsFrom, err = s.roleRefs(ctx, `
SELECT r.id, r.name, r.display_name, r.scope_kind
FROM rbac_role_hierarchy h JOIN rbac_role_definitions r ON r.id = h.inherits_from_role_id
WHERE h.role_id = $1 ORDER BY r.name`, roleID); err != nil {
		return RoleDetail{}, err
	}
	if detail.InheritedBy, err = s.roleRefs(ctx, `
SELECT r.id, r.name, r.display_name, r.scope_kind
FROM rbac_role_hierarchy h JOIN rbac_role_definitions r ON r.id = h.role_id
WHERE h.inherits_from_role_id = $1 ORDER BY r.name`, roleID); err != nil {
		return RoleDetail{}, err
	}
	if detail.DirectPermissionIDs, err = s.int64List(ctx, `
SELECT permission_id FROM rbac_role_grants WHERE role_id = $1 ORDER BY permission_id`, roleID); err != nil {
		return RoleDetail{}, err
	}
	if detail.EffectivePermissionIDs, err = s.int64List(ctx, fmt.Sprintf(`
WITH RECURSIVE %s
SELECT DISTINCT g.permission_id
FROM role_closure c
JOIN rbac_role_grants g ON g.role_id = c.role_id
WHERE c.root_id = $1
ORDER BY g.permission_id`, roleClosureCTE), roleID); err != nil {
		return RoleDetail{}, err
	}
	return detail, nil
}

// ListRoleDetails returns RoleDetail for every role matching the filters.
func (s *Store) ListRoleDetails(ctx context.Context, scopeKind string, organizationID int64) ([]RoleDetail, error) {
	roles, err := s.ListRoles(ctx, scopeKind, organizationID)
	if err != nil {
		return nil, err
	}
	out := make([]RoleDetail, 0, len(roles))
	for i := range roles {
		detail, err := s.GetRoleDetail(ctx, roles[i].ID)
		if err != nil {
			if errors.Is(err, rbac.ErrInvalidRole) {
				continue
			}
			return nil, err
		}
		out = append(out, detail)
	}
	return out, nil
}

// PermissionRoleRefs returns the roles granting a permission: directly, and
// via inheritance (with the direct-granting ancestor recorded).
type PermissionInheritedRef struct {
	RoleHierarchyRef
	Via []RoleHierarchyRef `json:"via"`
}

func (s *Store) PermissionRoles(ctx context.Context, permissionID int64) (direct []RoleHierarchyRef, inherited []PermissionInheritedRef, err error) {
	if s == nil {
		return nil, nil, ErrNoCredential
	}
	direct, err = s.roleRefs(ctx, `
SELECT r.id, r.name, r.display_name, r.scope_kind
FROM rbac_role_grants g JOIN rbac_role_definitions r ON r.id = g.role_id
WHERE g.permission_id = $1 ORDER BY r.scope_kind, r.name`, permissionID)
	if err != nil {
		return nil, nil, err
	}
	directIDs := map[int64]bool{}
	for _, ref := range direct {
		directIDs[ref.RoleID] = true
	}

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
WITH RECURSIVE %s
SELECT DISTINCT r.id, r.name, r.display_name, r.scope_kind,
       anc.id, anc.name, anc.display_name, anc.scope_kind
FROM role_closure c
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_role_definitions r ON r.id = c.root_id
JOIN rbac_role_definitions anc ON anc.id = c.role_id
WHERE g.permission_id = $1 AND c.root_id <> c.role_id
ORDER BY r.scope_kind, r.name`, roleClosureCTE), permissionID)
	if err != nil {
		return nil, nil, fmt.Errorf("list inherited permission roles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ref PermissionInheritedRef
		var via RoleHierarchyRef
		if err := rows.Scan(&ref.RoleID, &ref.RoleName, &ref.DisplayName, &ref.ScopeKind,
			&via.RoleID, &via.RoleName, &via.DisplayName, &via.ScopeKind); err != nil {
			return nil, nil, fmt.Errorf("scan inherited permission role: %w", err)
		}
		if directIDs[ref.RoleID] {
			continue
		}
		ref.Via = []RoleHierarchyRef{via}
		inherited = append(inherited, ref)
	}
	return direct, inherited, rows.Err()
}

// EffectivePermissionRow is one (assignment, permission) pair for the
// principal inspector, inherited permissions included.
type EffectivePermissionRow struct {
	AssignmentID       int64  `json:"assignment_id"`
	RoleID             int64  `json:"role_id"`
	RoleName           string `json:"role_name"`
	ScopeKind          string `json:"scope_kind"`
	ScopeID            *int64 `json:"scope_id,omitempty"`
	PermissionID       int64  `json:"permission_id"`
	PermissionPublicID string `json:"permission_public_id"`
	PermissionName     string `json:"permission_name"`
	Description        string `json:"description"`
	Resource           string `json:"resource"`
	Action             string `json:"action"`
}

// EffectivePermissionsForPrincipal expands a principal's live assignments
// into (assignment, permission) rows through the role closure. principalKind
// is "user" or "api_key".
func (s *Store) EffectivePermissionsForPrincipal(ctx context.Context, principalKind string, principalID int64) ([]EffectivePermissionRow, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	principalKind = strings.ToLower(strings.TrimSpace(principalKind))
	if principalKind == "" {
		principalKind = "user"
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
WITH RECURSIVE %s
SELECT DISTINCT a.id, a.role_id, r.name, a.scope_kind, a.scope_id,
       p.id, p.public_id, p.name, COALESCE(p.description, ''), p.resource, p.action
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
JOIN role_closure c ON c.root_id = a.role_id
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
WHERE a.principal_kind = $2 AND a.principal_id = $1
  AND (a.expires_at IS NULL OR a.expires_at > now())
ORDER BY a.id, p.name`, roleClosureCTE), strconv.FormatInt(principalID, 10), principalKind)
	if err != nil {
		return nil, fmt.Errorf("list effective permissions: %w", err)
	}
	defer rows.Close()
	out := []EffectivePermissionRow{}
	for rows.Next() {
		var row EffectivePermissionRow
		var scopeID sql.NullInt64
		if err := rows.Scan(&row.AssignmentID, &row.RoleID, &row.RoleName, &row.ScopeKind, &scopeID,
			&row.PermissionID, &row.PermissionPublicID, &row.PermissionName, &row.Description, &row.Resource, &row.Action); err != nil {
			return nil, fmt.Errorf("scan effective permission: %w", err)
		}
		if scopeID.Valid {
			v := scopeID.Int64
			row.ScopeID = &v
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// --- Ownership transfer --------------------------------------------------------

// TransferOwnership atomically promotes toUserID to Owner at the scope and
// demotes fromUserID to Admin. fromUserID must currently hold Owner there.
// Platform ownership is not transferable through this API (the
// SYSTEM_ADMIN_EMAIL seed is the canonical platform-owner path).
func (s *Store) TransferOwnership(ctx context.Context, scopeKind string, scopeID, fromUserID, toUserID, grantedBy int64) error {
	return s.TransferOwnershipInOrg(ctx, scopeKind, scopeID, 0, fromUserID, toUserID, grantedBy)
}

// TransferOwnershipInOrg is TransferOwnership with the scope's organization
// as core knows it (orgID; 0 when the caller does not say). At org scope the
// organization is the scope itself. At team scope core's id is authoritative
// (auth has no team table); without it the incumbent owner grant's
// organization_id is used, and a team whose organization cannot be resolved
// is refused (rbac.ErrInvalidScopeID): the transfer must lock the recipient's
// membership there, and a grant without the id would escape the disable owner
// floor and the disabled-membership RBAC filter.
func (s *Store) TransferOwnershipInOrg(ctx context.Context, scopeKind string, scopeID, orgID, fromUserID, toUserID, grantedBy int64) error {
	if s == nil {
		return ErrNoCredential
	}
	scopeKind = strings.ToLower(strings.TrimSpace(scopeKind))
	if scopeKind == "platform" || !rbac.IsValidScopeKind(scopeKind) || scopeID <= 0 {
		return rbac.ErrInvalidScopeKind
	}
	if fromUserID <= 0 || toUserID <= 0 || fromUserID == toUserID {
		return rbac.ErrInvalidPrincipalKind
	}
	fromPrincipal := strconv.FormatInt(fromUserID, 10)
	toPrincipal := strconv.FormatInt(toUserID, 10)

	ownerRoleID, err := s.systemRoleID(ctx, scopeKind, "owner")
	if err != nil {
		return err
	}
	adminRoleID, err := s.systemRoleID(ctx, scopeKind, "admin")
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin ownership transfer: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	if err := setMemberSyncLockTimeout(ctx, tx); err != nil {
		return err
	}
	// The owning organization. Read before any lock (it only selects which
	// membership rows to lock); org scope is the org itself.
	if scopeKind == "org" {
		orgID = scopeID
	} else if orgID <= 0 {
		var fromGrantOrg sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
SELECT organization_id FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1
  AND scope_kind = $2 AND scope_id = $3 AND role_id = $4
  AND organization_id IS NOT NULL
LIMIT 1`, fromPrincipal, scopeKind, scopeID, ownerRoleID).Scan(&fromGrantOrg); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("resolve transfer organization: %w", err)
		}
		if !fromGrantOrg.Valid {
			return rbac.ErrInvalidScopeID
		}
		orgID = fromGrantOrg.Int64
	}

	// Lock both membership rows in the owning organization FIRST, in user-id
	// order (lockMembershipsTx — the order SyncMembershipState and
	// SyncOrgMemberRemoval take a membership row before any owner row), at
	// org AND team scope. A concurrent disable of the recipient either commits
	// before this read (and the transfer is refused) or waits for the
	// transfer to commit (and then its owner floor counts the new owner). A
	// disabled membership is no membership: it can neither receive ownership
	// nor be written back to 'active' below.
	locked, err := lockMembershipsTx(ctx, tx, orgID, fromUserID, toUserID)
	if err != nil {
		return err
	}
	if locked[toUserID] {
		return ErrTransferToDisabledMember
	}

	// The incumbent's owner grant. Both replacement grants carry orgID, the
	// organization the disable owner floor and notUnderDisabledMembership
	// read.
	var fromIsOwner bool
	if err := tx.QueryRowContext(ctx, `
SELECT true FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1
  AND scope_kind = $2 AND scope_id = $3 AND role_id = $4
  AND (expires_at IS NULL OR expires_at > now())
LIMIT 1`, fromPrincipal, scopeKind, scopeID, ownerRoleID).Scan(&fromIsOwner); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check current owner: %w", err)
	}
	if !fromIsOwner {
		return rbac.ErrAssignmentNotFound
	}
	// organization_id references auth's organization mirror: an org core has
	// not mirrored yet is written as NULL rather than failing the transfer.
	var grantOrgRef any = orgID
	var mirrored bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1)`, orgID).Scan(&mirrored); err != nil {
		return fmt.Errorf("resolve transfer organization: %w", err)
	}
	if !mirrored {
		grantOrgRef = nil
	}

	var grantedByRef any
	if grantedBy > 0 {
		grantedByRef = grantedBy
	}
	steps := []struct {
		principal string
		roleID    int64
	}{
		{toPrincipal, ownerRoleID},   // promote first: the floor never dips
		{fromPrincipal, adminRoleID}, // demote second
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = $2 AND scope_id = $3`,
			step.principal, scopeKind, scopeID); err != nil {
			return fmt.Errorf("clear assignments for transfer: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, scope_id, granted_by_user_id, organization_id)
VALUES ($1, 'user', $2, $3, $4, $5, $6, $7)`,
			newRBACPublicID("rba"), step.principal, step.roleID, scopeKind, scopeID, grantedByRef, grantOrgRef); err != nil {
			return fmt.Errorf("insert transfer assignment: %w", err)
		}
	}
	// Move the membership rows with the grants, in the SAME transaction —
	// but ONLY at org scope.
	//
	// A grant without a membership is not a usable ownership: membership is
	// what PUT /v1/me/active-organization checks (IsOrgMember), so a new owner
	// who has an owner assignment but no membership row can never switch into
	// the organization they own — and impersonate-owner, which resolves its
	// target from that ownership, lands the operator in whatever org the owner
	// was already in. Observed against a live stack: transferring org 5 to a
	// non-member moved the RBAC rows correctly, then the new owner's switch
	// into org 5 answered 403 and they kept administering org 1.
	//
	// Core deliberately mirrors nothing on this path (its async outbox lands
	// after the transfer and overwrites it), so this transaction is the only
	// place both halves can move together.
	//
	// The scope guard is not a nicety. `memberships.organization_id` is bound
	// from scopeID, which is only an organization id when scopeKind is "org".
	// At team scope scopeID is the TEAM id, so this block used to write a
	// membership row for whatever organization happened to share that number:
	// transferring team 2 granted its new owner OWNER membership of
	// organization 2 — an unrelated org — and where no such org existed it
	// failed the foreign key and 500ed the whole transfer instead. Teams have
	// no membership mirror in auth (their roster lives in core, their grants
	// in rbac_assignments), so there is nothing to move here for them.
	if scopeKind != "org" {
		return s.finishOwnershipTransfer(ctx, tx, scopeKind, scopeID, fromUserID, toUserID, grantedBy)
	}
	for _, step := range steps {
		roleName := "owner"
		if step.roleID == adminRoleID {
			roleName = "admin"
		}
		userID, convErr := strconv.ParseInt(step.principal, 10, 64)
		if convErr != nil {
			return fmt.Errorf("parse transfer principal: %w", convErr)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO memberships (organization_id, user_id, role_name, status, created_at, updated_at)
VALUES ($1, $2, $3, 'active', now(), now())
ON CONFLICT (organization_id, user_id) DO UPDATE SET
  role_name = EXCLUDED.role_name,
  status = CASE WHEN memberships.disabled_at IS NULL THEN 'active' ELSE memberships.status END,
  deleted_at = NULL,
  updated_at = now()`, scopeID, userID, roleName); err != nil {
			return fmt.Errorf("sync membership for transfer: %w", err)
		}
	}
	return s.finishOwnershipTransfer(ctx, tx, scopeKind, scopeID, fromUserID, toUserID, grantedBy)
}

// finishOwnershipTransfer bumps the snapshot version, commits, and audits.
// Shared by the org path (which syncs memberships first) and every other
// scope (which has no membership mirror to sync).
//
// The caller's deferred rollback stays armed. On failure it rolls the whole
// transfer back; after a successful Commit it is a no-op (Rollback on a
// committed transaction returns ErrTxDone, which the caller discards).
func (s *Store) finishOwnershipTransfer(ctx context.Context, tx *sql.Tx, scopeKind string, scopeID, fromUserID, toUserID, grantedBy int64) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit ownership transfer: %w", err)
	}
	actor := grantedBy
	s.recordAudit(ctx, auditEntry{Action: "ownership.transfer", TargetKind: scopeKind, TargetID: scopeID,
		ActorID: &actor,
		After:   jsonObject(map[string]any{"from_user_id": fromUserID, "to_user_id": toUserID})})
	return nil
}

// ReplaceRoleGrants replaces a custom role's direct permission grants with
// exactly permissionIDs. System roles are immutable — their grants are the
// seeded catalog. Unknown permission ids fail the whole write.
func (s *Store) ReplaceRoleGrants(ctx context.Context, roleID int64, permissionIDs []int64) error {
	if s == nil {
		return ErrNoCredential
	}
	var isSystem bool
	if err := s.db.QueryRowContext(ctx, `
SELECT is_system FROM rbac_role_definitions WHERE id = $1`, roleID).Scan(&isSystem); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return rbac.ErrInvalidRole
		}
		return fmt.Errorf("load role for grant replace: %w", err)
	}
	if isSystem {
		return rbac.ErrSystemRoleImmutable
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin grant replace: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	// Whether the deployment had ANY usable platform admin before this write.
	// Without it a pre-bootstrap deployment (zero platform admins by
	// definition) could not edit any role's grants at all, because "none
	// remain" is true there for reasons unrelated to the write.
	hadPlatformAdmins := false
	if n, err := countUsablePlatformAdminsExcludingRole(ctx, tx, 0); err != nil {
		return err
	} else {
		hadPlatformAdmins = n > 0
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_role_grants WHERE role_id = $1`, roleID); err != nil {
		return fmt.Errorf("clear role grants: %w", err)
	}
	for _, permissionID := range permissionIDs {
		res, err := tx.ExecContext(ctx, `
INSERT INTO rbac_role_grants (role_id, permission_id)
SELECT $1, id FROM rbac_permission_catalog WHERE id = $2
ON CONFLICT DO NOTHING`, roleID, permissionID)
		if err != nil {
			return fmt.Errorf("insert role grant: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: permission %d not in catalog", rbac.ErrInvalidRole, permissionID)
		}
	}
	// Q16 from the other direction.
	//
	// Assign refuses to give an EXPIRY to a role that holds a recovery floor.
	// That closes the order "make it a floor role, then assign it expiring",
	// and leaves the reverse open: assign a harmless custom role with an
	// expiry, then grant it admin.workspace.manage here. The role becomes a
	// floor holder with a live assignment that will silently lapse — exactly
	// the state Assign exists to prevent, reached by reordering two legal
	// writes.
	//
	// Evaluated AFTER the new grants are inserted and inside the same
	// transaction, so it sees the grant set this call is actually creating,
	// and refusing rolls the whole replace back.
	//
	// Matched the way the floor matches, not by role name — same predicate as
	// Assign's guard, with the platform-scope arm applied to the ASSIGNMENT's
	// scope.
	var wouldLapse bool
	if err := tx.QueryRowContext(ctx, `
SELECT EXISTS (
  SELECT 1
  FROM rbac_assignments a
  JOIN rbac_role_definitions r ON r.id = a.role_id
  WHERE a.role_id = $1
    AND a.expires_at IS NOT NULL
    AND a.expires_at > now()
    AND ((r.name = 'owner' AND r.is_system)
         OR (a.scope_kind = 'platform' AND EXISTS (
               SELECT 1
               FROM rbac_role_grants g
               JOIN rbac_permission_catalog p ON p.id = g.permission_id
               WHERE g.role_id = $1
                 AND p.name IN ('admin.users.manage','admin.workspace.manage','org.admin'))))
)`, roleID).Scan(&wouldLapse); err != nil {
		return fmt.Errorf("check expiring assignments for grant replace: %w", err)
	}
	if wouldLapse {
		return rbac.ErrRecoveryRoleCannotExpire
	}

	// The platform floor, from the grant side.
	//
	// DeleteRole checks this because deleting a role cascades its assignments.
	// Replacing its GRANTS is the same thing by a quieter route: the
	// assignments survive, and simply stop conferring administration. Revoke
	// the system Owner, then replace the last floor-holding custom role's
	// grants with an empty list, and the deployment has no usable platform
	// admin — every step allowed, and no row deleted anywhere.
	//
	// Evaluated AFTER the new grants are in, so it sees the role as this call
	// leaves it: a replace that KEEPS a floor permission is fine, and one that
	// drops the last of them is refused. Excluding roleID from the count would
	// be wrong here for exactly that reason — pass 0 and let the fresh grants
	// speak.
	//
	// Locked, like DeleteRole's, so two concurrent strips cannot each read the
	// other as remaining.
	remainingAdmins, err := countUsablePlatformAdminsExcludingRole(ctx, tx, 0)
	if err != nil {
		return err
	}
	if remainingAdmins == 0 && hadPlatformAdmins {
		return rbac.ErrLastPlatformAdminFloor
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit grant replace: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "role.grants.replace", TargetKind: "role", TargetID: roleID,
		After: jsonObject(map[string]any{"permission_ids": permissionIDs})})
	return nil
}

// ReassignPrincipalGrants moves every live assignment from one user
// principal to another — the grant-carrying half of an admin "merge users"
// operation. Collisions (the target already holds the same role at the same
// scope) are dropped rather than duplicated. Returns rows moved.
func (s *Store) ReassignPrincipalGrants(ctx context.Context, fromUserID, toUserID int64) (int64, error) {
	if s == nil {
		return 0, ErrNoCredential
	}
	if fromUserID <= 0 || toUserID <= 0 || fromUserID == toUserID {
		return 0, rbac.ErrInvalidPrincipalKind
	}
	from := strconv.FormatInt(fromUserID, 10)
	to := strconv.FormatInt(toUserID, 10)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin grant reassign: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments src
WHERE src.principal_kind = 'user' AND src.principal_id = $1
  AND EXISTS (
    SELECT 1 FROM rbac_assignments dst
    WHERE dst.principal_kind = 'user' AND dst.principal_id = $2
      AND dst.role_id = src.role_id
      AND dst.scope_kind = src.scope_kind
      AND dst.scope_id IS NOT DISTINCT FROM src.scope_id
  )`, from, to); err != nil {
		return 0, fmt.Errorf("drop colliding grants: %w", err)
	}
	res, err := tx.ExecContext(ctx, `
UPDATE rbac_assignments SET principal_id = $2
WHERE principal_kind = 'user' AND principal_id = $1`, from, to)
	if err != nil {
		return 0, fmt.Errorf("reassign grants: %w", err)
	}
	moved, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return 0, fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit grant reassign: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "principal.grants.reassign", TargetKind: "user", TargetID: fromUserID,
		After: jsonObject(map[string]any{"to_user_id": toUserID, "moved": moved})})
	return moved, nil
}

// --- Audit log ------------------------------------------------------------------

type auditEntry struct {
	ActorID    *int64
	Action     string
	TargetKind string
	TargetID   int64
	Before     json.RawMessage
	After      json.RawMessage
	Reason     string
}

// recordAudit appends one audit row. Best-effort by design: the mutation it
// describes has already committed, and a missing audit row must not fail the
// caller — but the gap is logged so operators can see audit coverage erode
// instead of discovering it during an investigation.
func (s *Store) recordAudit(ctx context.Context, entry auditEntry) {
	if err := insertAudit(ctx, s.db, entry); err != nil {
		log.Warn().Err(err).Str("action", entry.Action).Str("target_kind", entry.TargetKind).
			Int64("target_id", entry.TargetID).Msg("rbac audit row write failed — mutation committed without audit")
	}
}

// auditExecer is a pool or a transaction.
type auditExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// insertAudit writes one audit row through exec: the pool for recordAudit's
// best-effort trail, or the mutation's own transaction (AssignTx), where the
// row commits or rolls back with the change it describes.
func insertAudit(ctx context.Context, exec auditExecer, entry auditEntry) error {
	actorKind := "system"
	if entry.ActorID != nil && *entry.ActorID > 0 {
		actorKind = "user"
	} else {
		entry.ActorID = nil
	}
	_, err := exec.ExecContext(ctx, `
INSERT INTO rbac_audit_log (actor_kind, actor_id, action, target_kind, target_id, before, after, reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''))`,
		actorKind, entry.ActorID, entry.Action, entry.TargetKind, entry.TargetID,
		nullableJSON(entry.Before), nullableJSON(entry.After), strings.TrimSpace(entry.Reason))
	return err
}

// AuditLogQuery filters the audit list.
type AuditLogQuery struct {
	ActorKind  string
	ActorID    *int64
	Action     string
	TargetKind string
	TargetID   *int64
	From       *time.Time
	To         *time.Time
	Page       int
	PageSize   int
}

// AuditLogEntry is one append-only audit row.
type AuditLogEntry struct {
	ID         int64           `json:"id"`
	OccurredAt time.Time       `json:"occurred_at"`
	ActorKind  string          `json:"actor_kind"`
	ActorID    *int64          `json:"actor_id,omitempty"`
	Action     string          `json:"action"`
	TargetKind string          `json:"target_kind"`
	TargetID   int64           `json:"target_id"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	Reason     *string         `json:"reason,omitempty"`
}

// AuditLogPage is one page of audit rows plus pagination metadata.
type AuditLogPage struct {
	Rows     []AuditLogEntry `json:"rows"`
	Page     int             `json:"page"`
	PageSize int             `json:"page_size"`
	Total    int64           `json:"total"`
}

// ListAuditLog returns a filtered page of audit rows, newest first.
func (s *Store) ListAuditLog(ctx context.Context, query AuditLogQuery) (AuditLogPage, error) {
	page := AuditLogPage{Rows: []AuditLogEntry{}, Page: query.Page, PageSize: query.PageSize}
	if s == nil {
		return page, ErrNoCredential
	}
	if page.Page <= 0 {
		page.Page = 1
	}
	if page.PageSize <= 0 {
		page.PageSize = 50
	}
	if page.PageSize > 200 {
		page.PageSize = 200
	}

	where := strings.Builder{}
	where.WriteString(" WHERE 1=1")
	args := []any{}
	add := func(clause string, value any) {
		args = append(args, value)
		fmt.Fprintf(&where, clause, len(args))
	}
	if v := strings.TrimSpace(query.ActorKind); v != "" {
		add(" AND actor_kind = $%d", v)
	}
	if query.ActorID != nil {
		add(" AND actor_id = $%d", *query.ActorID)
	}
	if v := strings.TrimSpace(query.Action); v != "" {
		add(" AND action = $%d", v)
	}
	if v := strings.TrimSpace(query.TargetKind); v != "" {
		add(" AND target_kind = $%d", v)
	}
	if query.TargetID != nil {
		add(" AND target_id = $%d", *query.TargetID)
	}
	if query.From != nil {
		add(" AND occurred_at >= $%d", *query.From)
	}
	if query.To != nil {
		add(" AND occurred_at <= $%d", *query.To)
	}

	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM rbac_audit_log"+where.String(), args...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("count audit log: %w", err)
	}
	args = append(args, page.PageSize, (page.Page-1)*page.PageSize)
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
SELECT id, occurred_at, actor_kind, actor_id, action, target_kind, target_id, before, after, reason
FROM rbac_audit_log%s
ORDER BY occurred_at DESC, id DESC
LIMIT $%d OFFSET $%d`, where.String(), len(args)-1, len(args)), args...)
	if err != nil {
		return page, fmt.Errorf("list audit log: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var entry AuditLogEntry
		var actorID sql.NullInt64
		var before, after []byte
		var reason sql.NullString
		if err := rows.Scan(&entry.ID, &entry.OccurredAt, &entry.ActorKind, &actorID, &entry.Action,
			&entry.TargetKind, &entry.TargetID, &before, &after, &reason); err != nil {
			return page, fmt.Errorf("scan audit row: %w", err)
		}
		if actorID.Valid {
			v := actorID.Int64
			entry.ActorID = &v
		}
		entry.Before = json.RawMessage(before)
		entry.After = json.RawMessage(after)
		if reason.Valid {
			entry.Reason = &reason.String
		}
		page.Rows = append(page.Rows, entry)
	}
	return page, rows.Err()
}

// --- small helpers ---------------------------------------------------------------

func (s *Store) roleRefs(ctx context.Context, query string, args ...any) ([]RoleHierarchyRef, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list role refs: %w", err)
	}
	defer rows.Close()
	out := []RoleHierarchyRef{}
	for rows.Next() {
		var ref RoleHierarchyRef
		if err := rows.Scan(&ref.RoleID, &ref.RoleName, &ref.DisplayName, &ref.ScopeKind); err != nil {
			return nil, fmt.Errorf("scan role ref: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func (s *Store) int64List(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list ids: %w", err)
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func jsonObject(value map[string]any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return raw
}

func nullableJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}
