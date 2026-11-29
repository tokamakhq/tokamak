package auth

import (
	"context"

	"tokamak/core/internal/domain/rbac"
)

// TeamOwnershipTransferrer adapts the RBAC admin client to the team domain's
// OwnershipTransferrer port.
//
// Ownership is the one team membership change that cannot go through the
// auth-sync outbox, for two independent reasons:
//
//   - The owner floor (R8) rejects any write that would leave the scope
//     without an owner, so demote-then-promote is refused outright.
//   - Auth's SyncTeamMember — the member-sync path the outbox uses —
//     deliberately leaves a current owner untouched and returns success.
//     Promote-then-demote through it therefore SILENTLY no-ops the demote:
//     core records the old owner as an admin while auth still holds their
//     owner assignment, and the team ends up with two owners in the
//     authoritative store and one in core.
//
// Auth's transfer-ownership endpoint performs both sides in a single
// transaction — promote first, then demote — which is the only ordering that
// satisfies the floor at every intermediate state. Same reasoning, and the
// same endpoint, as OrgOwnershipTransferrer.
type TeamOwnershipTransferrer struct {
	Admin *RBACAdminClient
}

// TransferTeamOwnership moves the team-scope owner role from fromUserID to
// toUserID.
// The team's organization travels with the request: auth has no team table,
// and locks both members' memberships in that organization.
func (t TeamOwnershipTransferrer) TransferTeamOwnership(ctx context.Context, organizationID, teamID, fromUserID, toUserID, grantedBy uint) error {
	scopeID := teamID
	return t.Admin.TransferOwnershipInOrg(ctx, rbac.Scope{Kind: rbac.ScopeTeam, ID: &scopeID}, organizationID, fromUserID, toUserID, grantedBy)
}
