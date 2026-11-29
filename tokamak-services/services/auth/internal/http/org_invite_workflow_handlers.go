package httpapi

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"tokamak/auth/internal/application"
)

func handleInternalUpdateOrgInviteTeams(c *gin.Context, svc *application.InviteService, tokens *application.ServiceTokenService, id string) {
	if _, ok := requireServiceToken(c, tokens, internalInviteAudience); !ok {
		return
	}
	orgID, ok := orgIDQuery(c)
	if !ok {
		return
	}
	var request struct {
		TeamIDs *[]int64 `json:"team_ids"`
	}
	if err := c.ShouldBindJSON(&request); err != nil || request.TeamIDs == nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "invalid_teams", "error": "team_ids is required"})
		return
	}
	row, err := svc.UpdateOrgInviteTeams(c.Request.Context(), orgID, strings.TrimSpace(id), *request.TeamIDs)
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to update invitation teams")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteView(row, false)})
}

func handleInternalDeliverOrgInvite(c *gin.Context, svc *application.InviteService, tokens *application.ServiceTokenService, id string) {
	if _, ok := requireServiceToken(c, tokens, internalInviteAudience); !ok {
		return
	}
	orgID, ok := orgIDQuery(c)
	if !ok {
		return
	}
	row, err := svc.DeliverOrgInvite(c.Request.Context(), orgID, strings.TrimSpace(id))
	if err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to retry invitation delivery")
		c.JSON(status, payload)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": toOrgInviteView(row, false)})
}

func handleInternalCompleteOrgInvite(c *gin.Context, svc *application.InviteService, tokens *application.ServiceTokenService) {
	if _, ok := requireServiceToken(c, tokens, internalInviteAudience); !ok {
		return
	}
	var request struct {
		Token  string `json:"token"`
		UserID int64  `json:"user_id"`
	}
	if err := c.ShouldBindJSON(&request); err != nil || strings.TrimSpace(request.Token) == "" || request.UserID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token and accepting user_id are required"})
		return
	}
	if err := svc.CompleteOrgInviteAcceptance(c.Request.Context(), request.Token, request.UserID); err != nil {
		status, payload := orgInviteErrorResponse(err, "failed to complete invitation acceptance")
		c.JSON(status, payload)
		return
	}
	c.Status(http.StatusNoContent)
}
