package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"tokamak/auth/internal/domain/rbac"
)

// ScopeRoleGrant binds a role to a scope: every principal "in" the scope
// (any live assignment there; platform = everyone) inherits the role's
// permissions at that scope. The permission snapshot unions these with
// direct assignments.
type ScopeRoleGrant struct {
	ID              int64      `json:"id"`
	PublicID        string     `json:"public_id"`
	ScopeKind       string     `json:"scope_kind"`
	ScopeID         *int64     `json:"scope_id,omitempty"`
	RoleID          int64      `json:"role_id"`
	GrantedByUserID *int64     `json:"granted_by_user_id,omitempty"`
	GrantedAt       time.Time  `json:"granted_at"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	Reason          string     `json:"reason,omitempty"`
}

// AttachScopeRoleInput is the write shape for AttachScopeRole.
type AttachScopeRoleInput struct {
	ScopeKind       string
	ScopeID         *int64
	RoleID          int64
	GrantedByUserID *int64
	ExpiresAt       *time.Time
	Reason          string
}

func (in *AttachScopeRoleInput) validate() error {
	in.ScopeKind = strings.ToLower(strings.TrimSpace(in.ScopeKind))
	switch in.ScopeKind {
	case "platform":
		in.ScopeID = nil
	case "org", "team":
		// Both are concrete scopes:
		// ck_auth_scope_role_grants_scope_id_nullability requires an id for
		// every non-platform kind. 'team' returned with the schema.
		if in.ScopeID == nil || *in.ScopeID <= 0 {
			return rbac.ErrInvalidScopeID
		}
	default:
		return rbac.ErrInvalidScopeKind
	}
	if in.RoleID <= 0 {
		return rbac.ErrInvalidRole
	}
	return nil
}

// AttachScopeRole binds a role to a scope. The role's scope_kind must match.
func (s *Store) AttachScopeRole(ctx context.Context, in AttachScopeRoleInput) (ScopeRoleGrant, error) {
	if s == nil {
		return ScopeRoleGrant{}, ErrNoCredential
	}
	if err := in.validate(); err != nil {
		return ScopeRoleGrant{}, err
	}
	var roleScope string
	var roleIsSystem bool
	err := s.db.QueryRowContext(ctx, `
SELECT scope_kind, COALESCE(is_system, false) FROM rbac_role_definitions WHERE id = $1`,
		in.RoleID).Scan(&roleScope, &roleIsSystem)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ScopeRoleGrant{}, rbac.ErrInvalidRole
		}
		return ScopeRoleGrant{}, fmt.Errorf("load role for scope grant: %w", err)
	}
	if roleScope != in.ScopeKind {
		return ScopeRoleGrant{}, fmt.Errorf("%w: role scope %s does not match grant scope %s",
			rbac.ErrInvalidScopeKind, roleScope, in.ScopeKind)
	}
	// Phase 2: attaching a system role to a scope grants it to every current
	// and future member of that scope at once — an implicit mass assignment
	// that bypasses the per-principal path the owner floor and the audit log
	// both watch. Zero rows exist in production; close it with the rest of the
	// derived-role surface.
	if roleIsSystem {
		return ScopeRoleGrant{}, rbac.ErrRoleModelFrozen
	}

	var grant ScopeRoleGrant
	if err := s.withVersionBump(ctx, "scope role grant attach", func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
INSERT INTO rbac_scope_role_grants (public_id, scope_kind, scope_id, role_id, granted_by_user_id, expires_at, reason)
VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''))
RETURNING id, public_id, scope_kind, scope_id, role_id, granted_by_user_id, granted_at, expires_at, COALESCE(reason, '')`,
			newRBACPublicID("srg"), in.ScopeKind, in.ScopeID, in.RoleID, in.GrantedByUserID, in.ExpiresAt, strings.TrimSpace(in.Reason))
		if err := scanScopeRoleGrant(row, &grant); err != nil {
			return fmt.Errorf("insert scope role grant: %w", err)
		}
		return nil
	}); err != nil {
		return ScopeRoleGrant{}, err
	}
	s.recordAudit(ctx, auditEntry{Action: "scope_grant.attach", TargetKind: "scope_role_grant", TargetID: grant.ID,
		ActorID: in.GrantedByUserID, Reason: in.Reason,
		After: jsonObject(map[string]any{"scope_kind": grant.ScopeKind, "scope_id": grant.ScopeID, "role_id": grant.RoleID})})
	return grant, nil
}

