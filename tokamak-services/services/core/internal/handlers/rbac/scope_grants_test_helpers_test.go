package rbacadmin

import (
	"context"
	"time"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/rbac"
)

// captureRBACAdmin scope-grant stubs. Captures state on attach / detach so
// the REST-layer all-entities coverage test can assert handler → port
// wiring across platform / org / team. Role existence + scope-match
// validation now lives auth-side; the stub reproduces those responses
// (NotFound for unknown roles, Validation for scope mismatch) so the
// handler-status assertions in all_entities_test.go keep their meaning.

func (s *captureRBACAdmin) ListScopeRoleGrants(_ context.Context, scope rbac.Scope) ([]rbac.ScopeRoleGrant, error) {
	// Mirror the auth store: filter attachedGrants by scope so the List
	// test can assert the right rows come back.
	var out []rbac.ScopeRoleGrant
	for _, g := range s.attachedGrants {
		if g.ScopeKind != scope.Kind {
			continue
		}
		if scope.Kind != rbac.ScopePlatform {
			if scope.ID == nil || g.ScopeID == nil || *scope.ID != *g.ScopeID {
				continue
			}
		}
		out = append(out, g)
	}
	return out, nil
}

func (s *captureRBACAdmin) AttachScopeRole(ctx context.Context, scope rbac.Scope, roleID uint, grantedByUserID uint, expiresAt *time.Time, reason string) (*rbac.ScopeRoleGrant, error) {
	roleScope, ok := s.roleScopeKind(roleID)
	if !ok {
		// Unknown role → the forwarding client surfaces auth's miss as a
		// NotFound platformerror (HTTP 404).
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeNotFound,
			"role not found",
			rbac.ErrNotFound,
			"a6b8c0d2-3e5f-7a8b-9c0d-1e2f3a4b5c6d")
	}
	if roleScope != scope.Kind {
		// Scope mismatch → validation error (HTTP 400), matching the
		// legacy engine check and auth's ErrInvalidScopeKind mapping.
		return nil, platformerrors.NewError(ctx,
			platformerrors.LayerInfrastructure,
			platformerrors.ErrorTypeValidation,
			"role scope_kind does not match grant scope",
			nil,
			"e20c0b24-42a7-4df8-93f3-3481d2e59ef3")
	}
	grant := rbac.ScopeRoleGrant{
		// Deterministic id so DetachScopeRole has something to reference
		// in the round-trip test. IDs increment per attach.
		ID:        uint(len(s.attachedGrants)) + 1,
		ScopeKind: scope.Kind,
		ScopeID:   scope.ID,
		RoleID:    roleID,
		GrantedAt: time.Now().UTC(),
		ExpiresAt: expiresAt,
	}
	if grantedByUserID != 0 {
		gb := grantedByUserID
		grant.GrantedByUserID = &gb
	}
	if reason != "" {
		r := reason
		grant.Reason = &r
	}
	s.attachedGrants = append(s.attachedGrants, grant)
	out := grant
	return &out, nil
}

func (s *captureRBACAdmin) DetachScopeRole(_ context.Context, id uint) error {
	s.detachedIDs = append(s.detachedIDs, id)
	return nil
}
