package usage

import (
	"context"
	"errors"
	"github.com/gin-gonic/gin"
	"net/http"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/toolinsights"
	"tokamak/core/internal/responses"
)

type ToolReader interface {
	Report(context.Context, tokenusage.AnalyticsQuery) (*toolinsights.Report, error)
}

// AnalyticsTools serves the same authenticated scope as the other analytics views.
// @Summary Tool adoption, authoritative inference usage and reported client activity
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start time; maximum elapsed window 92 days"
// @Param end_date query string false "End time"
// @Success 200 {object} toolinsights.Report
// @Failure 400 {object} object
// @Router /v1/usage/me/analytics/tools [get]
// @Router /v1/usage/teams/{teamId}/analytics/tools [get]
// @Router /v1/usage/active-org/analytics/tools [get]
// @Router /v1/admin/active-org/usage/analytics/tools [get]
// @Router /v1/admin/analytics/tools [get]
func (h *UsageHandler) AnalyticsTools(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		if !reliabilityWindowOK(c, q) {
			return
		}
		if h.toolReader == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tool insights unavailable"})
			return
		}
		report, err := h.toolReader.Report(c.Request.Context(), q)
		if errors.Is(err, toolinsights.ErrWindow) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err != nil {
			responses.HandleError(c, err, "failed to read tool insights")
			return
		}
		c.JSON(http.StatusOK, report)
	}
}
