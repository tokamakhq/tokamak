// person_filters.go — the People list's organization, team, organization-role
// and platform-role filters, and the two reads the console's filter
// pickers need: an organization's teams and the platform role catalog.
//
// Authorization is unchanged from person.go: /v1/admin/users and
// /v1/admin/directory sit behind admin.users.manage at the gateway, and
// /v1/admin/organizations/:id/teams behind the same admin.workspace.manage
// row as the rest of /v1/admin/organizations. The team read returns names
// only — id, public id, parent, archived — never a roster or usage, so it
// stays on the platform side of the Platform -> Organization wall the same
// way the directory's organization names do.
package adminusers

import (
	"context"
	"net/http"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/persondirectory"
)

// PlatformRoleReader is the optional half of AuthDirectory the platform-role
// filter needs. Declared separately so an AuthDirectory without it is still
// an AuthDirectory; the filter then answers 502 like any other auth that
// cannot say who holds which role.
type PlatformRoleReader interface {
	// PlatformRoleHolders returns EVERY user holding a direct, unexpired
	// platform-scope assignment of one of roles (nil: of any platform role),
	// mapped to the matching roles. A nil error promises the map is complete.
	PlatformRoleHolders(ctx context.Context, roles []string) (map[uint][]string, error)
	// PlatformRoleNames lists the platform-scope roles in auth's catalog.
	PlatformRoleNames(ctx context.Context) ([]string, error)
}

type orgTeamRefDTO struct {
	ID       uint   `json:"id"`
	PublicID string `json:"public_id"`
	Name     string `json:"name"`
	Path     string `json:"path"`
}

// splitCSV splits a comma list, trimmed, lowercased, de-duplicated, blanks
// dropped.
func splitCSV(raw string) []string {
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		v := strings.ToLower(strings.TrimSpace(part))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// validPlatformRoleValue admits a catalog role-name shape or "none".
func validPlatformRoleValue(v string) bool {
	if v == "" || len(v) > 64 {
		return false
	}
	for _, r := range v {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// applyDirectoryFilters reads org_id, team_id, include_descendants, org_role
// and platform_role into q. It returns (empty=true) when the filter can
// match nobody without asking the database (an unknown organization), and
// ok=false once it has written an error response.
func (h *PersonHandler) applyDirectoryFilters(c *gin.Context, q *persondirectory.ListQuery) (empty bool, ok bool) {
	ctx := c.Request.Context()

	orgRef := strings.TrimSpace(c.Query("org_id"))
	if orgRef != "" {
		id, err := h.directory.ResolveOrganization(ctx, orgRef)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve organization"})
			return false, false
		}
		if id == 0 {
			// An unknown organization has no members. Answered here rather
			// than by widening the query, which would list everybody.
			empty = true
		}
		q.OrgID = id
		// Members disabled in that organization are hidden unless asked
		// for; meaningless without org_id.
		q.IncludeDisabled = isTruthy(c.Query("include_disabled"))
	}

	if teamRef := strings.TrimSpace(c.Query("team_id")); teamRef != "" {
		if orgRef == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "team_id requires org_id"})
			return false, false
		}
		var teamID uint
		if q.OrgID > 0 {
			id, err := h.directory.ResolveTeam(ctx, q.OrgID, teamRef)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve team"})
				return false, false
			}
			teamID = id
		}
		if teamID == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "team_id is not a team of org_id"})
			return false, false
		}
		q.TeamID = teamID
		q.IncludeDescendants = isTruthy(c.Query("include_descendants"))
	}

	if raw := strings.TrimSpace(c.Query("org_role")); raw != "" {
		roles := splitCSV(raw)
		for _, r := range roles {
			if !persondirectory.ValidOrgRole(r) {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": "unknown org_role " + r + " (owner, admin, billing_admin, member)",
				})
				return false, false
			}
		}
		q.OrgRoles = roles
	}

	if raw := strings.TrimSpace(c.Query("platform_role")); raw != "" {
		roles := splitCSV(raw)
		for _, r := range roles {
			if !validPlatformRoleValue(r) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid platform_role " + r})
				return false, false
			}
		}
		// Platform roles are auth's fact. Like the enabled filter, an auth
		// that cannot hand over the complete holder set means the filter
		// cannot be honoured, and an unfiltered page under a filtered
		// heading is a wrong answer — so it is refused, never degraded.
		reader, _ := h.authDir.(PlatformRoleReader)
		if reader == nil {
			c.JSON(http.StatusBadGateway, gin.H{
				"error": "cannot apply the platform_role filter: auth is not configured",
			})
			return false, false
		}
		// "none" needs every holder to take the complement; otherwise only
		// the named roles' holders are fetched, which keeps the answer small
		// (everyone holds platform/member).
		var ask []string
		for _, r := range roles {
			if r == persondirectory.PlatformRoleNone {
				ask = nil
				break
			}
			ask = append(ask, r)
		}
		holders, err := reader.PlatformRoleHolders(ctx, ask)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{
				"error": "cannot apply the platform_role filter: auth did not answer who holds platform roles",
			})
			return false, false
		}
		f := persondirectory.ResolvePlatformRoleFilter(roles, holders)
		// Stable order keeps the generated SQL identical across requests.
		sort.Slice(f.IDs, func(i, j int) bool { return f.IDs[i] < f.IDs[j] })
		q.PlatformRole = &f
	}
	return empty, true
}

