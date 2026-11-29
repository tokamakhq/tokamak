package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"tokamak/auth/internal/domain/rbac"
)

// PrincipalScopes is the bulk row-filtering primitive for peer services:
// "at which scopes of this kind does the principal hold this permission?".
// Core uses it to filter team/project lists without keeping an RBAC copy.
//
// The response carries the same fallback facts rbac.Allows applies per
// request — org-admin standing (org admins see every team/project of their
// org) and platform-admin standing (platform admins see everything) — so
// the caller can expand them against its business data, plus the
// rbac_version for exact cache invalidation: every delegation JWT embeds
// the version, so callers compare and refetch only when grants changed.
type PrincipalScopes struct {
	ScopeIDs      []int64 `json:"scope_ids"`
	AdminOrgIDs   []int64 `json:"admin_org_ids"`
	PlatformAdmin bool    `json:"platform_admin"`
	RBACVersion   int64   `json:"rbac_version"`
}

// ListPrincipalScopes resolves PrincipalScopes for a user. scopeKind must be
// a non-platform scope kind; permission is a catalog permission name.
func (s *Store) ListPrincipalScopes(ctx context.Context, userID int64, scopeKind, permission string) (PrincipalScopes, error) {
	out := PrincipalScopes{ScopeIDs: []int64{}, AdminOrgIDs: []int64{}}
	if s == nil {
		return out, ErrNoCredential
	}
	scopeKind = strings.ToLower(strings.TrimSpace(scopeKind))
	permission = strings.TrimSpace(permission)
	if userID <= 0 || permission == "" || scopeKind == "" || scopeKind == "platform" || !rbac.IsValidScopeKind(scopeKind) {
		return out, rbac.ErrInvalidScopeKind
	}
	principalID := strconv.FormatInt(userID, 10)

	scopeIDs, err := s.scopeIDsWithPermission(ctx, principalID, scopeKind, permission)
	if err != nil {
		return out, err
	}
	out.ScopeIDs = scopeIDs

	adminOrgIDs, err := s.scopeIDsWithPermission(ctx, principalID, "org", "org.admin")
	if err != nil {
		return out, err
	}
	out.AdminOrgIDs = adminOrgIDs

	platformAdmin, err := s.IsPlatformAdmin(ctx, userID)
	if err != nil {
		return out, err
	}
	out.PlatformAdmin = platformAdmin

	version, err := s.RBACVersion(ctx)
	if err != nil {
		return out, err
	}
	out.RBACVersion = version
	return out, nil
}

// scopeIDsWithPermission returns the distinct scope ids of the given kind
// where the principal's live assignments grant the permission.
func (s *Store) scopeIDsWithPermission(ctx context.Context, principalID, scopeKind, permission string) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
WITH RECURSIVE`+roleClosureCTE+`
SELECT DISTINCT a.scope_id
FROM rbac_assignments a
JOIN role_closure c ON c.root_id = a.role_id
JOIN rbac_role_grants g ON g.role_id = c.role_id
JOIN rbac_permission_catalog p ON p.id = g.permission_id
WHERE a.principal_kind = 'user'
  AND a.principal_id = $1
  AND a.scope_kind = $2
  AND a.scope_id IS NOT NULL
  AND p.name = $3
  AND (a.expires_at IS NULL OR a.expires_at > now())
  -- A membership disabled in an org grants nothing there.
  AND `+notUnderDisabledMembership("a")+`
ORDER BY a.scope_id`, principalID, scopeKind, permission)
	if err != nil {
		return nil, fmt.Errorf("list principal scopes: %w", err)
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan principal scope: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate principal scopes: %w", err)
	}
	return out, nil
}
