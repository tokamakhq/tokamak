package auth

import (
	"context"

	"tokamak/core/internal/domain/rbac"
)

// OrgOwnershipTransferrer adapts the RBAC admin client to the organization
// domain's OwnershipTransferrer port.
//
// Ownership is the one membership change that cannot go through the auth-sync
// outbox: the owner floor (R8) rejects any write that would leave the scope
// without an owner, so demote-then-promote is refused outright, and
// promote-then-demote as two independent events leaves the org with two owners
// whenever the second event fails. Auth's transfer-ownership endpoint performs
// both sides in a single transaction — promote first, then demote — which is
// the only ordering that satisfies the floor at every intermediate state.
type OrgOwnershipTransferrer struct {
	Admin *RBACAdminClient
}

// TransferOrgOwnership moves the org-scope owner role from fromUserID to
// toUserID.
func (t OrgOwnershipTransferrer) TransferOrgOwnership(ctx context.Context, orgID, fromUserID, toUserID, grantedBy uint) error {
	scopeID := orgID
	return t.Admin.TransferOwnership(ctx, rbac.Scope{Kind: rbac.ScopeOrg, ID: &scopeID}, fromUserID, toUserID, grantedBy)
}
