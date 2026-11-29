package usage

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/focus"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// AnalyticsExportFocus serves GET {surface}/export/focus: the surface's usage
// for the window as a FOCUS 1.2 dataset, CSV by default or JSON with
// ?format=json. Same scope resolution and window rules as the surface's other
// analytics routes, so what a caller may export is exactly what they may view.
// @Summary Export usage rollups in FOCUS 1.2 shape
// @Description Source-level export contract; deployment availability requires separate verification. CSV is the default; format=json or Accept: application/json selects a JSON envelope.
// @Tags Usage
// @Produce text/csv,json
// @Security BearerAuth
// @Param start_date query string false "Start (YYYY-MM-DD or RFC3339), default 7 days ago"
// @Param end_date query string false "End (YYYY-MM-DD or RFC3339), default now"
// @Param format query string false "Export format" Enums(csv,json)
// @Param model query string false "Exact public model id"
// @Param provider query string false "Exact provider"
// @Param api_key_id query string false "API key UUID or 'none'"
// @Param user_id query string false "Member user id (org, team and platform surfaces)"
// @Param team_id query string false "Team id or 'none' (org surfaces)"
// @Param organization_id query string false "Organization id or 'none' (platform surface)"
// @Success 200 {object} object "CSV text or JSON envelope with rows, count, truncated, generated_at and period"
// @Failure 400 {object} object "Invalid query or export format"
// @Router /v1/usage/me/analytics/export/focus [get]
// @Router /v1/usage/teams/{teamId}/analytics/export/focus [get]
// @Router /v1/usage/active-org/analytics/export/focus [get]
// @Router /v1/admin/active-org/usage/analytics/export/focus [get]
// @Router /v1/admin/analytics/export/focus [get]
func (h *UsageHandler) AnalyticsExportFocus(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		rows, err := h.usageService.GetDailyExportRows(c.Request.Context(), q)
		if err != nil {
			responses.HandleError(c, err, "failed to read usage for export")
			return
		}
		inputs := h.focusInputs(c, rows)
		out := focus.Build(inputs)

		format := strings.ToLower(strings.TrimSpace(c.Query("format")))
		if format == "" && strings.Contains(c.GetHeader("Accept"), "application/json") {
			format = "json"
		}
		switch format {
		case "", "csv":
			c.Header("Content-Type", "text/csv; charset=utf-8")
			c.Header("Content-Disposition", `attachment; filename="`+focus.Filename(q.StartDate, q.EndDate, "csv")+`"`)
			c.Header("X-Focus-Version", "1.2")
			c.Status(http.StatusOK)
			if err := focus.WriteCSV(c.Writer, out); err != nil {
				_ = c.Error(err)
			}
		case "json":
			c.Header("X-Focus-Version", "1.2")
			c.JSON(http.StatusOK, gin.H{
				"rows": out, "count": len(out), "truncated": len(rows) >= tokenusage.MaxExportRows,
				"generated_at": time.Now().UTC(), "period": tokenusage.Period{StartDate: q.StartDate, EndDate: q.EndDate},
			})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "format must be csv or json"})
		}
	}
}

// focusInputs resolves the names the rollups do not carry — the organization's
// public id and name, the team's name — once per distinct id, then maps rows.
func (h *UsageHandler) focusInputs(c *gin.Context, rows []tokenusage.DailyExportRow) []focus.Input {
	ctx := c.Request.Context()
	orgs := map[int64][2]string{}
	teams := map[int64]string{}
	for _, r := range rows {
		if r.OrganizationID > 0 {
			if _, seen := orgs[r.OrganizationID]; !seen {
				orgs[r.OrganizationID] = [2]string{"", ""}
				if h.orgDirectory != nil {
					if org, err := h.orgDirectory.GetOrganizationByID(ctx, uint(r.OrganizationID)); err == nil && org != nil {
						orgs[r.OrganizationID] = [2]string{org.PublicID, org.Name}
					}
				}
			}
			if r.TeamID > 0 {
				if _, seen := teams[r.TeamID]; !seen && h.teamService != nil {
					teams[r.TeamID] = ""
					if list, err := h.teamService.ListTeams(ctx, uint(r.OrganizationID), true); err == nil {
						for _, t := range list {
							teams[int64(t.ID)] = t.Name //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
						}
					}
				}
			}
		}
	}
	out := make([]focus.Input, 0, len(rows))
	for _, r := range rows {
		in := focus.Input{
			Day:              r.Day,
			OrganizationID:   r.OrganizationID,
			TeamID:           r.TeamID,
			Model:            r.Model,
			Provider:         r.Provider,
			PromptTokens:     r.PromptTokens,
			CompletionTokens: r.CompletionTokens,
			TotalTokens:      r.TotalTokens,
			RequestCount:     r.RequestCount,
			PriceCharged:     r.EstimatedCostUSD,
		}
		if r.APIKeyID != "" && r.APIKeyID != tokenusage.UnattributedKeySentinel {
			in.APIKeyID = r.APIKeyID
		}
		if names, ok := orgs[r.OrganizationID]; ok {
			in.OrganizationPublicID, in.OrganizationName = names[0], names[1]
		}
		if name, ok := teams[r.TeamID]; ok {
			in.TeamName = name
		}
		out = append(out, in)
	}
	return out
}
