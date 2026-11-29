// Package teams serves the Organization > Teams surface
// (/v1/admin/active-org/teams/...).
//
// Every route is scoped to the caller's ACTIVE organization, read from the
// authorized request (R11 forbids reading raw headers). The org is never taken
// from the body or the path: the gateway authorized the caller against their
// active org, so acting on any other one would use a decision that was never
// made.
package teams

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/responses"
)

// activeOrgID reads the caller's active organization from the authorized
// request. Zero means "no org context", which every handler treats as a 400
// rather than falling back to a default org.
func activeOrgID(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

// callerUserID reads the acting user. Used as the owner of a team they create.
func callerUserID(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		return uint(ar.Principal.ID)
	}
	return 0
}

// Handler serves the Teams surface.
//
// It holds organization.Service as well as team.Service because team
// membership is a SUBSET of org membership: adding someone to a team who is
// not in the organization would grant team-scope standing to an outsider, and
// under the Platform -> Organization wall the org roster is the only list an
// org admin can see anyway.
type Handler struct {
	teams *team.Service
	orgs  *organization.Service
}

func NewHandler(teams *team.Service, orgs *organization.Service) *Handler {
	return &Handler{teams: teams, orgs: orgs}
}

type teamDTO struct {
	ID             string `json:"id"`
	InternalID     uint   `json:"internal_id"`
	OrganizationID uint   `json:"organization_id"`
	Name           string `json:"name"`
	Slug           string `json:"slug"`
	Description    string `json:"description"`
	OwnerID        *uint  `json:"owner_id"`
	MemberCount    int    `json:"member_count"`
	Archived       bool   `json:"archived"`
	CreatedAt      string `json:"created_at"`

	// Structure. ParentID nil is a root. Depth is the number of
	// ancestors. PathIDs / PathNames / PathSlug run from the root to this
	// team inclusive. DescendantMemberCount is distinct people on this team
	// or any team beneath it; ChildrenCount is direct sub-teams.
	ParentID              *uint     `json:"parent_id"`
	Kind                  *kindDTO  `json:"kind"`
	KindID                uint      `json:"kind_id"`
	Depth                 int       `json:"depth"`
	PathIDs               []uint    `json:"path_ids"`
	PathNames             []string  `json:"path_names"`
	PathSlug              string    `json:"path_slug"`
	ChildrenCount         int       `json:"children_count"`
	DescendantMemberCount int       `json:"descendant_member_count"`
	Children              []teamDTO `json:"children,omitempty"`
}

type kindDTO struct {
	ID             uint   `json:"id"`
	OrganizationID *uint  `json:"organization_id"`
	Key            string `json:"key"`
	Label          string `json:"label"`
	Description    string `json:"description"`
	SortOrder      int    `json:"sort_order"`
	System         bool   `json:"system"`
	Archived       bool   `json:"archived"`
}

func toKindDTO(k team.Kind) kindDTO {
	return kindDTO{ID: k.ID, OrganizationID: k.OrganizationID, Key: k.Key, Label: k.Label, Description: k.Description,
		SortOrder: k.SortOrder, System: k.OrganizationID == nil, Archived: k.ArchivedAt != nil}
}

// structureContext is everything a teamDTO needs beyond the row: the
// organization's tree, its kinds, and the two member counts. Built once per
// request from three queries however many teams are rendered.
type structureContext struct {
	tree        *team.Tree
	kinds       map[uint]team.Kind
	direct      map[uint]int
	descendants map[uint]int
}

func (h *Handler) loadStructure(c *gin.Context, orgID uint, teams []team.Team) *structureContext {
	ctx := c.Request.Context()
	sc := &structureContext{tree: team.NewTree(teams), kinds: map[uint]team.Kind{}, direct: map[uint]int{}, descendants: map[uint]int{}}
	if kinds, err := h.teams.ListKinds(ctx, orgID, true); err == nil {
		for _, k := range kinds {
			sc.kinds[k.ID] = k
		}
	}
	// One roster read answers both member columns (direct and across the
	// subtree). A failure here costs those columns, not the page — the list
	// itself is the navigation and must still render.
	if direct, descendants, err := h.teams.MemberCountsForTree(ctx, orgID, sc.tree); err == nil {
		sc.direct, sc.descendants = direct, descendants
	}
	return sc
}

