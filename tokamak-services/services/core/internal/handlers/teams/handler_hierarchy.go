package teams

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/responses"
)

// MoveTeam godoc
// @Summary Move a team (and its sub-teams) under another team, or to the top level
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 200 {object} teamDTO
// @Router /v1/admin/active-org/teams/{teamId}/move [post]
func (h *Handler) MoveTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "0a1b2c3d-4e5f-4a6b-8c7d-8e9f0a1b2c31")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "1b2c3d4e-5f6a-4b7c-8d8e-9f0a1b2c3d42")
	if !ok {
		return
	}
	var req struct {
		// ParentID nil or 0 makes the team top-level.
		ParentID *uint `json:"parent_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"2c3d4e5f-6a7b-4c8d-8e9f-0a1b2c3d4e53")
		return
	}
	moved, err := h.teams.MoveTeam(c.Request.Context(), orgID, teamID, req.ParentID)
	if err != nil {
		responses.HandleError(c, err, "failed to move team")
		return
	}
	c.JSON(http.StatusOK, h.singleDTO(c, orgID, *moved))
}

// ArchiveTeam godoc
// @Summary Archive a team (hidden, name released, keys keep working)
// @Tags admin,teams
// @Produce json
// @Success 200 {object} teamDTO
// @Router /v1/admin/active-org/teams/{teamId}/archive [post]
func (h *Handler) ArchiveTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "3d4e5f6a-7b8c-4d9e-8f0a-1b2c3d4e5f64")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "4e5f6a7b-8c9d-4e0f-8a1b-2c3d4e5f6a75")
	if !ok {
		return
	}
	t, err := h.teams.ArchiveTeam(c.Request.Context(), orgID, teamID)
	if err != nil {
		responses.HandleError(c, err, "failed to archive team")
		return
	}
	c.JSON(http.StatusOK, h.singleDTO(c, orgID, *t))
}

// UnarchiveTeam godoc
// @Summary Bring an archived team back
// @Tags admin,teams
// @Produce json
// @Success 200 {object} teamDTO
// @Router /v1/admin/active-org/teams/{teamId}/unarchive [post]
func (h *Handler) UnarchiveTeam(c *gin.Context) {
	orgID, ok := requireOrg(c, "5f6a7b8c-9d0e-4f1a-8b2c-3d4e5f6a7b86")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "6a7b8c9d-0e1f-4a2b-8c3d-4e5f6a7b8c97")
	if !ok {
		return
	}
	t, err := h.teams.UnarchiveTeam(c.Request.Context(), orgID, teamID)
	if err != nil {
		responses.HandleError(c, err, "failed to unarchive team")
		return
	}
	c.JSON(http.StatusOK, h.singleDTO(c, orgID, *t))
}

// DeleteImpact godoc
// @Summary What deleting a team would touch
// @Tags admin,teams
// @Produce json
// @Success 200 {object} map[string]any
// @Router /v1/admin/active-org/teams/{teamId}/delete-impact [get]
func (h *Handler) DeleteImpact(c *gin.Context) {
	orgID, ok := requireOrg(c, "7b8c9d0e-1f2a-4b3c-8d4e-5f6a7b8c9da8")
	if !ok {
		return
	}
	teamID, ok := teamIDParam(c, "8c9d0e1f-2a3b-4c4d-8e5f-6a7b8c9d0eb9")
	if !ok {
		return
	}
	impact, err := h.teams.DeleteImpact(c.Request.Context(), orgID, teamID)
	if err != nil {
		responses.HandleError(c, err, "failed to compute delete impact")
		return
	}
	children := make([]gin.H, 0, len(impact.Children))
	for _, ch := range impact.Children {
		children = append(children, gin.H{"internal_id": ch.ID, "name": ch.Name, "slug": ch.Slug})
	}
	c.JSON(http.StatusOK, gin.H{
		"team_id":                 impact.Team.ID,
		"name":                    impact.Team.Name,
		"children":                children,
		"direct_members":          impact.DirectMembers,
		"descendant_members":      impact.DescendantMembers,
		"attributed_keys_unknown": impact.AttributedKeysUnknown,
		"blocked":                 len(impact.Children) > 0,
	})
}

// ListKinds godoc
// @Summary List the team kinds (system plus the organization's own)
// @Tags admin,teams
// @Produce json
// @Success 200 {object} map[string]any
// @Router /v1/admin/active-org/team-kinds [get]
func (h *Handler) ListKinds(c *gin.Context) {
	orgID, ok := requireOrg(c, "9d0e1f2a-3b4c-4d5e-8f6a-7b8c9d0e1fca")
	if !ok {
		return
	}
	kinds, err := h.teams.ListKinds(c.Request.Context(), orgID, c.Query("include_archived") == "true")
	if err != nil {
		responses.HandleError(c, err, "failed to list team kinds")
		return
	}
	out := make([]kindDTO, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, toKindDTO(k))
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// CreateKind godoc
// @Summary Add an organization-defined team kind
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 201 {object} kindDTO
// @Router /v1/admin/active-org/team-kinds [post]
func (h *Handler) CreateKind(c *gin.Context) {
	orgID, ok := requireOrg(c, "0e1f2a3b-4c5d-4e6f-8a7b-8c9d0e1f2adb")
	if !ok {
		return
	}
	var req struct {
		Key         string `json:"key" binding:"required"`
		Label       string `json:"label" binding:"required"`
		Description string `json:"description"`
		SortOrder   int    `json:"sort_order"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"1f2a3b4c-5d6e-4f7a-8b8c-9d0e1f2a3bec")
		return
	}
	k, err := h.teams.CreateKind(c.Request.Context(), orgID, req.Key, req.Label, req.Description, req.SortOrder)
	if err != nil {
		responses.HandleError(c, err, "failed to create team kind")
		return
	}
	c.JSON(http.StatusCreated, toKindDTO(*k))
}

