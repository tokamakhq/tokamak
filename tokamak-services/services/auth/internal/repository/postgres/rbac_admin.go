package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"tokamak/contract/utils/idgen"

	"tokamak/auth/internal/domain/rbac"
)

// rbacIDFallbackSeq disambiguates fallback public_ids minted in the same
// nanosecond.
var rbacIDFallbackSeq atomic.Uint64

// newRBACPublicID generates a stable prefixed public_id for RBAC rows. The
// underlying idgen.GenerateSecureID may fail only when crypto/rand is broken;
// the fallback is then a clearly-marked timestamp+counter id — unique (a
// constant placeholder would trip the public_id unique index on its second
// use) though not cryptographically random. public_ids are identifiers, not
// secrets; every route that accepts one sits behind a credential check.
func newRBACPublicID(prefix string) string {
	id, err := idgen.GenerateSecureID(prefix, 16)
	if err != nil {
		return fmt.Sprintf("%s_fb_%d_%d", prefix, time.Now().UnixNano(), rbacIDFallbackSeq.Add(1))
	}
	return id
}

// ListRoles returns role definitions, optionally filtered by scope kind and
// organization. Pass scopeKind == "" to list every scope, organizationID == 0
// to list every org. System roles are always included.
func (s *Store) ListRoles(ctx context.Context, scopeKind string, organizationID int64) ([]rbac.RoleDefinition, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	q := strings.Builder{}
	q.WriteString(`
SELECT id, public_id, name, display_name, COALESCE(description, ''), scope_kind,
       is_system, organization_id, created_at, updated_at
FROM rbac_role_definitions
WHERE 1=1`)
	args := []any{}
	idx := 1
	if scopeKind != "" {
		fmt.Fprintf(&q, " AND scope_kind = $%d", idx)
		args = append(args, scopeKind)
		idx++
	}
	if organizationID != 0 {
		fmt.Fprintf(&q, " AND (organization_id = $%d OR organization_id IS NULL)", idx)
		args = append(args, organizationID)
	}
	q.WriteString(" ORDER BY is_system DESC, scope_kind, name")
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list auth rbac roles: %w", err)
	}
	defer rows.Close()
	var out []rbac.RoleDefinition
	for rows.Next() {
		role, err := scanRoleDefinition(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth rbac roles: %w", err)
	}
	return out, nil
}

// CreateRole is frozen. Phase 2 of docs/plans/tenancy-and-access-control.md
// fixes the role set to a closed enum, so custom roles are no longer accepted.
//
// The engine that composed them — catalog, role definitions, role grants and
// the admin UI's permission matrix — exists so operators can build roles. In
// production, across five organizations and 112 active memberships, none ever
// was: the audit log holds zero role.create rows. Freezing creation is what
// makes "fixed role set" a property of the system rather than a convention,
// and it must land with the write-surface retirement so the UI stops offering
// an action the API refuses.
//
// The signature is kept so the handler and its route are unchanged; callers
// get a 409 with a message that says why.
func (s *Store) CreateRole(ctx context.Context, in rbac.CreateRoleInput) (rbac.RoleDefinition, error) {
	if s == nil {
		return rbac.RoleDefinition{}, ErrNoCredential
	}
	return rbac.RoleDefinition{}, rbac.ErrRoleModelFrozen
}

// UpdateRole patches display_name and description on a non-system role.
func (s *Store) UpdateRole(ctx context.Context, roleID int64, in rbac.UpdateRoleInput) (rbac.RoleDefinition, error) {
	if s == nil {
		return rbac.RoleDefinition{}, ErrNoCredential
	}
	var role rbac.RoleDefinition
	if err := s.withVersionBump(ctx, "auth rbac role update", func(tx *sql.Tx) error {
		var isSystem bool
		err := tx.QueryRowContext(ctx, `
SELECT is_system FROM rbac_role_definitions WHERE id = $1`, roleID).Scan(&isSystem)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return rbac.ErrInvalidRole
			}
			return fmt.Errorf("load auth rbac role: %w", err)
		}
		if isSystem {
			return rbac.ErrSystemRoleImmutable
		}
		row := tx.QueryRowContext(ctx, `
UPDATE rbac_role_definitions
SET display_name = COALESCE(NULLIF($2, ''), display_name),
    description = COALESCE(NULLIF($3, ''), description),
    updated_at = now()
WHERE id = $1
RETURNING id, public_id, name, display_name, COALESCE(description, ''), scope_kind,
          is_system, organization_id, created_at, updated_at`, roleID, in.DisplayName, in.Description,
		)
		if err := scanRoleDefinitionRow(row, &role); err != nil {
			return fmt.Errorf("update auth rbac role: %w", err)
		}
		return nil
	}); err != nil {
		return rbac.RoleDefinition{}, err
	}
	return role, nil
}

