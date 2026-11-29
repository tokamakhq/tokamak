package usage

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// SessionReader answers the Insights views — client sessions reconstructed from
// nonbilling telemetry — for the scope an analytics surface resolved. The
// clientsessions service is the one implementation; tests stub it.
type SessionReader interface {
	Summary(ctx context.Context, q tokenusage.AnalyticsQuery, roster clientsessions.Roster) (*clientsessions.Summary, error)
	SummaryWithRoster(ctx context.Context, q tokenusage.AnalyticsQuery, roster clientsessions.Roster, tzOffsetMinutes int) (*clientsessions.Summary, error)
	List(ctx context.Context, q tokenusage.AnalyticsQuery, opts clientsessions.ListOptions) (*clientsessions.Page, error)
	Get(ctx context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Session, error)
	Timeline(ctx context.Context, scope tokenusage.AnalyticsScope, id string) (*clientsessions.Timeline, error)
	Heatmap(ctx context.Context, q tokenusage.AnalyticsQuery, grain clientsessions.Grain, tzOffsetMinutes int, roster clientsessions.Roster) (*clientsessions.Heatmap, error)
}

// sessionQuery is parseAnalyticsQuery plus the sessions family's own rules:
// the telemetry has no provider or agent dimension, so those filters are a
// 400 here even on a surface that honours them for usage (R3: a silently
// ignored filter reports the wrong number as the answer).
func (h *UsageHandler) sessionQuery(c *gin.Context, s analyticsSurface) (tokenusage.AnalyticsQuery, bool) {
	q, ok := h.parseAnalyticsQuery(c, s)
	if !ok {
		return q, false
	}
	if q.Scope.Provider != "" || q.Scope.AgentID != "" || q.Scope.Tag != "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "provider, agent_id and tag filters are not available for sessions; telemetry carries none of them"})
		return q, false
	}
	if h.sessionReader == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session activity unavailable"})
		return q, false
	}
	if !h.insightsEnabled(c, q.Scope.OrganizationID) {
		return q, false
	}
	return q, true
}

// insightsEnabled refuses an organization that has not switched Insights on. The
// switch is the organization's (FeatureInsights, off by default, toggled from the
// platform console) and is read on every request so turning it off takes
// effect immediately. A scope without an organization (the platform level
// with no organization_id filter) has no switch to consult.
func (h *UsageHandler) insightsEnabled(c *gin.Context, orgID *uint) bool {
	if orgID == nil || *orgID == 0 {
		return true
	}
	if h.orgDirectory == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "insights is disabled for this organization", "code": "insights_disabled"})
		return false
	}
	enabled, err := h.orgDirectory.FeatureEnabled(c.Request.Context(), *orgID, organization.FeatureInsights)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve organization features")
		return false
	}
	if !enabled {
		c.JSON(http.StatusForbidden, gin.H{"error": "insights is disabled for this organization", "code": "insights_disabled"})
		return false
	}
	return true
}

// parseTZOffset reads the caller's UTC offset in minutes (JavaScript's
// -getTimezoneOffset(), so +420 is UTC+7). Absent or malformed means UTC.
func parseTZOffset(c *gin.Context) int {
	raw := strings.TrimSpace(c.Query("tz_offset"))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return n
}

func sessionError(c *gin.Context, err error, msg string) {
	switch {
	case errors.Is(err, clientsessions.ErrWindow), errors.Is(err, clientsessions.ErrGrain), errors.Is(err, clientsessions.ErrFilter):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, clientsessions.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "session not found"})
	default:
		responses.HandleError(c, err, msg)
	}
}

// roster is who is IN the scope, when the surface can say: a team's members
// when the query is narrowed to one team (the org-admin surface with a
// team_id filter, or the team surface), nothing otherwise (the organization
// roster is a directory read the usage surfaces deliberately do not make).
// Nil keeps coverage "unavailable" rather than implying 100 %.
func (h *UsageHandler) roster(c *gin.Context, s analyticsSurface, q tokenusage.AnalyticsQuery) clientsessions.Roster {
	if (s.name != "team" && s.name != "org") || h.teamService == nil || q.Scope.OrganizationID == nil || q.Scope.TeamID == nil || *q.Scope.TeamID == 0 {
		return nil
	}
	var (
		members []team.MemberView
		err     error
	)
	// A scope widened to the team's subtree (include_descendants) has the
	// subtree's people as its roster, collapsed by user: someone on two of the
	// sub-teams is one person for coverage.
	if len(q.Scope.TeamIDs) > 1 {
		members, err = h.teamService.ListMembersIncludingDescendants(c.Request.Context(), *q.Scope.OrganizationID, *q.Scope.TeamID)
	} else {
		members, err = h.teamService.ListMembers(c.Request.Context(), *q.Scope.OrganizationID, *q.Scope.TeamID)
	}
	if err != nil {
		return nil
	}
	out := make(clientsessions.Roster, 0, len(members))
	seen := map[uint]bool{}
	for _, m := range members {
		if seen[m.UserID] {
			continue
		}
		seen[m.UserID] = true
		out = append(out, clientsessions.Member{UserID: m.UserID, Name: m.Name, Email: m.Email})
	}
	return out
}

