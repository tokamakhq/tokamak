package usage

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// AnalyticsCostToServe serves GET {surface}/cost-to-serve: the price charged
// beside the estimated provider cost, and the estimated margin, for the
// surface's scope and window.
//
// It is registered only on surfaces whose caller has administrative standing
// (the platform surface and the organization-admin surface). A member's own
// analytics never carries it: what the platform pays its providers is the
// platform's figure, not the member's.
// @Summary Usage charges and estimated provider cost
// @Description Administrative cost view using catalog-derived provider estimates, not supplier invoices. Limited to the same maximum window as reliability analytics.
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start (YYYY-MM-DD or RFC3339), default 7 days ago"
// @Param end_date query string false "End (YYYY-MM-DD or RFC3339), default now"
// @Param model query string false "Exact public model id"
// @Param provider query string false "Exact provider"
// @Param api_key_id query string false "API key UUID or 'none'"
// @Param user_id query string false "Member user id"
// @Param team_id query string false "Team id or 'none' (org surface)"
// @Param organization_id query string false "Organization id or 'none' (platform surface)"
// @Success 200 {object} tokenusage.AnalyticsCostToServe
// @Failure 400 {object} object "Invalid query or window too large"
// @Router /v1/admin/active-org/usage/analytics/cost-to-serve [get]
// @Router /v1/admin/analytics/cost-to-serve [get]
func (h *UsageHandler) AnalyticsCostToServe(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		// The same window rule as reliability: this reads the fact table, and a
		// year of rows is not an interactive query. Its own message, though — the
		// caller asked about cost to serve, not reliability.
		if !tokenusage.ReliabilityAvailable(q.StartDate, q.EndDate) {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
				"cost to serve is read per request and is available for windows up to %d days; narrow the window",
				int(tokenusage.MaxReliabilitySpan.Hours()/24))})
			return
		}
		out, err := h.usageService.GetAnalyticsCostToServe(c.Request.Context(), q)
		if err != nil {
			responses.HandleError(c, err, "failed to get cost to serve")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}