func (sc *structureContext) dto(t team.Team) teamDTO {
	d := toTeamDTO(t, sc.direct[t.ID])
	if k, ok := sc.kinds[t.KindID]; ok {
		kd := toKindDTO(k)
		d.Kind = &kd
	}
	if n := sc.tree.Node(t.ID); n != nil {
		d.Depth = sc.tree.Depth(t.ID)
		d.PathIDs = sc.tree.PathIDs(t.ID)
		d.PathNames = sc.tree.PathNames(t.ID)
		d.PathSlug = sc.tree.PathSlug(t.ID)
		d.ChildrenCount = len(sc.tree.Children(t.ID))
		d.DescendantMemberCount = sc.descendants[t.ID]
	} else {
		// Archived teams are not in the live tree: path is the team alone.
		d.PathIDs = []uint{t.ID}
		d.PathNames = []string{t.Name}
		d.PathSlug = t.Slug
		d.DescendantMemberCount = sc.direct[t.ID]
	}
	return d
}

// nested renders a node and its children recursively (view=tree).
func (sc *structureContext) nested(n *team.Node) teamDTO {
	d := sc.dto(n.Team)
	d.Children = make([]teamDTO, 0, len(n.Children))
	for _, c := range n.Children {
		d.Children = append(d.Children, sc.nested(c))
	}
	return d
}

type teamMemberDTO struct {
	ID       string `json:"id"`
	TeamID   uint   `json:"team_id"`
	UserID   uint   `json:"user_id"`
	Email    string `json:"email"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	JoinedAt string `json:"joined_at"`
}

func toTeamDTO(t team.Team, memberCount int) teamDTO {
	return teamDTO{
		ID:             t.PublicID,
		InternalID:     t.ID,
		OrganizationID: t.OrganizationID,
		Name:           t.Name,
		Slug:           t.Slug,
		Description:    t.Description,
		OwnerID:        t.OwnerID,
		MemberCount:    memberCount,
		Archived:       t.IsArchived(),
		CreatedAt:      t.CreatedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		ParentID:       t.ParentID,
		KindID:         t.KindID,
		Depth:          t.Depth(),
		PathIDs:        []uint{},
		PathNames:      []string{},
	}
}

func toTeamMemberDTO(m team.MemberView) teamMemberDTO {
	return teamMemberDTO{
		ID:       m.PublicID,
		TeamID:   m.TeamID,
		UserID:   m.UserID,
		Email:    m.Email,
		Name:     m.Name,
		Role:     string(m.Role),
		JoinedAt: m.JoinedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
	}
}

// requireOrg resolves the active org or writes a 400 and returns false.
func requireOrg(c *gin.Context, uuid string) (uint, bool) {
	orgID := activeOrgID(c)
	if orgID == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"no active organization", uuid)
		return 0, false
	}
	return orgID, true
}

// teamIDParam parses :teamId.
func teamIDParam(c *gin.Context, uuid string) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("teamId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid teamId", uuid)
		return 0, false
	}
	return uint(id), true
}

// ListTeams godoc
// @Summary List the active organization's teams
// @Tags admin,teams
// @Produce json
// @Success 200 {object} map[string]any
// @Router /v1/admin/active-org/teams [get]
func (h *Handler) ListTeams(c *gin.Context) {
	orgID, ok := requireOrg(c, "559f6415-b66d-4241-88d3-f15a694714c7")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	includeArchived := c.Query("include_archived") == "true"
	list, err := h.teams.ListTeams(ctx, orgID, includeArchived)
	if err != nil {
		responses.HandleError(c, err, "failed to list teams")
		return
	}
	// The tree is built from LIVE teams only, whatever the archived flag: an
	// archived team renders with itself as its whole path.
	live := list
	if includeArchived {
		live = make([]team.Team, 0, len(list))
		for _, t := range list {
			if !t.IsArchived() {
				live = append(live, t)
			}
		}
	}
	sc := h.loadStructure(c, orgID, live)
	if c.Query("view") == "tree" {
		roots := sc.tree.Roots()
		out := make([]teamDTO, 0, len(roots))
		for _, r := range roots {
			out = append(out, sc.nested(r))
		}
		c.JSON(http.StatusOK, gin.H{"organization_id": orgID, "data": out})
		return
	}
	out := make([]teamDTO, 0, len(list))
	for _, t := range list {
		out = append(out, sc.dto(t))
	}
	c.JSON(http.StatusOK, gin.H{"organization_id": orgID, "data": out})
}

// CreateTeam godoc
// @Summary Create a team in the active organization
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 201 {object} teamDTO
// @Router /v1/admin/active-org/teams [post]
func (h *Handler) CreateTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "816520bf-2b17-4ec7-85f5-14e117bfef5f")
	if !ok {
		return
	}
	var req struct {
		Name        string `json:"name" binding:"required"`
		Description string `json:"description"`
		OwnerUserID uint   `json:"owner_user_id"`
		// Structure: optional parent and kind. Absent parent is a
		// root; absent kind is the default for that position.
		ParentID *uint `json:"parent_id"`
		KindID   uint  `json:"kind_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"f48f2ee3-c4f6-4527-9602-9e4c05d0c211")
		return
	}
	// The creator owns the team unless they nominate someone else, who must
	// already be in the organization.
	owner := req.OwnerUserID
	if owner == 0 {
		owner = callerUserID(c)
	}
	if owner == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"could not determine the team owner", "c6706fc3-8359-429a-8922-0c63a77b6d1d")
		return
	}
	if ok := h.requireOrgMember(c, orgID, owner, "439fc874-9ae9-40a0-965b-ddaed0e85f02"); !ok {
		return
	}

	created, err := h.teams.CreateTeamWithStructure(c.Request.Context(), orgID, owner, team.CreateTeamInput{
		Name: req.Name, Description: req.Description, ParentID: req.ParentID, KindID: req.KindID,
	})
	if err != nil {
		responses.HandleError(c, err, "failed to create team")
		return
	}
	c.JSON(http.StatusCreated, h.singleDTO(c, orgID, *created))
}