func kindIDParam(c *gin.Context, uuid string) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("kindId"), 10, 64)
	if err != nil || id == 0 {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, "invalid kindId", uuid)
		return 0, false
	}
	return uint(id), true
}

// UpdateKind godoc
// @Summary Relabel an organization-defined team kind
// @Tags admin,teams
// @Accept json
// @Produce json
// @Success 200 {object} kindDTO
// @Router /v1/admin/active-org/team-kinds/{kindId} [patch]
func (h *Handler) UpdateKind(c *gin.Context) {
	orgID, ok := requireOrg(c, "2a3b4c5d-6e7f-4a8b-8c9d-0e1f2a3b4cfd")
	if !ok {
		return
	}
	kindID, ok := kindIDParam(c, "3b4c5d6e-7f8a-4b9c-8d0e-1f2a3b4c5d0e")
	if !ok {
		return
	}
	var req struct {
		Label       *string `json:"label"`
		Description *string `json:"description"`
		SortOrder   *int    `json:"sort_order"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation, err.Error(),
			"4c5d6e7f-8a9b-4c0d-8e1f-2a3b4c5d6e1f")
		return
	}
	k, err := h.teams.UpdateKind(c.Request.Context(), orgID, kindID, req.Label, req.Description, req.SortOrder)
	if err != nil {
		responses.HandleError(c, err, "failed to update team kind")
		return
	}
	c.JSON(http.StatusOK, toKindDTO(*k))
}

// ArchiveKind godoc
// @Summary Retire an organization-defined team kind no live team uses
// @Tags admin,teams
// @Success 204
// @Router /v1/admin/active-org/team-kinds/{kindId} [delete]
func (h *Handler) ArchiveKind(c *gin.Context) {
	orgID, ok := requireOrg(c, "5d6e7f8a-9b0c-4d1e-8f2a-3b4c5d6e7f20")
	if !ok {
		return
	}
	kindID, ok := kindIDParam(c, "6e7f8a9b-0c1d-4e2f-8a3b-4c5d6e7f8a31")
	if !ok {
		return
	}
	if err := h.teams.ArchiveKind(c.Request.Context(), orgID, kindID); err != nil {
		responses.HandleError(c, err, "failed to archive team kind")
		return
	}
	c.Status(http.StatusNoContent)
}

var _ = team.MaxDepth
