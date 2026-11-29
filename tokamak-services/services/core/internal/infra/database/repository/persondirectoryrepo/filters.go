// filters.go — the People list's organization, team, organization-role and
// platform-role filters, and the team reads the console's Team picker
// and Teams column use.
//
// Every filter here is a WHERE clause on the list query, so it applies before
// LIMIT/OFFSET and the total counts what the filter selects, never a page.
package persondirectoryrepo

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"tokamak/core/internal/domain/persondirectory"
)

// directoryFilterClauses adds the People predicates to args and returns their
// clauses. Callers have already validated the inputs: TeamID belongs to
// OrgID, OrgRoles are known roles.
func directoryFilterClauses(q persondirectory.ListQuery, args map[string]any) []string {
	var clauses []string

	if q.TeamID > 0 && q.OrgID > 0 {
		args["team_id"] = q.TeamID
		args["team_org_id"] = q.OrgID
		teamMatch := "t.id = @team_id"
		if q.IncludeDescendants {
			// ancestor_ids is the root-first chain of a team's ancestors
			// so containing the chosen team means "sits
			// somewhere under it". Archived sub-teams do not widen the set.
			teamMatch = "(t.id = @team_id OR (t.archived_at IS NULL AND t.ancestor_ids @> ARRAY[CAST(@team_id AS bigint)]))"
		}
		clauses = append(clauses, `EXISTS (
    SELECT 1 FROM team_members tm
    JOIN teams t ON t.id = tm.team_id
    WHERE tm.user_id = u.id
      AND t.organization_id = @team_org_id
      AND `+teamMatch+`
)`)
	}

	if len(q.OrgRoles) > 0 {
		owner := false
		roster := make([]string, 0, len(q.OrgRoles))
		for _, r := range q.OrgRoles {
			if r == persondirectory.OrgRoleOwner {
				owner = true
				continue
			}
			roster = append(roster, r)
		}
		// Which organizations count: the one the list is narrowed to, or —
		// without one — every real, live company. Everybody owns their
		// personal organization, so counting those would make "owner" match
		// the whole platform.
		orgScope := "o.is_personal = false AND o.archived_at IS NULL"
		if q.OrgID > 0 {
			args["role_org_id"] = q.OrgID
			orgScope = "o.id = @role_org_id"
		}
		var legs []string
		if owner {
			legs = append(legs, `EXISTS (
    SELECT 1 FROM organizations o
    WHERE o.owner_id = u.id AND `+orgScope+`
)`)
		}
		if len(roster) > 0 {
			args["org_roles"] = roster
			// The owner is classified by owner_id only: a legacy roster row
			// saying 'admin' for the owner must not make them match "admin".
			legs = append(legs, `EXISTS (
    SELECT 1 FROM organization_members om
    JOIN organizations o ON o.id = om.organization_id
    WHERE om.user_id = u.id
      AND om.role IN @org_roles
      AND o.owner_id IS DISTINCT FROM u.id
      AND `+orgScope+`
)`)
		}
		clauses = append(clauses, "("+strings.Join(legs, "\n OR ")+")")
	}

	if f := q.PlatformRole; f != nil {
		switch {
		case !f.Exclude && len(f.IDs) == 0:
			// Nobody holds the requested roles: the empty set, not everyone.
			clauses = append(clauses, "false")
		case !f.Exclude:
			args["platform_ids"] = uintArray(f.IDs)
			clauses = append(clauses, "u.id = ANY(CAST(@platform_ids AS bigint[]))")
		case len(f.IDs) > 0:
			args["platform_ids"] = uintArray(f.IDs)
			clauses = append(clauses, "u.id <> ALL(CAST(@platform_ids AS bigint[]))")
		}
	}
	return clauses
}

// uintArray renders ids as a Postgres bigint[] literal, ONE bind parameter
// however large the set: the platform-role set can be every account on the
// platform (everyone holds platform/member), far past the bind-parameter cap
// an expanded IN list would hit. Elements are rendered by strconv only.
func uintArray(ids []uint) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(id), 10))
	}
	b.WriteByte('}')
	return b.String()
}