// singleDTO renders one team with its structure fields. The extra list read
// is what gives a single-team response its path; it is one indexed query.
func (h *Handler) singleDTO(c *gin.Context, orgID uint, t team.Team) teamDTO {
	list, err := h.teams.ListTeams(c.Request.Context(), orgID, false)
	if err != nil {
		return toTeamDTO(t, h.memberCount(c, orgID, t))
	}
	return h.loadStructure(c, orgID, list).dto(t)
}

// UpdateTeam godoc
// @Summary Rename or re-describe a team
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 200 {object} teamDTO
// @Router /v1/admin/active-org/teams/{teamId} [patch]
func (h *Handler) UpdateTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "e3a48c20-a27e-41b6-98c0-5a031cebec0e")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "c11edcd8-e244-4655-8515-1949bd4eba68")
	if !ok {
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		// KindID relabels the team. Parent is NOT accepted here;
		// moving is its own route with its own checks.
		KindID *uint `json:"kind_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"e31622ff-a89d-4a93-957e-db78d3e4013c")
		return
	}
	updated, err := h.teams.UpdateTeam(c.Request.Context(), orgID, teamID, req.Name, req.Description)
	if err != nil {
		responses.HandleError(c, err, "failed to update team")
		return
	}
	if req.KindID != nil {
		updated, err = h.teams.SetKind(c.Request.Context(), orgID, teamID, *req.KindID)
		if err != nil {
			responses.HandleError(c, err, "failed to update team kind")
			return
		}
	}
	c.JSON(http.StatusOK, h.singleDTO(c, orgID, *updated))
}

// DeleteTeam godoc
// @Summary Delete a team
// @Tags admin,teams
// @Success 204
// @Router /v1/admin/active-org/teams/{teamId} [delete]
func (h *Handler) DeleteTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "fe3731fc-73f1-4892-9dde-f9eb48b80600")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "2de45b0a-e5b4-470d-9ae7-b160989aabcd")
	if !ok {
		return
	}
	if err := h.teams.DeleteTeam(c.Request.Context(), orgID, teamID); err != nil {
		responses.HandleError(c, err, "failed to delete team")
		return
	}
	c.Status(http.StatusNoContent)
}

// ListTeamMembers godoc
// @Summary List a team's members
// @Tags admin,teams
// @Produce json
// @Success 200 {object} map[string]any
// @Router /v1/admin/active-org/teams/{teamId}/members [get]
func (h *Handler) ListTeamMembers(c *gin.Context) {
	orgID, ok := requireOrg(c, "1abaa6d9-db84-4e6b-a0e5-18ea37142d15")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "d62c05a8-c014-46eb-9314-ebb90d1cb35e")
	if !ok {
		return
	}
	var (
		members []team.MemberView
		err     error
	)
	// include_descendants=true lists the rosters of the team AND every team
	// beneath it; each row's team_id says which team the person came through,
	// so the UI can tell a direct member from a transitive one.
	if c.Query("include_descendants") == "true" {
		members, err = h.teams.ListMembersIncludingDescendants(c.Request.Context(), orgID, teamID)
	} else {
		members, err = h.teams.ListMembers(c.Request.Context(), orgID, teamID)
	}
	if err != nil {
		responses.HandleError(c, err, "failed to list team members")
		return
	}
	out := make([]teamMemberDTO, 0, len(members))
	for _, m := range members {
		out = append(out, toTeamMemberDTO(m))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// UpsertTeamMember godoc
// @Summary Add a member to a team or change their role
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 200 {object} map[string]any
// @Router /v1/admin/active-org/teams/{teamId}/members/{userId} [put]
func (h *Handler) UpsertTeamMember(c *gin.Context) {
	orgID, ok := requireOrg(c, "6e184bac-e3ff-4c96-91ba-b8e837592932")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "5b784063-3661-465e-a73b-c07feb1ec6bd")
	if !ok {
		return
	}
	userID64, err := strconv.ParseUint(c.Param("userId"), 10, 64)
	if err != nil || userID64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid userId",
			"a1f0c7d2-9b34-4e58-8c61-3d7a2be05f19")
		return
	}
	var req struct {
		Role string `json:"role" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"b2e1d8c3-0a45-4f69-9d72-4e8b3cf16a20")
		return
	}
	// Team membership is a subset of org membership — see Handler.
	if ok := h.requireOrgMember(c, orgID, uint(userID64), "c3f2e9d4-1b56-4a70-8e83-5f9c4da27b31"); !ok {
		return
	}
	member, err := h.teams.UpsertMember(c.Request.Context(), orgID, teamID, uint(userID64), team.Role(req.Role))
	if err != nil {
		responses.HandleError(c, err, "failed to upsert team member")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":      member.PublicID,
		"team_id": member.TeamID,
		"user_id": member.UserID,
		"role":    string(member.Role),
	})
}

