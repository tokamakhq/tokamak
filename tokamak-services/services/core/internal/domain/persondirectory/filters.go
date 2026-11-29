package persondirectory

import "strings"

// Organization roles the People list filters on. Owner is not a
// roster role: it is organizations.owner_id, so a person
// matches `owner` through that column and matches the roster roles only
// when they are NOT the organization's owner — every row has exactly one
// organization role, the same one the console shows.
const (
	OrgRoleOwner        = "owner"
	OrgRoleAdmin        = "admin"
	OrgRoleBillingAdmin = "billing_admin"
	OrgRoleMember       = "member"
)

// PlatformRoleNone is the Platform role filter value for "holds no direct
// platform-scope role".
const PlatformRoleNone = "none"

// ValidOrgRole reports whether role is one the org_role filter accepts.
func ValidOrgRole(role string) bool {
	switch role {
	case OrgRoleOwner, OrgRoleAdmin, OrgRoleBillingAdmin, OrgRoleMember:
		return true
	}
	return false
}

// PlatformRoleFilter is the Platform role filter after the caller resolved it
// against auth's COMPLETE holder set (platform roles are auth's fact, like
// suspension). Exclude=false keeps only IDs (an empty IDs set matches
// nobody); Exclude=true drops IDs (an empty set drops nobody).
type PlatformRoleFilter struct {
	Exclude bool
	IDs     []uint
}

// ResolvePlatformRoleFilter turns the requested roles and auth's holder map
// (user id -> that user's direct platform roles, for EVERY platform role)
// into the id predicate the query applies:
//
//   - roles only:        people holding one of roles           -> IN
//   - "none" only:       people holding no platform role        -> NOT IN (every holder)
//   - roles and "none":  holders of roles, or nobody's holder   -> NOT IN (holders of only other roles)
//
// holders must be the complete map; a partial map would turn into a wrong
// page, which is why the handler refuses with 502 instead of calling this
// with what it has.
func ResolvePlatformRoleFilter(roles []string, holders map[uint][]string) PlatformRoleFilter {
	wanted := map[string]bool{}
	none := false
	for _, r := range roles {
		if r == PlatformRoleNone {
			none = true
			continue
		}
		wanted[r] = true
	}
	matches := func(held []string) bool {
		for _, r := range held {
			if wanted[r] {
				return true
			}
		}
		return false
	}
	out := PlatformRoleFilter{Exclude: none, IDs: []uint{}}
	for id, held := range holders {
		hit := matches(held)
		if none {
			if !hit {
				out.IDs = append(out.IDs, id)
			}
		} else if hit {
			out.IDs = append(out.IDs, id)
		}
	}
	return out
}

// OrgTeam is one team of an organization as the console's Team picker needs
// it: identity, place in the tree and whether it is archived. Names only — no
// roster, no usage (plan D5).
type OrgTeam struct {
	ID       uint   `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
	ParentID *uint  `json:"parent_id,omitempty"`
	Archived bool   `json:"archived"`
	// Path is the root-first chain of names, "Engineering / Research".
	Path string `json:"path"`
	// Depth is the number of ancestors; 0 is a root team.
	Depth int `json:"depth"`
}

// TeamRef is a person's place in one team, shown on a People row when the
// list is narrowed to one organization.
type TeamRef struct {
	ID       uint   `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

// JoinTeamPath renders a root-first chain of team names.
func JoinTeamPath(ancestors string, name string) string {
	ancestors = strings.TrimSpace(ancestors)
	if ancestors == "" {
		return name
	}
	return ancestors + " / " + name
}
