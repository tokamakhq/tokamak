package usage

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/routinginsights"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// RoutingReader answers the routing quality report.
type RoutingReader interface {
	Report(ctx context.Context, q tokenusage.AnalyticsQuery, g routinginsights.Granularity, opts routinginsights.Options) (*routinginsights.Report, error)
}

// AnalyticsRouting serves GET {surface}/routing: the `tokamak/auto` routing
// quality report for the surface's scope — where auto-routed requests went and
// why, what they cost beside the always-strongest-tier baseline, the
// classifier's health, error, truncation and latency per tier and model, and
// how often a follow-up corrected the route before it. Aggregates, so it
// mounts on every surface; only where the surface exposes the /requests
// listing does it also name the latest corrected follow-ups one by one.
//
// @Summary Auto-routing quality report
// @Description Reads each auto-routed request's routing record (token_usage.routing_decision.model_route); windows up to 92 days. Savings compare the served cost with the same tokens priced at the strongest tier's first candidate, over the requests where both prices are catalog prices.
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start (YYYY-MM-DD or RFC3339), default 7 days ago"
// @Param end_date query string false "End (YYYY-MM-DD or RFC3339), default now"
// @Param granularity query string false "Series bucket: hour or day; default hour up to 3 days, else day"
// @Param model query string false "Exact public model id (the served model)"
// @Param provider query string false "Exact provider"
// @Param api_key_id query string false "API key UUID or 'none'"
// @Param user_id query string false "Member user id (org, team and platform surfaces)"
// @Param team_id query string false "Team id or 'none' (org surfaces)"
// @Param organization_id query string false "Organization id or 'none' (platform surface)"
// @Success 200 {object} routinginsights.Report
// @Failure 400 {object} object "Invalid query or window too large"
// @Router /v1/usage/me/analytics/routing [get]
// @Router /v1/usage/teams/{teamId}/analytics/routing [get]
// @Router /v1/usage/active-org/analytics/routing [get]
// @Router /v1/admin/active-org/usage/analytics/routing [get]
// @Router /v1/admin/analytics/routing [get]
func (h *UsageHandler) AnalyticsRouting(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		var g routinginsights.Granularity
		switch strings.TrimSpace(c.Query("granularity")) {
		case "":
			g = routinginsights.DefaultGranularity(q.StartDate, q.EndDate)
		case string(routinginsights.GranularityHour):
			g = routinginsights.GranularityHour
		case string(routinginsights.GranularityDay):
			g = routinginsights.GranularityDay
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "granularity must be hour or day"})
			return
		}
		if h.routingReader == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "the routing report is unavailable"})
			return
		}
		// The corrected follow-ups one by one only where the surface lists
		// individual requests anyway; elsewhere the report stays aggregates.
		report, err := h.routingReader.Report(c.Request.Context(), q, g, routinginsights.Options{RecentCorrections: s.requests})
		if errors.Is(err, routinginsights.ErrWindow) {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err != nil {
			responses.HandleError(c, err, "failed to read the routing report")
			return
		}
		c.JSON(http.StatusOK, report)
	}
}