// RemoveTeamMember godoc
// @Summary Remove a member from a team
// @Tags admin,teams
// @Success 204
// @Router /v1/admin/active-org/teams/{teamId}/members/{userId} [delete]
func (h *Handler) RemoveTeamMember(c *gin.Context) {
	orgID, ok := requireOrg(c, "d4a3f0e5-2c67-4b81-9f94-6a0d5eb38c42")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "e5b4a1f6-3d78-4c92-a005-7b1e6fc49d53")
	if !ok {
		return
	}
	userID64, err := strconv.ParseUint(c.Param("userId"), 10, 64)
	if err != nil || userID64 == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid userId",
			"f6c5b207-4e89-4da3-b116-8c2f70d5ae64")
		return
	}
	if err := h.teams.RemoveMember(c.Request.Context(), orgID, teamID, uint(userID64)); err != nil {
		responses.HandleError(c, err, "failed to remove team member")
		return
	}
	c.Status(http.StatusNoContent)
}

// TransferTeamOwnership godoc
// @Summary Transfer a team's ownership to another member
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 200 {object} teamDTO
// @Router /v1/admin/active-org/teams/{teamId}/transfer-ownership [post]
func (h *Handler) TransferTeamOwnership(c *gin.Context) {
	orgID, ok := requireOrg(c, "07d6c318-5f9a-4eb4-c227-9d3081e6bf75")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "18e7d429-60ab-4fc5-d338-ae4192f7c086")
	if !ok {
		return
	}
	var req struct {
		UserID uint `json:"user_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"29f8e53a-71bc-4ad6-e449-bf52a308d197")
		return
	}
	// The service confirms the new owner is on the TEAM; this confirms they
	// are still in the ORGANIZATION. Both are needed, and the team roster
	// alone is not enough: a stale team_members row — from data written
	// before the org-removal cascade existed, or from a race between a
	// concurrent removal and this transfer — would otherwise let ownership
	// land on somebody who has left the organization.
	if ok := h.requireOrgMember(c, orgID, req.UserID, "8ffbe69e-a0bd-45bd-9dd0-33326b769018"); !ok {
		return
	}
	updated, err := h.teams.TransferOwnership(c.Request.Context(), orgID, teamID, req.UserID)
	if err != nil {
		responses.HandleError(c, err, "failed to transfer team ownership")
		return
	}
	c.JSON(http.StatusOK, h.singleDTO(c, orgID, *updated))
}

// memberCount resolves one team's roster size for a single-team response.
//
// These responses used to hardcode 0, which reported every team as empty
// regardless of its real roster — harmless while no caller read the field, and
// a trap for the first one that did. Failing to count degrades to 0 rather
// than failing the write that already succeeded.
func (h *Handler) memberCount(c *gin.Context, orgID uint, t team.Team) int {
	counts, err := h.teams.MemberCounts(c.Request.Context(), orgID, []team.Team{t})
	if err != nil {
		return 0
	}
	return counts[t.ID]
}

// requireOrgMember writes a 400 and returns false when userID is not in the
// organization.
func (h *Handler) requireOrgMember(c *gin.Context, orgID, userID uint, uuid string) bool {
	member, err := h.orgs.GetMembership(c.Request.Context(), orgID, userID)
	if err != nil {
		responses.HandleError(c, err, "failed to verify organization membership")
		return false
	}
	if member == nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"the user must be a member of this organization", uuid)
		return false
	}
	return true
}