// ListOrganizationTeams serves GET /v1/admin/organizations/:id/teams — the
// console's Team picker. :id accepts the numeric id or the org public id.
//
// @Summary      List an organization's teams (names only)
// @Description  Platform console Team filter: id, public id, name, parent, archived and path. No roster or usage.
// @Tags         Admin People
// @Produce      json
// @Param        id   path      string  true  "Organization id or public id"
// @Success      200  {object}  map[string]interface{}
// @Failure      404  {object}  map[string]interface{}
// @Router       /v1/admin/organizations/{id}/teams [get]
func (h *PersonHandler) ListOrganizationTeams(c *gin.Context) {
	if h == nil || h.directory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "directory unavailable"})
		return
	}
	ctx := c.Request.Context()
	ref := strings.TrimSpace(c.Param("id"))
	orgID, err := h.directory.ResolveOrganization(ctx, ref)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve organization"})
		return
	}
	if orgID == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "organization not found"})
		return
	}
	teams, err := h.directory.OrgTeams(ctx, orgID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list teams"})
		return
	}
	if teams == nil {
		teams = []persondirectory.OrgTeam{}
	}
	c.JSON(http.StatusOK, gin.H{"data": teams, "total": len(teams), "organization_id": orgID})
}

// ListPlatformRoles serves GET /v1/admin/directory/platform-roles — the
// Platform role filter's choices, from auth's catalog rather than a list
// compiled into the console.
//
// @Summary      List platform-scope role names
// @Tags         Admin People
// @Produce      json
// @Success      200  {object}  map[string]interface{}
// @Failure      502  {object}  map[string]interface{}
// @Router       /v1/admin/directory/platform-roles [get]
func (h *PersonHandler) ListPlatformRoles(c *gin.Context) {
	reader, _ := h.authDir.(PlatformRoleReader)
	if reader == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "auth is not configured"})
		return
	}
	names, err := reader.PlatformRoleNames(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "auth did not answer the platform role catalog"})
		return
	}
	if names == nil {
		names = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"data": names, "total": len(names)})
}

func toOrgTeamRefDTOs(in []persondirectory.TeamRef) []orgTeamRefDTO {
	out := make([]orgTeamRefDTO, 0, len(in))
	for _, t := range in {
		out = append(out, orgTeamRefDTO{ID: t.ID, PublicID: t.PublicID, Name: t.Name, Path: t.Path})
	}
	return out
}

// filterOrganizations narrows the organization list for the People
// directory's Organization picker: a case-insensitive substring of the name,
// slug or public id, capped at limit (<= 0: no cap). Personal organizations
// sort after companies so the picker leads with the tenants an operator
// usually means.
func filterOrganizations(orgs []organization.Organization, search string, limit int) []organization.Organization {
	needle := strings.ToLower(strings.TrimSpace(search))
	if needle == "" && limit <= 0 {
		return orgs
	}
	out := make([]organization.Organization, 0, len(orgs))
	for _, o := range orgs {
		if needle != "" &&
			!strings.Contains(strings.ToLower(o.Name), needle) &&
			!strings.Contains(strings.ToLower(o.Slug), needle) &&
			!strings.Contains(strings.ToLower(o.PublicID), needle) {
			continue
		}
		out = append(out, o)
	}
	if needle != "" {
		sort.SliceStable(out, func(i, j int) bool { return !out[i].IsPersonal && out[j].IsPersonal })
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
