package usagetracking

import (
	"context"

	"tokamak/contract"
)

// PrincipalTeamID returns the container the authenticated credential acts in,
// taken from the signed tokamak.principal.team_id delegation claim.
//
// This is the ONLY team attribution usage capture may use. It is deliberately
// not derived from:
//
//   - the X-Tokamak-Team-ID header, which the gateway strips inbound because
//     nothing upstream authenticates it;
//   - contract.ScopeRef at team scope, which resolveRequestScope reads out of
//     the path, body and query — caller-controlled, and it answers "which team
//     is this request ABOUT", not "which team is spending";
//   - a join through team_members, which cannot answer at all for a user in
//     two teams and would silently pick one.
//
// Returns nil when the credential has no container: a personal key with no
// default team, a session caller, or a delegation token minted before the
// claim existed. nil is recorded as NULL and read as "unattributed" rather
// than guessed at.
func PrincipalTeamID(ctx context.Context) *uint {
	ar, ok := contract.AuthorizedRequestFromRequestContext(ctx)
	if !ok || ar.Principal.TeamID <= 0 {
		return nil
	}
	v := uint(ar.Principal.TeamID)
	return &v
}
