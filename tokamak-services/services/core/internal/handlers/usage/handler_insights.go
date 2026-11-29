package usage

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/insightsummary"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// The Insights redesign adds the People table, the daily trend, the
// Advanced-depth insights and the generated summaries to the sessions family.
// Every route here shares handler_sessions.go's rules: the surface's scope,
// the organization's `insights` switch, no provider/agent filters, ≤92-day
// windows. The summary routes additionally consult the organization's
// `insights_prompt_summaries` switch and answer 503 when the organization has no
// summary model (a platform administrator picks its internal model in the
// console; TOKAMAK_INSIGHTS_SUMMARY_MODEL is the deployment default).

// SummaryReader answers the generated-text views. The insightsummary service is
// the one implementation; tests stub it.
type SummaryReader interface {
	// Enabled reports that a generator is constructed at all.
	Enabled() bool
	// EnabledFor reports that the organization has a model to summarise with:
	// the internal model chosen for it in the console, or a deployment default.
	EnabledFor(ctx context.Context, organizationID uint) bool
	SessionSummary(ctx context.Context, organizationID uint, sessionID string) (*insightsummary.SessionSummary, error)
	Digest(ctx context.Context, req insightsummary.DigestRequest) (*insightsummary.Digest, error)
}

// PeopleReader is the SessionReader extension for the redesign; the
// clientsessions service satisfies both.
type PeopleReader interface {
	Members(ctx context.Context, q tokenusage.AnalyticsQuery, sortBy string, tzOffsetMinutes int) (*clientsessions.MembersPage, error)
	Series(ctx context.Context, q tokenusage.AnalyticsQuery, tzOffsetMinutes int) (*clientsessions.ActivitySeries, error)
	Insights(ctx context.Context, q tokenusage.AnalyticsQuery) (*clientsessions.Insights, error)
}

func (h *UsageHandler) peopleReader(c *gin.Context) (PeopleReader, bool) {
	pr, ok := h.sessionReader.(PeopleReader)
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session activity unavailable"})
		return nil, false
	}
	return pr, true
}

// SessionsMembers serves the People table.
// @Summary Members with client sessions in scope: activity, output, cost and a daily sparkline
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param sort query string false "active (default) | cost | prompts | last_seen | errors | sessions"
// @Param tz_offset query int false "Caller UTC offset in minutes"
// @Success 200 {object} clientsessions.MembersPage
// @Failure 400 {object} map[string]string
func (h *UsageHandler) SessionsMembers(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		pr, ok := h.peopleReader(c)
		if !ok {
			return
		}
		sortBy := strings.TrimSpace(c.Query("sort"))
		if sortBy != "" && !clientsessions.MembersSort[sortBy] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sort must be active, cost, prompts, last_seen, errors or sessions"})
			return
		}
		page, err := pr.Members(c.Request.Context(), q, sortBy, parseTZOffset(c))
		if err != nil {
			sessionError(c, err, "failed to read member activity")
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

// SessionsSeries serves the daily active-time trend against the previous window.
// @Summary Client session activity per local day, this window and the previous one
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param tz_offset query int false "Caller UTC offset in minutes"
// @Success 200 {object} clientsessions.ActivitySeries
func (h *UsageHandler) SessionsSeries(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		pr, ok := h.peopleReader(c)
		if !ok {
			return
		}
		series, err := pr.Series(c.Request.Context(), q, parseTZOffset(c))
		if err != nil {
			sessionError(c, err, "failed to read activity series")
			return
		}
		c.JSON(http.StatusOK, series)
	}
}

// SessionsInsights serves the Advanced-depth breakdowns.
// @Summary Client session insights: by team, model and tool, distributions, reliability
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Success 200 {object} clientsessions.Insights
func (h *UsageHandler) SessionsInsights(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		pr, ok := h.peopleReader(c)
		if !ok {
			return
		}
		in, err := pr.Insights(c.Request.Context(), q)
		if err != nil {
			sessionError(c, err, "failed to read activity insights")
			return
		}
		c.JSON(http.StatusOK, in)
	}
}

// summariesEnabled applies the switches a summary read needs on top of the
// surface gate: a constructed generator (503 otherwise), the organization's
// insights_prompt_summaries feature (403 otherwise) and a model for that
// organization (503 otherwise, naming the fix). The organization is the
// resolved scope's, never a request parameter.
func (h *UsageHandler) summariesEnabled(c *gin.Context, orgID *uint) bool {
	if h.summaryReader == nil || !h.summaryReader.Enabled() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "prompt summaries are not configured on this deployment", "code": "summaries_unavailable"})
		return false
	}
	if orgID == nil || *orgID == 0 || h.orgDirectory == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "prompt summaries need an organization scope", "code": "summaries_disabled"})
		return false
	}
	on, err := h.orgDirectory.FeatureEnabled(c.Request.Context(), *orgID, organization.FeatureInsightsPromptSummaries)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve organization features")
		return false
	}
	if !on {
		c.JSON(http.StatusForbidden, gin.H{"error": "prompt summaries are switched off for this organization", "code": "summaries_disabled"})
		return false
	}
	if !h.summaryReader.EnabledFor(c.Request.Context(), *orgID) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no summary model is selected for this organization: a platform administrator picks its internal model in the platform console", "code": "summaries_unavailable"})
		return false
	}
	return true
}