// SessionsSummary serves the Insights KPI row for one analytics surface.
// @Summary Client session activity summary: sessions, live now, prompts, coverage
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "YYYY-MM-DD or RFC 3339"
// @Param end_date query string false "YYYY-MM-DD or RFC 3339"
// @Param tz_offset query int false "Caller UTC offset in minutes"
// @Success 200 {object} clientsessions.Summary
// @Failure 400 {object} map[string]string
// @Failure 503 {object} map[string]string
func (h *UsageHandler) SessionsSummary(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		roster := h.roster(c, s, q)
		var (
			sum *clientsessions.Summary
			err error
		)
		if roster != nil {
			sum, err = h.sessionReader.SummaryWithRoster(c.Request.Context(), q, roster, parseTZOffset(c))
		} else {
			sum, err = h.sessionReader.Summary(c.Request.Context(), q, nil)
		}
		if err != nil {
			sessionError(c, err, "failed to read session activity")
			return
		}
		c.JSON(http.StatusOK, sum)
	}
}

// SessionsHeatmap serves one heat-map grain. member_hour is refused where the
// surface has no member dimension (the platform level).
// @Summary Client session activity heat map by hour and weekday, member and hour, or day
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param grain query string false "hour_weekday (default) | member_hour | day"
// @Param tz_offset query int false "Caller UTC offset in minutes"
// @Success 200 {object} clientsessions.Heatmap
// @Failure 400 {object} map[string]string
func (h *UsageHandler) SessionsHeatmap(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		grain := clientsessions.Grain(strings.TrimSpace(c.DefaultQuery("grain", string(clientsessions.GrainHourWeekday))))
		if grain == clientsessions.GrainMemberHour && !s.sessions {
			c.JSON(http.StatusBadRequest, gin.H{"error": "member_hour is not available on this surface"})
			return
		}
		var roster clientsessions.Roster
		if grain == clientsessions.GrainMemberHour {
			roster = h.roster(c, s, q)
		}
		hm, err := h.sessionReader.Heatmap(c.Request.Context(), q, grain, parseTZOffset(c), roster)
		if err != nil {
			sessionError(c, err, "failed to read session activity")
			return
		}
		c.JSON(http.StatusOK, hm)
	}
}

// SessionsList pages the sessions in scope. ?live=1 keeps only sessions seen
// in the last five minutes.
// @Summary Client sessions in scope, newest activity first
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param live query bool false "Only sessions seen in the last 5 minutes"
// @Param limit query int false "Page size, at most 200"
// @Param offset query int false "Row offset"
// @Param sort query string false "last_seen (default) | started | prompts | duration | cost"
// @Success 200 {object} clientsessions.Page
// @Failure 400 {object} map[string]string
func (h *UsageHandler) SessionsList(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.sessionQuery(c, s)
		if !ok {
			return
		}
		offset, ok := parseOffset(c)
		if !ok {
			return
		}
		limit := clientsessions.DefaultListLimit
		if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be a positive integer"})
				return
			}
			limit = n
		}
		live := false
		switch strings.ToLower(strings.TrimSpace(c.Query("live"))) {
		case "", "0", "false":
		case "1", "true":
			live = true
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "live must be true or false"})
			return
		}
		page, err := h.sessionReader.List(c.Request.Context(), q, clientsessions.ListOptions{Live: live, Limit: limit, Offset: offset, Sort: strings.TrimSpace(c.Query("sort"))})
		if err != nil {
			sessionError(c, err, "failed to list sessions")
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

// SessionDetail returns one session when it lies inside the surface's scope;
// anything else is a 404, so a row id never confirms another scope's session.
// @Summary One client session
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param sessionId path string true "Session row id"
// @Success 200 {object} clientsessions.Session
// @Failure 404 {object} map[string]string
func (h *UsageHandler) SessionDetail(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := h.sessionScope(c, s)
		if !ok {
			return
		}
		sess, err := h.sessionReader.Get(c.Request.Context(), scope, strings.TrimSpace(c.Param("sessionId")))
		if err != nil {
			sessionError(c, err, "failed to read session")
			return
		}
		c.JSON(http.StatusOK, sess)
	}
}

// SessionTimeline returns one session with its per-minute activity buckets.
// @Summary One client session's per-minute activity
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param sessionId path string true "Session row id"
// @Success 200 {object} clientsessions.Timeline
// @Failure 404 {object} map[string]string
func (h *UsageHandler) SessionTimeline(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope, ok := h.sessionScope(c, s)
		if !ok {
			return
		}
		tl, err := h.sessionReader.Timeline(c.Request.Context(), scope, strings.TrimSpace(c.Param("sessionId")))
		if err != nil {
			sessionError(c, err, "failed to read session timeline")
			return
		}
		c.JSON(http.StatusOK, tl)
	}
}

// sessionScope resolves the surface's scope without a window (a detail read
// has none) and applies the same reader guard as the windowed views.
func (h *UsageHandler) sessionScope(c *gin.Context, s analyticsSurface) (tokenusage.AnalyticsScope, bool) {
	scope, ok := s.resolve(c)
	if !ok {
		return scope, false
	}
	if h.sessionReader == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session activity unavailable"})
		return scope, false
	}
	if !h.insightsEnabled(c, scope.OrganizationID) {
		return scope, false
	}
	return scope, true
}
