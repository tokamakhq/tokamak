package rbac

import (
	"strconv"
	"strings"

	"tokamak/contract"
)

type Permission struct {
	ID          int64  `json:"id"`
	PublicID    string `json:"public_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	ScopeKind   string `json:"scope_kind"`
	Resource    string `json:"resource"`
	Action      string `json:"action"`
}

type Snapshot struct {
	UserID      uint                       `json:"user_id"`
	Permissions map[string]map[string]bool `json:"permissions"`
	Version     int                        `json:"version"`
}

func RequestedPermissions(req contract.AuthorizationCheckRequest) []string {
	if len(req.Permissions) > 0 {
		return compactStrings(req.Permissions)
	}
	if strings.TrimSpace(req.Permission) == "" {
		return nil
	}
	return []string{strings.TrimSpace(req.Permission)}
}

func Allows(snapshot Snapshot, req contract.AuthorizationCheckRequest, permissions []string) (bool, string) {
	for _, permission := range permissions {
		if permission == "" {
			continue
		}
		if Can(snapshot, req.Scope, permission) {
			return true, permission
		}
		if scopedAdminFallback(snapshot, req, permission) {
			return true, permission
		}
	}
	return false, ""
}

func Can(snapshot Snapshot, scope contract.ScopeRef, permission string) bool {
	if permission == "" {
		return false
	}
	bucket := snapshot.Permissions[ScopeKey(scope)]
	return bucket != nil && bucket[permission]
}

func ScopeKey(scope contract.ScopeRef) string {
	switch scope.Kind {
	case contract.ScopePlatform:
		return "platform:"
	case contract.ScopeNone, "":
		return "none:"
	default:
		if scope.ID <= 0 {
			return string(scope.Kind) + ":"
		}
		return string(scope.Kind) + ":" + strconv.FormatInt(scope.ID, 10)
	}
}

// scopedAdminFallback answers the checks a principal's own scope buckets do
// not cover directly.
//
// THE PLATFORM -> ORGANIZATION WALL LIVES HERE. Platform standing does not
// satisfy an org-scoped check, by any route: not through a platform
// counterpart permission, not through the generic workspace-admin grant, not
// through "admin of some other org". An organization is administered by
// principals who hold org.admin AT THAT ORG, and a platform operator who must
// act inside one does it by impersonating its owner
// (POST /v1/admin/organizations/:id/impersonate-owner) — an act that is
// gated, audited and attributable, unlike an ambient grant.
//
// This is deliberately not configurable. A flag would mean every deployment
// has to be audited for which side of the wall it is on, and the answer for
// the one that matters is always "closed".
func scopedAdminFallback(snapshot Snapshot, req contract.AuthorizationCheckRequest, permission string) bool {
	switch req.Scope.Kind {
	case contract.ScopeOrg:
		// The RBAC administration API is the one org-scoped route that is not
		// an organization's RESOURCE. Its targets are named per request and
		// authorized per target in core (handlers/rbac/authority.go: a
		// platform-scope target needs platform-admin standing, an org-scope
		// target needs org.admin AT THAT ORG, anything else is refused). The
		// gateway pins the whole prefix at org.admin so an organization's own
		// admins can manage their roles — which would lock a platform admin
		// who administers no organization out of PLATFORM role management,
		// the most consequential platform surface there is.
		//
		// Opening this prefix to platform standing is not a hole in the wall:
		// everything reachable through it is re-authorized against its own
		// target, so a platform admin still cannot write inside an
		// organization. Nothing else at org scope gets this treatment.
		if isRBACAdminPath(req.Path) &&
			Can(snapshot, contract.ScopeRef{Kind: contract.ScopePlatform}, "admin.workspace.manage") {
			return true
		}
		// Bound to the SPECIFIC target org: the route's resolved scope id when
		// present, otherwise the caller's active org (req.OrganizationID,
		// bound from the identity for org-scoped routes in the authorize
		// handler). Admin of some OTHER org is not admin here — core scopes
		// its writes by the caller's active org via orgscope, so an any-org
		// gate would let an admin of org A manage org B after switching.
		//
		// The requested permission is checked FIRST, then org.admin.
		//
		// Without the first check, org.admin is the only permission that can
		// ever be satisfied on an org-scoped admin route. Those routes are
		// ScopeStatic, so the gateway strips Scope.ID to 0; ScopeKey then
		// yields "org:" while the snapshot is keyed "org:<id>", so the direct
		// Can() in Allows always misses and every request falls through to
		// here. Hard-coding org.admin meant a route carrying a finer
		// permission — /v1/admin/active-org/usage carries
		// org.usage_limits.manage — was in practice gated on org.admin, and
		// the finer permission was decorative. It only ever appeared to work
		// because org admins hold both.
		//
		// That made a delegated org role impossible to express: a principal
		// holding exactly org.usage_limits.manage at the org got nothing.
		//
		// This widens nothing beyond correct RBAC: it grants permission X at
		// org N only to a principal who holds X at org N. The wall is
		// untouched — still bound to the specific target org, still nothing
		// for platform standing.
		//
		// Resolved once rather than as two branches with identical bodies.
		// Note that when the route DID carry a scope id, the permission half
		// of the disjunction below is a no-op: target then equals req.Scope,
		// which Allows already tested directly before calling here. It earns
		// its place in the id-stripped case, which is the one that matters,
		// and keeping the check unconditional means this function does not
		// depend on its caller having made it.
		orgID := req.Scope.ID
		if orgID <= 0 {
			orgID = req.OrganizationID
		}
		if orgID == 0 {
			return false
		}
		target := contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}
		return Can(snapshot, target, permission) || Can(snapshot, target, "org.admin")
	case contract.ScopeTeam:
		// A team is a sub-scope of exactly one organization, so the org's own
		// admins administer it. Without this fallback an org admin could
		// create a team and then be unable to touch it: team-scope
		// assignments only reach the people IN the team, and the org admin is
		// not automatically one of them.
		//
		// The wall still holds. This grants nothing to PLATFORM standing —
		// it reads org.admin at a specific organization, exactly like the
		// ScopeOrg branch above, and a platform operator with no org standing
		// gets nothing here.
		//
		// Bound to the caller's ACTIVE org (req.OrganizationID, bound from
		// the identity by the authorize handler), never to "admin of some
		// org". req.Scope.ID is the TEAM id, not an org id, so it must not be
		// read as one — core re-checks that the team belongs to the active
		// org before it acts.
		//
		// GATED, not blanket. This branch used to return org.admin for ANY
		// requested team permission, so an org admin implicitly held every
		// team permission there is — including ones the role model reserves
		// for the team's Owner. The plan's inheritance rule is narrower:
		//
		//   org Owner/Admin   => Team Admin in every team of that org
		//   org Billing Admin => the team's usage, read-only
		//   org Member        => nothing; membership must be explicit
		//
		// team.transfer_ownership is deliberately absent from the Team Admin
		// set: ownership moves through transfer, which core and auth perform
		// together, and an org admin inheriting it could desynchronise
		// teams.owner_id from the RBAC owner assignment.
		if req.OrganizationID == 0 {
			return false
		}
		orgScope := contract.ScopeRef{Kind: contract.ScopeOrg, ID: req.OrganizationID}
		if orgAdminInheritsTeamPermission(permission) &&
			Can(snapshot, orgScope, "org.admin") {
			return true
		}
		if permission == "team.usage.view" &&
			Can(snapshot, orgScope, "org.usage_limits.manage") {
			return true
		}
		return false
	default:
		// Any other scope kind is not modelled: nothing seeds, grants or gates
		// on it, so answering "no" is the only safe reading. ('team' is handled
		// above.)
		return false
	}
}

// isRBACAdminPath matches the RBAC administration surface
// (/v1/admin/rbac/...), whose per-target authorization lives in core.
func isRBACAdminPath(path string) bool {
	path = strings.TrimSpace(path)
	return path == "/v1/admin/rbac" || strings.HasPrefix(path, "/v1/admin/rbac/")
}

func compactStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

// orgAdminInheritsTeamPermission reports whether org Owner/Admin standing
// confers a team permission, i.e. whether it is in the Team Admin set.
//
// Kept as an explicit allow-list rather than "everything except X": a team
// permission added later should have to be considered here deliberately, not
// inherited by every org admin the moment it is seeded.
func orgAdminInheritsTeamPermission(permission string) bool {
	switch permission {
	case "team.admin", "team.view", "team.members.view", "team.usage.view":
		return true
	default:
		// team.transfer_ownership and anything new: not inherited.
		return false
	}
}