func summaryError(c *gin.Context, err error, msg string) {
	switch {
	case errors.Is(err, insightsummary.ErrUnavailable), errors.Is(err, insightsummary.ErrNoModel):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error(), "code": "summaries_unavailable"})
	case errors.Is(err, insightsummary.ErrNoPrompts):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error(), "code": "summary_no_prompts"})
	case errors.Is(err, insightsummary.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "no summary for this session yet", "code": "summary_pending"})
	case errors.Is(err, insightsummary.ErrWindow), errors.Is(err, insightsummary.ErrScope):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		responses.HandleError(c, err, msg)
	}
}

// SessionSummaryDetail returns one session's generated summary. The session
// must lie inside the surface's scope (the same 404 rule as the detail read),
// so a row id never confirms another scope's session.
// @Summary One client session's generated summary
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param sessionId path string true "Session row id"
// @Success 200 {object} insightsummary.SessionSummary
// @Failure 404 {object} map[string]string
func (h *UsageHandler) SessionSummaryDetail(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := h.sessionScope(c, s)
		if !ok {
			return
		}
		if !h.summariesEnabled(c, scope.OrganizationID) {
			return
		}
		id := strings.TrimSpace(c.Param("sessionId"))
		if _, err := h.sessionReader.Get(c.Request.Context(), scope, id); err != nil {
			sessionError(c, err, "failed to read session")
			return
		}
		sum, err := h.summaryReader.SessionSummary(c.Request.Context(), *scope.OrganizationID, id)
		if err != nil {
			summaryError(c, err, "failed to read session summary")
			return
		}
		c.JSON(http.StatusOK, sum)
	}
}

// digestRequest maps the surface's resolved query onto a digest scope: a
// user_id filter is the member digest, a team_id filter the team digest,
// neither is the organization's. Any other narrowing (model, key) is refused
// — a digest is about people and teams, not a slice of their traffic.
func digestRequest(c *gin.Context, q tokenusage.AnalyticsQuery, regenerate bool) (insightsummary.DigestRequest, bool) {
	if q.Scope.OrganizationID == nil || *q.Scope.OrganizationID == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "digests need an organization scope", "code": "summaries_disabled"})
		return insightsummary.DigestRequest{}, false
	}
	if q.Scope.Model != "" || q.Scope.APIKeyID != "" || q.Scope.Client != "" || q.Scope.Tag != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "model, api_key_id, client and tag filters are not available for digests"})
		return insightsummary.DigestRequest{}, false
	}
	// One scope per digest: a member digest inside a team is not a shape this
	// answers, and silently preferring one filter would report the other as
	// applied (R3, the same rule as the ignored-filter 400 above).
	if q.Scope.UserID != "" && q.Scope.TeamID != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "a digest is about one member or one team, not both; pass user_id or team_id"})
		return insightsummary.DigestRequest{}, false
	}
	req := insightsummary.DigestRequest{OrganizationID: *q.Scope.OrganizationID, ScopeKind: insightsummary.ScopeOrg, Start: q.StartDate, End: q.EndDate, Regenerate: regenerate, TZOffsetMinutes: parseTZOffset(c)}
	switch {
	case q.Scope.UserID != "":
		id, err := strconv.ParseUint(q.Scope.UserID, 10, 32)
		if err != nil || id == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a numeric user id"})
			return insightsummary.DigestRequest{}, false
		}
		req.ScopeKind, req.ScopeID = insightsummary.ScopeMember, uint(id)
	case q.Scope.TeamID != nil && *q.Scope.TeamID != 0:
		req.ScopeKind, req.ScopeID = insightsummary.ScopeTeam, *q.Scope.TeamID
	}
	return req, true
}

// ActivityDigest serves the generated narrative for the scope and window.
// @Summary Generated digest of what the scope worked on in the window
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param user_id query int false "Member digest"
// @Param team_id query int false "Team digest"
// @Param tz_offset query int false "Caller UTC offset in minutes"
// @Success 200 {object} insightsummary.Digest
// @Failure 403 {object} map[string]string
// @Failure 503 {object} map[string]string
func (h *UsageHandler) ActivityDigest(s analyticsSurface) gin.HandlerFunc {
	return h.digest(s, false)
}

// ActivityDigestRegenerate discards the cached digest and generates a new one.
// @Summary Regenerate the digest for the scope and window
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Success 200 {object} insightsummary.Digest
func (h *UsageHandler) ActivityDigestRegenerate(s analyticsSurface) gin.HandlerFunc {
	return h.digest(s, true)
}

func (h *UsageHandler) digest(s analyticsSurface, regenerate bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		if !h.summariesEnabled(c, q.Scope.OrganizationID) {
			return
		}
		req, ok := digestRequest(c, q, regenerate)
		if !ok {
			return
		}
		d, err := h.summaryReader.Digest(c.Request.Context(), req)
		if err != nil {
			summaryError(c, err, "failed to build digest")
			return
		}
		c.JSON(http.StatusOK, d)
	}
}
