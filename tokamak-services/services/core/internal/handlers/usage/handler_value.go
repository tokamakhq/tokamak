package usage

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// ValueReader is the slice of the outcome service the analytics family needs:
// the value view for one scope and window.
type ValueReader interface {
	Value(ctx context.Context, q tokenusage.AnalyticsQuery) (*outcome.ValueReport, error)
}

// AnalyticsValue serves GET {surface}/analytics/value: the window's metered
// spend read against the outcomes reported inside the same scope — spend per
// outcome, cost per thousand lines changed, the share of spend an outcome
// explains — by kind and by workload class, with the newest outcomes.
//
// It is one more route of the family, so it is mounted at every level with
// that level's gate: a member sees the value of their own spend, an org admin
// the organization's, the platform every organization's aggregate. Model and
// provider filters are refused (400): an outcome is produced by a workflow,
// not by one model, and a value view filtered to one model would divide that
// model's spend by outcomes it only partly produced.
// @Summary Outcome value and attributed usage costs
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start (YYYY-MM-DD or RFC3339), default 7 days ago"
// @Param end_date query string false "End (YYYY-MM-DD or RFC3339), default now"
// @Param api_key_id query string false "API key UUID or 'none'"
// @Param user_id query string false "Member user id (org, team and platform surfaces)"
// @Param team_id query string false "Team id or 'none' (org surfaces)"
// @Param organization_id query string false "Organization id or 'none' (platform surface)"
// @Success 200 {object} outcome.ValueReport
// @Failure 400 {object} object "Invalid query; model and provider filters are unsupported"
// @Failure 503 {object} object "Outcome reader unavailable"
// @Router /v1/usage/me/analytics/value [get]
// @Router /v1/usage/teams/{teamId}/analytics/value [get]
// @Router /v1/usage/active-org/analytics/value [get]
// @Router /v1/admin/active-org/usage/analytics/value [get]
// @Router /v1/admin/analytics/value [get]
func (h *UsageHandler) AnalyticsValue(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		if h.valueReader == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "outcome reporting is not configured on this deployment"})
			return
		}
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		report, err := h.valueReader.Value(c.Request.Context(), q)
		if err != nil {
			responses.HandleError(c, err, "failed to read the value view")
			return
		}
		c.JSON(http.StatusOK, report)
	}
}