// DetachScopeRole removes a grant by public id.
func (s *Store) DetachScopeRole(ctx context.Context, publicID string) error {
	if s == nil {
		return ErrNoCredential
	}
	publicID = strings.TrimSpace(publicID)
	if publicID == "" {
		return rbac.ErrAssignmentNotFound
	}
	if err := s.withVersionBump(ctx, "scope role grant detach", func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
DELETE FROM rbac_scope_role_grants WHERE public_id = $1`, publicID)
		if err != nil {
			return fmt.Errorf("delete scope role grant: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return rbac.ErrAssignmentNotFound
		}
		return nil
	}); err != nil {
		return err
	}
	s.recordAudit(ctx, auditEntry{Action: "scope_grant.detach", TargetKind: "scope_role_grant",
		Before: jsonObject(map[string]any{"public_id": publicID})})
	return nil
}

// ListScopeRoleGrants returns live grants, optionally filtered by scope.
func (s *Store) ListScopeRoleGrants(ctx context.Context, scopeKind string, scopeID, grantID int64) ([]ScopeRoleGrant, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	q := strings.Builder{}
	q.WriteString(`
SELECT id, public_id, scope_kind, scope_id, role_id, granted_by_user_id, granted_at, expires_at, COALESCE(reason, '')
FROM rbac_scope_role_grants
WHERE (expires_at IS NULL OR expires_at > now())`)
	args := []any{}
	idx := 1
	if scopeKind = strings.ToLower(strings.TrimSpace(scopeKind)); scopeKind != "" {
		fmt.Fprintf(&q, " AND scope_kind = $%d", idx)
		args = append(args, scopeKind)
		idx++
	}
	if scopeID != 0 {
		fmt.Fprintf(&q, " AND scope_id = $%d", idx)
		args = append(args, scopeID)
		idx++
	}
	if grantID != 0 {
		fmt.Fprintf(&q, " AND id = $%d", idx)
		args = append(args, grantID)
	}
	q.WriteString(" ORDER BY granted_at DESC")
	rows, err := s.db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list scope role grants: %w", err)
	}
	defer rows.Close()
	out := []ScopeRoleGrant{}
	for rows.Next() {
		var g ScopeRoleGrant
		if err := scanScopeRoleGrant(rows, &g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate scope role grants: %w", err)
	}
	return out, nil
}

func scanScopeRoleGrant(scanner rowScanner, g *ScopeRoleGrant) error {
	var (
		scopeID   sql.NullInt64
		grantedBy sql.NullInt64
		expiresAt sql.NullTime
	)
	if err := scanner.Scan(
		&g.ID, &g.PublicID, &g.ScopeKind, &scopeID, &g.RoleID,
		&grantedBy, &g.GrantedAt, &expiresAt, &g.Reason,
	); err != nil {
		return err
	}
	if scopeID.Valid {
		v := scopeID.Int64
		g.ScopeID = &v
	}
	if grantedBy.Valid {
		v := grantedBy.Int64
		g.GrantedByUserID = &v
	}
	if expiresAt.Valid {
		t := expiresAt.Time
		g.ExpiresAt = &t
	}
	return nil
}

// sweepOwnerFloorGuard matches expired assignment rows the sweep must keep:
// an 'owner' assignment whose scope has no other live owner. Deleting such a
// row would erase the scope's only owner of record (R8); it stays — still
// inert for reads — until an operator transfers ownership.
const sweepOwnerFloorGuard = `
EXISTS (
  SELECT 1 FROM rbac_role_definitions r
  WHERE r.id = a.role_id AND r.name = 'owner'
)
AND NOT EXISTS (
  SELECT 1
  FROM rbac_assignments o
  JOIN rbac_role_definitions ro ON ro.id = o.role_id
  WHERE ro.name = 'owner'
    AND o.scope_kind = a.scope_kind
    AND o.scope_id IS NOT DISTINCT FROM a.scope_id
    AND o.id <> a.id
    AND (o.expires_at IS NULL OR o.expires_at > now())
)`

// SweepExpiredGrants hard-deletes expired assignments and scope grants.
// Expired rows are already inert (every read filters them); the sweep is
// hygiene so the tables don't accrete forever. Expired last-owner
// assignments are skipped (see sweepOwnerFloorGuard) and reported so the
// caller can surface them to operators. Returns (removed, skipped).
func (s *Store) SweepExpiredGrants(ctx context.Context) (int64, int64, error) {
	if s == nil {
		return 0, 0, ErrNoCredential
	}
	var skipped int64
	if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*)
FROM rbac_assignments a
WHERE a.expires_at IS NOT NULL AND a.expires_at <= now()
  AND `+sweepOwnerFloorGuard).Scan(&skipped); err != nil {
		return 0, 0, fmt.Errorf("count owner-floor sweep skips: %w", err)
	}
	total := int64(0)
	for _, query := range []string{
		`DELETE FROM rbac_assignments a
WHERE a.expires_at IS NOT NULL AND a.expires_at <= now()
  AND NOT (` + sweepOwnerFloorGuard + `)`,
		`DELETE FROM rbac_scope_role_grants WHERE expires_at IS NOT NULL AND expires_at <= now()`,
	} {
		res, err := s.db.ExecContext(ctx, query)
		if err != nil {
			return total, skipped, fmt.Errorf("sweep expired grants: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	if total > 0 {
		if err := s.bumpRBACVersion(ctx); err != nil {
			return total, skipped, err
		}
	}
	return total, skipped, nil
}
