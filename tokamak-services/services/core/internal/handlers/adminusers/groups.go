package adminusers

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/application/audit"
)

type AdminGroupHandler struct {
	audit *audit.AdminAuditLogger
}

func NewAdminGroupHandler(auditLogger *audit.AdminAuditLogger) *AdminGroupHandler {
	return &AdminGroupHandler{
		audit: auditLogger,
	}
}

func (h *AdminGroupHandler) ListGroups(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) GetGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) CreateGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) UpdateGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) DeleteGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) GetGroupMembers(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) AddUserToGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) RemoveUserFromGroup(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) GetGroupFeatureFlags(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) SetGroupFeatureFlags(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) EnableGroupFeatureFlag(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}

func (h *AdminGroupHandler) DisableGroupFeatureFlag(c *gin.Context) {
	c.JSON(http.StatusNotImplemented, gin.H{"error": "group management via external IdP removed"})
}