// DeleteRole removes a non-system role. The DB cascade clears
// rbac_role_grants and rbac_assignments that referenced it.
func (s *Store) DeleteRole(ctx context.Context, roleID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	if err := s.withVersionBump(ctx, "auth rbac role delete", func(tx *sql.Tx) error {
		var isSystem bool
		err := tx.QueryRowContext(ctx, `
SELECT is_system FROM rbac_role_definitions WHERE id = $1`, roleID).Scan(&isSystem)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return rbac.ErrInvalidRole
			}
			return fmt.Errorf("load auth rbac role: %w", err)
		}
		if isSystem {
			return rbac.ErrSystemRoleImmutable
		}
		// Deleting a role cascades its assignments, so this is a third way to
		// empty the platform floor — one that never touches Revoke and so never
		// met its check. See countUsablePlatformAdminsExcludingRole for the
		// sequence: a custom platform role can be used to revoke the system
		// Owner and then deleted, leaving nobody.
		//
		// Refuses only when this role ACTUALLY holds the floor. Comparing the
		// count excluding it against the total matters: a deployment that has
		// no platform admins yet (pre-bootstrap) would otherwise be unable to
		// delete any role at all, since "remaining == 0" is true there for
		// reasons that have nothing to do with the role.
		total, err := countUsablePlatformAdminsExcludingRole(ctx, tx, 0)
		if err != nil {
			return err
		}
		remaining, err := countUsablePlatformAdminsExcludingRole(ctx, tx, roleID)
		if err != nil {
			return err
		}
		if total > 0 && remaining == 0 {
			return rbac.ErrLastPlatformAdminFloor
		}
		if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_role_definitions WHERE id = $1`, roleID); err != nil {
			return fmt.Errorf("delete auth rbac role: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	s.recordAudit(ctx, auditEntry{Action: "role.delete", TargetKind: "role", TargetID: roleID})
	return nil
}

// Assign upserts an assignment. If the principal already has the same role at
// the same scope, the existing row is returned with expires_at refreshed.
func (s *Store) Assign(ctx context.Context, in rbac.AssignInput) (rbac.Assignment, error) {
	if s == nil {
		return rbac.Assignment{}, ErrNoCredential
	}
	var assignment rbac.Assignment
	if err := s.withVersionBump(ctx, "auth rbac assign", func(tx *sql.Tx) error {
		var err error
		assignment, err = assignInTx(ctx, tx, in)
		return err
	}); err != nil {
		return rbac.Assignment{}, err
	}
	s.recordAudit(ctx, assignmentAuditEntry(in, assignment))
	return assignment, nil
}

// AssignTx is Assign inside the caller's transaction: the same checks and
// upsert, the same rbac_meta version bump and the same audit row, all
// committed (or rolled back) with the caller's other writes. Unlike Assign,
// whose audit row is best-effort after its own commit, a failed audit write
// here fails the transaction.
func (s *Store) AssignTx(ctx context.Context, tx *sql.Tx, in rbac.AssignInput) (rbac.Assignment, error) {
	if s == nil {
		return rbac.Assignment{}, ErrNoCredential
	}
	assignment, err := assignInTx(ctx, tx, in)
	if err != nil {
		return rbac.Assignment{}, err
	}
	if err := bumpRBACVersion(ctx, tx); err != nil {
		return rbac.Assignment{}, err
	}
	if err := insertAudit(ctx, tx, assignmentAuditEntry(in, assignment)); err != nil {
		return rbac.Assignment{}, fmt.Errorf("record assignment audit: %w", err)
	}
	return assignment, nil
}

func assignmentAuditEntry(in rbac.AssignInput, assignment rbac.Assignment) auditEntry {
	return auditEntry{Action: "assignment.create", TargetKind: "assignment", TargetID: assignment.ID,
		ActorID: in.GrantedByUserID,
		After: jsonObject(map[string]any{
			"principal_kind": string(in.PrincipalKind), "principal_id": in.PrincipalID,
			"role_id": in.RoleID, "scope_kind": in.ScopeKind,
		})}
}

// assignInTx validates and upserts one assignment in tx. It is the single
// implementation behind Assign and AssignTx; the callers add the version
// bump and the audit row.
func assignInTx(ctx context.Context, tx *sql.Tx, in rbac.AssignInput) (rbac.Assignment, error) {
	publicID := newRBACPublicID("rba")

	// Confirm role exists and matches scope kind.
	var roleScope, roleName string
	err := tx.QueryRowContext(ctx, `
SELECT scope_kind, name FROM rbac_role_definitions WHERE id = $1`, in.RoleID).Scan(&roleScope, &roleName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return rbac.Assignment{}, rbac.ErrInvalidRole
		}
		return rbac.Assignment{}, fmt.Errorf("load auth rbac role for assign: %w", err)
	}
	if roleScope != in.ScopeKind {
		return rbac.Assignment{}, fmt.Errorf("%w: role scope %s does not match assignment scope %s",
			rbac.ErrInvalidScopeKind, roleScope, in.ScopeKind)
	}
	// Owner is not directly assignable at org or team scope.
	//
	// core.Role.IsAssignable already excludes Owner from the member API,
	// because "a plain member upsert that could mint a second owner would put
	// the two out of step and give the owner floor (R8) two answers"
	// (core/internal/domain/team/team.go). Raw assignment was the door that
	// argument missed: core authorizes an assignment write on authority over
	// the target org alone (handlers/rbac/authority.go), and auth checked only
	// that the role's scope kind matched — so an Org Admin could grant Org
	// Owner directly, bypassing the transfer path and core's singular
	// owner_id column.
	//
	// Ownership moves through transfer/recovery, which promotes and demotes in
	// one transaction so core and auth stay in step.
	if roleName == "owner" && (in.ScopeKind == "org" || in.ScopeKind == "team") {
		return rbac.Assignment{}, rbac.ErrOwnerNotAssignable
	}

	// Q16: a recovery principal may not be given an expiry.
	//
	// Assignments carry expires_at, and permission resolution simply stops
	// reading the row once it passes — there is no revoke transaction for the
	// owner floor or the platform-admin floor to intercept. An expiring sole
	// Owner therefore becomes ineffective silently, and the scope is then
	// stuck: transfer rejects an expired incumbent, and the orphan-claim path
	// does not apply because owner_id is still set.
	//
	// Refusing where the expiry would be SET is the only place this can be
	// caught. Existing rows were cleared by the schema.
	if in.ExpiresAt != nil {
		// Matched the way the FLOOR matches, not by role name.
		//
		// The platform floor is grant-based: it counts any assignment whose
		// role grants admin.users.manage, admin.workspace.manage or org.admin
		// at platform scope. ReplaceRoleGrants lets a role take those
		// permissions, so a platform-scope role that is not literally named
		// "admin" can still hold the floor — and a name comparison would let
		// it be assigned with an expiry and silently lapse out of the floor,
		// which is the exact failure mode this guard exists to prevent.
		//
		// The owner arm matches the floor exactly: r.name = 'owner' AND
		// r.is_system (lockScopeOwners). A custom role a tenant happens to
		// name "owner" is not a recovery role and must stay expirable.
		var isRecoveryRole bool
		if err := tx.QueryRowContext(ctx, `
SELECT (r.name = 'owner' AND r.is_system)
    OR ($2 = 'platform' AND EXISTS (
          SELECT 1
          FROM rbac_role_grants g
          JOIN rbac_permission_catalog p ON p.id = g.permission_id
          WHERE g.role_id = r.id
            AND p.name IN ('admin.users.manage','admin.workspace.manage','org.admin')))
FROM rbac_role_definitions r WHERE r.id = $1`,
			in.RoleID, in.ScopeKind).Scan(&isRecoveryRole); err != nil {
			return rbac.Assignment{}, fmt.Errorf("load role for expiry guard: %w", err)
		}
		if isRecoveryRole {
			return rbac.Assignment{}, rbac.ErrRecoveryRoleCannotExpire
		}
	}

	// The uniqueness rule is a pair of partial indexes, so the upsert's
	// conflict target depends on the scope: platform assignments dedupe on
	// (principal, role), scoped assignments on (principal, role, scope).
	// Selecting the arm upfront keeps the statement conflict-proof inside
	// the version-bump transaction (a raised unique violation would abort
	// it; the old two-attempt fallback relied on autocommit).
	upsert := `
INSERT INTO rbac_assignments (
  public_id, principal_kind, principal_id, role_id, scope_kind, scope_id,
  organization_id, granted_by_user_id, expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (principal_kind, principal_id, role_id) WHERE scope_kind = 'platform'
DO UPDATE SET expires_at = EXCLUDED.expires_at, granted_by_user_id = EXCLUDED.granted_by_user_id
RETURNING id, public_id, principal_kind, principal_id, role_id, scope_kind, scope_id,
          organization_id, granted_by_user_id, granted_at, expires_at`
	if in.ScopeKind != "platform" {
		upsert = `
INSERT INTO rbac_assignments (
  public_id, principal_kind, principal_id, role_id, scope_kind, scope_id,
  organization_id, granted_by_user_id, expires_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (principal_kind, principal_id, role_id, scope_kind, scope_id) WHERE scope_kind <> 'platform'
DO UPDATE SET expires_at = EXCLUDED.expires_at, granted_by_user_id = EXCLUDED.granted_by_user_id
RETURNING id, public_id, principal_kind, principal_id, role_id, scope_kind, scope_id,
          organization_id, granted_by_user_id, granted_at, expires_at`
	}
	var assignment rbac.Assignment
	row := tx.QueryRowContext(ctx, upsert,
		publicID, string(in.PrincipalKind), in.PrincipalID, in.RoleID, in.ScopeKind, in.ScopeID,
		in.OrganizationID, in.GrantedByUserID, in.ExpiresAt,
	)
	if err := scanAssignmentRow(row, &assignment); err != nil {
		return rbac.Assignment{}, fmt.Errorf("upsert auth rbac assignment: %w", err)
	}
	return assignment, nil
}

// Revoke deletes an assignment by public_id. Returns ErrAssignmentNotFound
// when no row matched. Refuses to revoke the last platform admin to keep
// administrative reachability.
func (s *Store) Revoke(ctx context.Context, assignmentPublicID string) error {
	if s == nil {
		return ErrNoCredential
	}
	publicID := strings.TrimSpace(assignmentPublicID)
	if publicID == "" {
		return rbac.ErrAssignmentNotFound
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin auth rbac revoke: %w", err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	var (
		assignmentID  int64
		principalKind string
		principalID   string
		scopeKind     string
		scopeID       sql.NullInt64
		roleID        int64
		roleName      string
	)
	err = tx.QueryRowContext(ctx, `
SELECT a.id, a.principal_kind, a.principal_id, a.scope_kind, a.scope_id, a.role_id, r.name
FROM rbac_assignments a
JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.public_id = $1`, publicID).
		Scan(&assignmentID, &principalKind, &principalID, &scopeKind, &scopeID, &roleID, &roleName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return rbac.ErrAssignmentNotFound
		}
		return fmt.Errorf("load auth rbac assignment: %w", err)
	}

	// Owner-floor enforcement: if this is the last platform-admin assignment
	// (owner or any role granting org.admin / admin.users.manage on platform
	// scope), refuse the delete so admin recovery stays possible. The read
	// locks the qualifying assignment rows (FOR UPDATE OF a) so two
	// concurrent revokes of the last two platform admins serialize instead
	// of each counting the other as remaining and both proceeding.
	//
	// A REMAINING ADMIN MUST BE ONE SOMEBODY CAN ACTUALLY LOG IN AS.
	//
	// The count used to be over assignment rows alone, which let the floor be
	// satisfied by a principal that cannot authenticate: a 'service' principal,
	// a user id that no longer resolves, or a user whose account is deleted or
	// suspended. Assign platform admin to user/999999999, revoke the last human
	// owner, and the floor reports one admin remaining while nobody on earth
	// can administer the deployment — the exact unrecoverable state this check
	// exists to prevent, reached THROUGH the check.
	//
	// So: user principals only, joined to a live account, matching the
	// deleted_at/disabled_at predicate the identity lookups use.
	//
	// Joined on u.id::text = a.principal_id rather than casting principal_id to
	// bigint. principal_id is TEXT and holds non-numeric values for service
	// principals; casting it would error on those rows, and SQL does not
	// promise the principal_kind filter is evaluated first.
	if scopeKind == "platform" {
		others := map[int64]struct{}{}
		if err := func() error {
			rows, err := tx.QueryContext(ctx, `
SELECT a.id
FROM rbac_assignments a
JOIN rbac_role_grants g ON g.role_id = a.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
JOIN users u ON u.id::text = a.principal_id
WHERE a.principal_kind = 'user'
  AND u.deleted_at IS NULL AND u.disabled_at IS NULL
  AND a.scope_kind = 'platform'
  AND p.name IN ('admin.users.manage','admin.workspace.manage','org.admin')
  AND (a.expires_at IS NULL OR a.expires_at > now())
FOR UPDATE OF a`)
			if err != nil {
				return fmt.Errorf("check platform admin floor: %w", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scan platform admin row: %w", err)
				}
				if id != assignmentID {
					others[id] = struct{}{}
				}
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("iterate platform admin rows: %w", err)
			}
			return nil
		}(); err != nil {
			return err
		}
		if len(others) == 0 {
			return rbac.ErrLastPlatformAdminFloor
		}
	}

	// Scoped owner floor (R8) for org and team.
	//
	// Revoking an owner assignment through this path used to skip the floor
	// entirely: only the platform branch above checked anything, so an org
	// admin could strip their org's last owner and leave it unadministrable.
	// The predicate, its row lock and its principal-kind filter live in
	// lockScopeOwners, shared with the membership-removal and roster-sync
	// paths — three copies had already drifted apart.
	//
	// Runs for EVERY principal kind, not just users.
	//
	// It used to require principalKind == "user", on the reasoning that
	// revoking a machine principal's owner grant cannot orphan a scope a human
	// still owns. True — but it assumed a human owner exists, which is the
	// very thing the floor is there to verify. AssignInput.Validate lets an
	// api_key or service principal hold owner, so a scope whose SOLE owner is
	// a machine principal fell straight through to the unconditional DELETE
	// and was left with zero owner rows — after which transfer has no
	// incumbent to promote from.
	//
	// A machine principal still does not COUNT as a remaining owner for the
	// recovery floor; that distinction lives in wouldOrphanScope, which now
	// checks both invariants.
	if (scopeKind == "org" || scopeKind == "team") && roleName == "owner" &&
		scopeID.Valid {
		orphans, err := wouldOrphanScope(ctx, tx, principalID, scopeKind, scopeID.Int64)
		if err != nil {
			return err
		}
		if orphans {
			return rbac.ErrScopeOwnerFloor
		}
	}

	if _, err := tx.ExecContext(ctx, `
DELETE FROM rbac_assignments WHERE id = $1`, assignmentID); err != nil {
		return fmt.Errorf("delete auth rbac assignment: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit auth rbac revoke: %w", err)
	}
	tx = nil
	s.recordAudit(ctx, auditEntry{Action: "assignment.revoke", TargetKind: "assignment", TargetID: assignmentID,
		Before: jsonObject(map[string]any{"scope_kind": scopeKind, "role_id": roleID})})
	return nil
}

// ListAssignments returns assignments filtered by principal and/or scope.
// Pass empty principalKind/principalID or empty scopeKind to skip a filter.
func (s *Store) ListAssignments(ctx context.Context, principalKind rbac.PrincipalKind, principalID, scopeKind string, scopeID int64) ([]rbac.Assignment, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	q := strings.Builder{}
	q.WriteString(`
SELECT id, public_id, principal_kind, principal_id, role_id, scope_kind, scope_id,
       organization_id, granted_by_user_id, granted_at, expires_at
FROM rbac_assignments
WHERE 1=1`)
	args := []any{}
	idx := 1
	if principalKind != "" {
		fmt.Fprintf(&q, " AND principal_kind = $%d", idx)
		args = append(args, string(principalKind))
		idx++
	}
	if strings.TrimSpace(principalID) != "" {
		fmt.Fprintf(&q, " AND principal_id = $%d", idx)
		args = append(args, principalID)
		idx++
	}
	if scopeKind != "" {
		fmt.Fprintf(&q, " AND scope_kind = $%d", idx)
		args = append(args, scopeKind)
		idx++
	}
	if scopeID != 0 {
		fmt.Fprintf(&q, " AND scope_id = $%d", idx)
		args = append(args, scopeID)
	}
	q.WriteString(" ORDER BY granted_at DESC")

	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list auth rbac assignments: %w", err)
	}
	defer rows.Close()
	var out []rbac.Assignment
	for rows.Next() {
		var a rbac.Assignment
		if err := scanAssignment(rows, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth rbac assignments: %w", err)
	}
	return out, nil
}

func (s *Store) bumpRBACVersion(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	return nil
}

// withVersionBump runs fn and the rbac_version bump in one transaction.
// Consumers key their permission caches on rbac_version, so a policy
// mutation that commits without its bump would be served stale until the
// next unrelated write; the shared transaction makes that separation
// impossible.
func (s *Store) withVersionBump(ctx context.Context, label string, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin %s: %w", label, err)
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := bumpRBACVersion(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s: %w", label, err)
	}
	tx = nil
	return nil
}

// bumpRBACVersion advances rbac_meta.schema_version in tx, so cached
// permission snapshots are invalidated when tx commits.
func bumpRBACVersion(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE rbac_meta SET schema_version = schema_version + 1, updated_at = now() WHERE id = 1`); err != nil {
		return fmt.Errorf("bump auth rbac version: %w", err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRoleDefinition(scanner rowScanner) (rbac.RoleDefinition, error) {
	var role rbac.RoleDefinition
	if err := scanRoleDefinitionRow(scanner, &role); err != nil {
		return rbac.RoleDefinition{}, err
	}
	return role, nil
}

func scanRoleDefinitionRow(scanner rowScanner, role *rbac.RoleDefinition) error {
	var orgID sql.NullInt64
	if err := scanner.Scan(
		&role.ID, &role.PublicID, &role.Name, &role.DisplayName, &role.Description,
		&role.ScopeKind, &role.IsSystem, &orgID, &role.CreatedAt, &role.UpdatedAt,
	); err != nil {
		return err
	}
	if orgID.Valid {
		v := orgID.Int64
		role.OrganizationID = &v
	}
	return nil
}

func scanAssignment(scanner rowScanner, a *rbac.Assignment) error {
	return scanAssignmentRow(scanner, a)
}

func scanAssignmentRow(scanner rowScanner, a *rbac.Assignment) error {
	var (
		scopeID   sql.NullInt64
		orgID     sql.NullInt64
		grantedBy sql.NullInt64
		expiresAt sql.NullTime
		kind      string
	)
	if err := scanner.Scan(
		&a.ID, &a.PublicID, &kind, &a.PrincipalID, &a.RoleID, &a.ScopeKind,
		&scopeID, &orgID, &grantedBy, &a.GrantedAt, &expiresAt,
	); err != nil {
		return err
	}
	a.PrincipalKind = rbac.PrincipalKind(kind)
	if scopeID.Valid {
		v := scopeID.Int64
		a.ScopeID = &v
	}
	if orgID.Valid {
		v := orgID.Int64
		a.OrganizationID = &v
	}
	if grantedBy.Valid {
		v := grantedBy.Int64
		a.GrantedByUserID = &v
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		a.ExpiresAt = &t
	}
	return nil
}

// Compile-time check that scanRow accepts both *sql.Row and *sql.Rows.
var _ rowScanner = (*sql.Row)(nil)
var _ rowScanner = (*sql.Rows)(nil)