// ResolveOrganization maps a numeric id or a public id to the id.
func (r *Repository) ResolveOrganization(ctx context.Context, ref string) (uint, error) {
	if r == nil || r.db == nil || ref == "" {
		return 0, nil
	}
	var ids []uint
	var err error
	if n, perr := strconv.ParseUint(ref, 10, 64); perr == nil {
		err = r.db.WithContext(ctx).Raw(`SELECT id FROM organizations WHERE id = ? LIMIT 1`, n).Scan(&ids).Error
	} else {
		err = r.db.WithContext(ctx).Raw(`SELECT id FROM organizations WHERE public_id = ? LIMIT 1`, ref).Scan(&ids).Error
	}
	if err != nil {
		return 0, fmt.Errorf("resolve organization: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return ids[0], nil
}

// ResolveTeam maps a numeric id or a public id to the id, only within orgID.
func (r *Repository) ResolveTeam(ctx context.Context, orgID uint, ref string) (uint, error) {
	if r == nil || r.db == nil || orgID == 0 || ref == "" {
		return 0, nil
	}
	var ids []uint
	var err error
	if n, perr := strconv.ParseUint(ref, 10, 64); perr == nil {
		err = r.db.WithContext(ctx).Raw(`SELECT id FROM teams WHERE id = ? AND organization_id = ? LIMIT 1`, n, orgID).Scan(&ids).Error
	} else {
		err = r.db.WithContext(ctx).Raw(`SELECT id FROM teams WHERE public_id = ? AND organization_id = ? LIMIT 1`, ref, orgID).Scan(&ids).Error
	}
	if err != nil {
		return 0, fmt.Errorf("resolve team: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return ids[0], nil
}

// teamAncestorNames is the root-first chain of a team's ancestors' names.
const teamAncestorNames = `COALESCE((
    SELECT string_agg(a.name, ' / ' ORDER BY x.ord)
    FROM unnest(t.ancestor_ids) WITH ORDINALITY AS x(id, ord)
    JOIN teams a ON a.id = x.id
), '')`

// OrgTeams lists an organization's teams, archived included, tree order.
func (r *Repository) OrgTeams(ctx context.Context, orgID uint) ([]persondirectory.OrgTeam, error) {
	out := []persondirectory.OrgTeam{}
	if r == nil || r.db == nil || orgID == 0 {
		return out, nil
	}
	type row struct {
		ID           uint
		PublicID     string
		Name         string
		ParentTeamID *uint
		Archived     bool
		Ancestors    string
		Depth        int
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT t.id, t.public_id, t.name, t.parent_team_id,
       (t.archived_at IS NOT NULL) AS archived,
       `+teamAncestorNames+` AS ancestors,
       cardinality(t.ancestor_ids) AS depth
FROM teams t
WHERE t.organization_id = ?
ORDER BY LOWER(`+teamAncestorNames+` || ' / ' || t.name), t.id`, orgID).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("org teams: %w", err)
	}
	for _, x := range rows {
		out = append(out, persondirectory.OrgTeam{
			ID:       x.ID,
			PublicID: x.PublicID,
			Name:     x.Name,
			ParentID: x.ParentTeamID,
			Archived: x.Archived,
			Path:     persondirectory.JoinTeamPath(x.Ancestors, x.Name),
			Depth:    x.Depth,
		})
	}
	return out, nil
}

// TeamsForUsers maps each user to their non-archived teams in orgID.
func (r *Repository) TeamsForUsers(ctx context.Context, orgID uint, userIDs []uint) (map[uint][]persondirectory.TeamRef, error) {
	out := map[uint][]persondirectory.TeamRef{}
	if r == nil || r.db == nil || orgID == 0 || len(userIDs) == 0 {
		return out, nil
	}
	type row struct {
		UserID    uint
		ID        uint
		PublicID  string
		Name      string
		Ancestors string
	}
	var rows []row
	if err := r.db.WithContext(ctx).Raw(`
SELECT tm.user_id, t.id, t.public_id, t.name,
       `+teamAncestorNames+` AS ancestors
FROM team_members tm
JOIN teams t ON t.id = tm.team_id
WHERE t.organization_id = ?
  AND t.archived_at IS NULL
  AND tm.user_id IN ?
ORDER BY tm.user_id, LOWER(t.name), t.id`, orgID, userIDs).Scan(&rows).Error; err != nil {
		return out, fmt.Errorf("teams for users: %w", err)
	}
	for _, x := range rows {
		out[x.UserID] = append(out[x.UserID], persondirectory.TeamRef{
			ID:       x.ID,
			PublicID: x.PublicID,
			Name:     x.Name,
			Path:     persondirectory.JoinTeamPath(x.Ancestors, x.Name),
		})
	}
	return out, nil
}
