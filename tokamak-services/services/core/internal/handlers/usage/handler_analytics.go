package usage

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/agentattr"
	"tokamak/core/internal/domain/clientsessions"
	"tokamak/core/internal/domain/modelrouter"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/handlers/usagemeta"
	"tokamak/core/internal/responses"
)

// Usage analytics (analytics A10) — one handler family mounted at five scope
// levels. A level is an analyticsSurface: how the scope is resolved from the
// request, which query filters it honours, which breakdown dimensions it
// offers, and whether it exposes the raw request listing. The handlers
// themselves are level-agnostic closures over a surface, so every level
// answers with the same shapes and validates with the same rules (R3).
//
// Where each level mounts and what gates it:
//
//	me        /v1/usage/me/analytics/*                 caller auth; scope = the caller
//	team      /v1/usage/teams/:teamId/analytics/*      caller auth; caller must be ON the team (active org)
//	org       /v1/usage/active-org/analytics/*         caller auth; active org must resolve member_usage_transparency ON (default; opt-out per org)
//	org admin /v1/admin/active-org/usage/analytics/*   gateway: org.usage_limits.manage at the active org
//	platform  /v1/admin/analytics/*                    gateway: admin.workspace.manage at platform scope; aggregates only
//
// Filters honoured by a level always narrow INSIDE its scope — an org admin's
// team_id is a conjunct on organization_id, so a team from another org simply
// matches nothing. Nothing here widens a scope, and the platform level stops
// at cross-organization aggregates: no member dimension, no raw requests.

// analyticsSurface is one mount of the family.
type analyticsSurface struct {
	name       string
	resolve    func(c *gin.Context) (tokenusage.AnalyticsScope, bool)
	filters    map[string]bool
	dimensions map[tokenusage.BreakdownDimension]bool
	// requests reports whether the raw generation listing is exposed. Member
	// and team views deliberately omit it: an aggregate of a colleague's
	// spend is the transparency the home org opted into; their individual
	// requests are not.
	requests bool
	// costToServe reports whether the price-charged-versus-provider-cost view
	// is exposed. Only surfaces whose caller has administrative standing carry
	// it; what the platform pays its providers is not a member's figure.
	costToServe bool
	// insights reports whether the Insights views mount on this surface at all.
	// Insights is an organization-ADMINISTRATOR view (org.usage_limits.manage at
	// the active organization, the gateway gate of the org-admin surface) plus
	// the platform aggregate; the member-facing me, team and org-member
	// surfaces do not carry it, so a member's session timing is never a
	// colleague's figure. Each organization also has to switch the feature on
	// (organization.FeatureInsights, off by default).
	insights bool
	// sessions reports whether the Insights session views carry a MEMBER
	// dimension here: the sessions list, the detail and timeline reads and the
	// member_hour heat map. The platform level is aggregates only, so it
	// answers the summary and the hour/day heat maps and nothing that names a
	// tenant's member (the Platform -> Organization wall, AGENTS.md R7).
	sessions bool
}

const (
	filterModel        = "model"
	filterProvider     = "provider"
	filterAPIKey       = "api_key_id"
	filterUser         = "user_id"
	filterTeam         = "team_id"
	filterOrganization = "organization_id"
	// filterAgent narrows to one agent identity as recorded at request time:
	// a validated agentattr identity or "none". It is answered from
	// the fact table, so the window is bounded like reliability.
	filterAgent = "agent_id"
	// filterTag narrows to the requests carrying one caller X-Tokamak-Tag
	// label, in usagemeta.NormalizeTag form, or "none" for untagged
	// requests. A label, never authorization: it narrows inside the
	// surface's scope. Answered from the fact table, bounded like agent_id.
	filterTag = "tag"
	// filterClient narrows client-session reads (Insights) to one coding tool
	// by the client name the telemetry carries. Only session surfaces
	// accept it; the billing rollups have no client dimension.
	filterClient = "client"

	maxBreakdownLimit     = 200
	defaultBreakdownLimit = 25
	maxGroupedSeriesTop   = 8
	defaultGroupedTop     = 5
	// analyticsRequestsMaxLimit keeps the raw listing bounded the same way
	// /me/requests is; the client pages through the cursor.
	analyticsRequestsMaxLimit = 200
)

var allAnalyticsFilters = []string{filterModel, filterProvider, filterAPIKey, filterUser, filterTeam, filterOrganization, filterAgent, filterTag, filterClient}

func filterSet(names ...string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

func dimensionSet(dims ...tokenusage.BreakdownDimension) map[tokenusage.BreakdownDimension]bool {
	out := make(map[tokenusage.BreakdownDimension]bool, len(dims))
	for _, d := range dims {
		out[d] = true
	}
	return out
}

// callerUserID is the acting core user: the resolved app user when the
// gateway stamped one, else the delegation principal.
func callerUserID(c *gin.Context) uint {
	if u, ok := contract.AppUserFromContext(c); ok {
		return u.ID
	}
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		return uint(ar.Principal.ID)
	}
	return 0
}

// --- Surfaces ---------------------------------------------------------------

// MeAnalyticsSurface: the caller's own traffic across every credential. An
// optional organization filter only narrows that user predicate; it never
// grants access to another member or an organization aggregate.
func (h *UsageHandler) MeAnalyticsSurface() analyticsSurface {
	return analyticsSurface{
		name: "me",
		resolve: func(c *gin.Context) (tokenusage.AnalyticsScope, bool) {
			user, ok := contract.AppUserFromContext(c)
			if !ok {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
				return tokenusage.AnalyticsScope{}, false
			}
			return tokenusage.AnalyticsScope{UserID: fmt.Sprintf("%d", user.ID)}, true
		},
		filters:    filterSet(filterModel, filterProvider, filterAPIKey, filterOrganization, filterAgent, filterTag),
		dimensions: dimensionSet(tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownTag, tokenusage.BreakdownModel, tokenusage.BreakdownProvider, tokenusage.BreakdownAPIKey, tokenusage.BreakdownAgent),
		requests:   true,
	}
}

// MeInsightsSurface: the caller's OWN client sessions inside their active
// organization. It is the one member-facing surface that carries Insights:
// the scope is pinned to the caller's user id, so nothing here is a
// colleague's figure, and the organization is the gateway-asserted active one
// so the organization's FeatureInsights and prompt-summary switches still
// apply. Home reads it for "your day so far"; the member sees their own
// sessions, their own day digest and their own rhythm and nothing else. No
// user_id or team_id filter is honoured: the scope IS the member.
func (h *UsageHandler) MeInsightsSurface() analyticsSurface {
	return analyticsSurface{
		name: "me-insights",
		resolve: func(c *gin.Context) (tokenusage.AnalyticsScope, bool) {
			userID := callerUserID(c)
			if userID == 0 {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
				return tokenusage.AnalyticsScope{}, false
			}
			orgID, ok := requireActiveOrg(c)
			if !ok {
				return tokenusage.AnalyticsScope{}, false
			}
			return tokenusage.AnalyticsScope{OrganizationID: &orgID, UserID: fmt.Sprintf("%d", userID)}, true
		},
		filters:    filterSet(filterModel, filterAPIKey, filterClient),
		dimensions: dimensionSet(tokenusage.BreakdownModel, tokenusage.BreakdownAPIKey),
		insights:   true,
		sessions:   true,
	}
}

// OrgAdminAnalyticsSurface: the caller's active organization, behind the
// gateway's org.usage_limits.manage gate. Drills into teams, members and keys.
func (h *UsageHandler) OrgAdminAnalyticsSurface() analyticsSurface {
	return analyticsSurface{
		name:        "org",
		costToServe: true,
		resolve: func(c *gin.Context) (tokenusage.AnalyticsScope, bool) {
			orgID, ok := requireActiveOrg(c)
			if !ok {
				return tokenusage.AnalyticsScope{}, false
			}
			return tokenusage.AnalyticsScope{OrganizationID: &orgID}, true
		},
		filters:    filterSet(filterModel, filterProvider, filterAPIKey, filterUser, filterTeam, filterAgent, filterTag, filterClient),
		dimensions: dimensionSet(tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownTag, tokenusage.BreakdownModel, tokenusage.BreakdownProvider, tokenusage.BreakdownAPIKey, tokenusage.BreakdownUser, tokenusage.BreakdownTeam, tokenusage.BreakdownAgent),
		requests:   true,
		insights:   true,
		sessions:   true,
	}
}

// OrgMemberAnalyticsSurface: the same organization view for ordinary members
// of an organization that opted in to member usage transparency — the surface
// handler_scoped.go's DATA-EXPOSURE DECISION describes.
func (h *UsageHandler) OrgMemberAnalyticsSurface() analyticsSurface {
	return analyticsSurface{
		name: "org-member",
		resolve: func(c *gin.Context) (tokenusage.AnalyticsScope, bool) {
			orgID, ok := h.requireMemberOrgUsageAccess(c)
			if !ok {
				return tokenusage.AnalyticsScope{}, false
			}
			return tokenusage.AnalyticsScope{OrganizationID: &orgID}, true
		},
		filters:    filterSet(filterModel, filterProvider, filterAPIKey, filterUser, filterTeam, filterAgent, filterTag, filterClient),
		dimensions: dimensionSet(tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownTag, tokenusage.BreakdownModel, tokenusage.BreakdownProvider, tokenusage.BreakdownAPIKey, tokenusage.BreakdownUser, tokenusage.BreakdownTeam, tokenusage.BreakdownAgent),
		requests:   false,
	}
}

// TeamAnalyticsSurface: one team of the caller's active organization, for
// the team's own members. Aggregates only.
func (h *UsageHandler) TeamAnalyticsSurface() analyticsSurface {
	return analyticsSurface{
		name:       "team",
		resolve:    h.resolveTeamScope,
		filters:    filterSet(filterModel, filterProvider, filterAPIKey, filterUser, filterAgent, filterTag, filterClient),
		dimensions: dimensionSet(tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownTag, tokenusage.BreakdownModel, tokenusage.BreakdownProvider, tokenusage.BreakdownAPIKey, tokenusage.BreakdownUser, tokenusage.BreakdownAgent),
		requests:   false,
	}
}

// PlatformAnalyticsSurface: every organization, for platform operators —
// AGGREGATES ONLY. The organization_id filter narrows to one tenant's totals
// and model/provider mix, which is one row of the by-organization directory
// with a trend; it never reaches that tenant's members or its raw requests.
// Those are the organization's internals, and under the Platform ->
// Organization wall (AGENTS.md R7) platform standing does not read them: an
// operator who needs them goes through impersonate-owner and the org surface.
func (h *UsageHandler) PlatformAnalyticsSurface() analyticsSurface {
	return analyticsSurface{
		name:        "platform",
		costToServe: true,
		resolve: func(*gin.Context) (tokenusage.AnalyticsScope, bool) {
			return tokenusage.AnalyticsScope{}, true
		},
		filters:    filterSet(filterModel, filterProvider, filterOrganization, filterTag),
		dimensions: dimensionSet(tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownTag, tokenusage.BreakdownOrganization, tokenusage.BreakdownModel, tokenusage.BreakdownProvider),
		requests:   false,
		insights:   true,
	}
}

// resolveTeamScope admits a caller to a team's analytics when the team is in
// their active organization and they are on its roster. A team outside the
// active org is indistinguishable from one that does not exist (404), and a
// non-member is refused (403) — the roster is the gate, not a role name.
func (h *UsageHandler) resolveTeamScope(c *gin.Context) (tokenusage.AnalyticsScope, bool) {
	parsed, err := strconv.ParseUint(strings.TrimSpace(c.Param("teamId")), 10, 32)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid teamId"})
		return tokenusage.AnalyticsScope{}, false
	}
	teamID := uint(parsed)
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return tokenusage.AnalyticsScope{}, false
	}
	if h.teamService == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "team not found"})
		return tokenusage.AnalyticsScope{}, false
	}
	callerID := callerUserID(c)
	if callerID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return tokenusage.AnalyticsScope{}, false
	}
	t, err := h.teamService.GetTeam(c.Request.Context(), orgID, teamID)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve team")
		return tokenusage.AnalyticsScope{}, false
	}
	member, err := h.teamService.Membership(c.Request.Context(), t.ID, callerID)
	if err != nil {
		responses.HandleError(c, err, "failed to resolve team membership")
		return tokenusage.AnalyticsScope{}, false
	}
	if member == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "team analytics are restricted to the team's members"})
		return tokenusage.AnalyticsScope{}, false
	}
	id := t.ID
	return tokenusage.AnalyticsScope{OrganizationID: &orgID, TeamID: &id}, true
}

// --- Query parsing ----------------------------------------------------------

// parseAnalyticsQuery resolves the surface's scope and layers the request's
// filters onto it. A filter the surface does not honour is a 400 rather than
// silently ignored: an ignored filter reports the wrong number as the answer.
func (h *UsageHandler) parseAnalyticsQuery(c *gin.Context, s analyticsSurface) (tokenusage.AnalyticsQuery, bool) {
	scope, ok := s.resolve(c)
	if !ok {
		return tokenusage.AnalyticsQuery{}, false
	}
	startDate, endDate, ok := parseAnalyticsWindow(c)
	if !ok {
		return tokenusage.AnalyticsQuery{}, false
	}
	if !validateAnalyticsWindow(c, startDate, endDate) {
		return tokenusage.AnalyticsQuery{}, false
	}

	for _, name := range allAnalyticsFilters {
		raw := strings.TrimSpace(c.Query(name))
		if raw == "" {
			continue
		}
		if !s.filters[name] {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("filter %s is not available on this surface", name)})
			return tokenusage.AnalyticsQuery{}, false
		}
		switch name {
		case filterModel:
			scope.Model = strings.ToLower(raw)
		case filterProvider:
			scope.Provider = raw
		case filterAPIKey:
			key, ok := validKeyFilterValue(c, raw)
			if !ok {
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.APIKeyID = key
		case filterUser:
			if _, err := strconv.ParseUint(raw, 10, 64); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a numeric user id"})
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.UserID = raw
		case filterTeam:
			id, ok := parseEntityFilter(c, name, raw)
			if !ok {
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.TeamID = &id
		case filterOrganization:
			id, ok := parseEntityFilter(c, name, raw)
			if !ok {
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.OrganizationID = &id
		case filterClient:
			if !clientsessions.ValidClientFilter(raw) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "client must be a client name such as claude-code or codex-cli"})
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.Client = strings.ToLower(raw)
		case filterAgent:
			// Validated at the boundary: a stable identity or "none". Never
			// a display label, which would be both ambiguous and untyped.
			if raw != tokenusage.UnattributedBreakdownKey && !agentattr.ValidIdentity(raw) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "agent_id must be an agent identity or 'none'"})
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.AgentID = raw
		case filterTag:
			// Normalised exactly as ingest stores it (lower-cased, trimmed,
			// the same shape), so `Exp-42` finds the rows `exp-42` landed as.
			if raw == tokenusage.UnattributedBreakdownKey {
				scope.Tag = raw
				break
			}
			tag, ok := usagemeta.NormalizeTag(raw)
			if !ok {
				c.JSON(http.StatusBadRequest, gin.H{"error": "tag must be a tag such as exp-42 or 'none'"})
				return tokenusage.AnalyticsQuery{}, false
			}
			scope.Tag = tag
		}
	}
	// include_descendants=true widens a team scope or filter to the team and
	// every team beneath it. Off by default so an existing
	// client keeps getting exactly the rows attributed to the one team; the
	// People and team pages send it explicitly. Only meaningful with a team.
	if c.Query("include_descendants") == "true" && scope.TeamID != nil && *scope.TeamID != 0 && scope.OrganizationID != nil && h.teamService != nil {
		ids, err := h.teamService.SubtreeIDs(c.Request.Context(), *scope.OrganizationID, *scope.TeamID)
		if err != nil {
			responses.HandleError(c, err, "failed to resolve team structure")
			return tokenusage.AnalyticsQuery{}, false
		}
		if len(ids) > 1 {
			scope.TeamIDs = ids
		}
	}
	q := tokenusage.AnalyticsQuery{Scope: scope, StartDate: startDate, EndDate: endDate}
	// An agent or tag filter is answered from the fact table (no rollup
	// column), so it carries the raw-scan window bound whatever endpoint it
	// lands on.
	if scope.AgentID != "" && !rawDimensionWindowOK(c, q, tokenusage.BreakdownAgent) {
		return tokenusage.AnalyticsQuery{}, false
	}
	if scope.Tag != "" && !rawDimensionWindowOK(c, q, tokenusage.BreakdownTag) {
		return tokenusage.AnalyticsQuery{}, false
	}
	return q, true
}

// parseAnalyticsWindow reads start_date / end_date (RFC 3339 or YYYY-MM-DD;
// a date-only end means the end of that day), defaulting to the last seven
// days. Unlike the legacy parseDateRange, a value that does not parse is a
// 400: silently answering a default window for `?start_date=garbage` reports
// the wrong period as if it were the one asked for (R3).
func parseAnalyticsWindow(c *gin.Context) (time.Time, time.Time, bool) {
	now := time.Now()
	startDate, endDate := now.AddDate(0, 0, -7), now
	if raw := strings.TrimSpace(c.Query("start_date")); raw != "" {
		parsed, _, err := parseDateTime(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "start_date must be YYYY-MM-DD or RFC 3339"})
			return time.Time{}, time.Time{}, false
		}
		startDate = parsed
	}
	if raw := strings.TrimSpace(c.Query("end_date")); raw != "" {
		parsed, dateOnly, err := parseDateTime(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "end_date must be YYYY-MM-DD or RFC 3339"})
			return time.Time{}, time.Time{}, false
		}
		if dateOnly {
			parsed = parsed.Add(24 * time.Hour)
		}
		endDate = parsed
	}
	return startDate, endDate, true
}

// validateAnalyticsWindow applies the family's window rules on top of the v2
// range check: the end comes after the start, the window spans at least a
// minute (the finest bucket is five), and a window whose bounds are not UTC
// day edges — answered from the 5-minute rollup — is at most 31 days.
func validateAnalyticsWindow(c *gin.Context, start, end time.Time) bool {
	if !validateRange(c, start, end) {
		return false
	}
	span := end.Sub(start)
	if span < tokenusage.MinAnalyticsSpan {
		c.JSON(http.StatusBadRequest, gin.H{"error": "the window must span at least one minute"})
		return false
	}
	if !tokenusage.DayAligned(start, end) && span > tokenusage.MaxUnalignedAnalyticsSpan {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
			"a window longer than %d days must use date-only bounds (YYYY-MM-DD)",
			int(tokenusage.MaxUnalignedAnalyticsSpan.Hours()/24))})
		return false
	}
	return true
}

// reliabilityWindowOK refuses a reliability window wider than the raw-scan
// bound (MaxReliabilitySpan). The aggregate endpoints have no such cap because
// they read the rollups; reliability reads raw token_usage with percentile
// sorts, so an unbounded window is an unbounded scan on every request.
// rawDimensionWindowOK caps the window for a dimension that is read from the
// raw fact table rather than the rollups — workload_class is not a rollup
// column (their conflict keys are frozen), so its breakdown and its grouped
// series scan token_usage. Same span as reliability, for the same reason: a
// day-aligned window has no other upper bound, and a decade of rows grouped by
// class is not an interactive query.
func rawDimensionWindowOK(c *gin.Context, q tokenusage.AnalyticsQuery, dim tokenusage.BreakdownDimension) bool {
	if !tokenusage.ReliabilityAvailable(q.StartDate, q.EndDate) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
			"%s is read per request and is available for windows up to %d days; the other dimensions cover the full range",
			dim, int(tokenusage.MaxReliabilitySpan.Hours()/24))})
		return false
	}
	return true
}

func reliabilityWindowOK(c *gin.Context, q tokenusage.AnalyticsQuery) bool {
	if !tokenusage.ReliabilityAvailable(q.StartDate, q.EndDate) {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
			"reliability figures are available for windows up to %d days; the aggregate totals and series cover the full range",
			int(tokenusage.MaxReliabilitySpan.Hours()/24))})
		return false
	}
	return true
}

// parseOffset reads a non-negative row offset; anything else is a 400 rather
// than page zero.
func parseOffset(c *gin.Context) (int, bool) {
	raw := strings.TrimSpace(c.Query("offset"))
	if raw == "" {
		return 0, true
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "offset must be a non-negative integer"})
		return 0, false
	}
	return parsed, true
}

// parseEntityFilter reads a team_id / organization_id filter: a positive id,
// or the literal "none" selecting rows recorded without that dimension.
func parseEntityFilter(c *gin.Context, name, raw string) (uint, bool) {
	if raw == tokenusage.UnattributedBreakdownKey {
		return 0, true
	}
	parsed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("%s must be a positive id or 'none'", name)})
		return 0, false
	}
	return uint(parsed), true
}

// parseAnalyticsGranularity reads the granularity, deriving one from the
// window when absent, and refuses a window too long for the bucket size.
func parseAnalyticsGranularity(c *gin.Context, start, end time.Time) (tokenusage.ActivityGranularity, bool) {
	var g tokenusage.ActivityGranularity
	switch strings.TrimSpace(c.Query("granularity")) {
	case "":
		g = tokenusage.DefaultAnalyticsGranularity(start, end)
	case string(tokenusage.Activity5Min):
		g = tokenusage.Activity5Min
	case string(tokenusage.ActivityHour):
		g = tokenusage.ActivityHour
	case string(tokenusage.ActivityDay):
		g = tokenusage.ActivityDay
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "granularity must be 5min, hour, or day"})
		return "", false
	}
	if maxSpan := tokenusage.MaxAnalyticsSpan(g); end.Sub(start) > maxSpan {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
			"granularity %s allows a window of at most %d days", g, int(maxSpan.Hours()/24))})
		return "", false
	}
	return g, true
}

func parseBoundedInt(c *gin.Context, name string, def, max int) (int, bool) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return def, true
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 1 || parsed > max {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("%s must be 1..%d", name, max)})
		return 0, false
	}
	return parsed, true
}

// --- Handlers ---------------------------------------------------------------

// AnalyticsSummary serves GET <surface>/summary: totals for the window and
// for the equal-length window before it.
//
// @Summary Usage totals with previous-period comparison
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start (YYYY-MM-DD or RFC3339), default 7 days ago"
// @Param end_date query string false "End (YYYY-MM-DD or RFC3339), default now"
// @Param model query string false "Exact public model id"
// @Param provider query string false "Exact provider"
// @Param api_key_id query string false "API key UUID or 'none'"
// @Param user_id query string false "Member user id (org, team and platform surfaces)"
// @Param team_id query string false "Team id or 'none' (org surfaces)"
// @Param organization_id query string false "Organization id or 'none' (platform surface)"
// @Param agent_id query string false "Agent identity as recorded at request time (claude_code, codex, opencode, custom:<hex>) or 'none'; fact-table read, windows up to 92 days (caller surfaces)"
// @Param tag query string false "One X-Tokamak-Tag label (normalised like ingest: lower-cased, ^[a-z0-9][a-z0-9._:/@-]{0,63}$) or 'none' for untagged requests; fact-table read, windows up to 92 days. Request tags only, never data capture default tags"
// @Success 200 {object} tokenusage.AnalyticsSummary
// @Router /v1/usage/me/analytics/summary [get]
// @Router /v1/usage/teams/{teamId}/analytics/summary [get]
// @Router /v1/usage/active-org/analytics/summary [get]
// @Router /v1/admin/active-org/usage/analytics/summary [get]
// @Router /v1/admin/analytics/summary [get]
func (h *UsageHandler) AnalyticsSummary(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		out, err := h.usageService.GetAnalyticsSummary(c.Request.Context(), q)
		if err != nil {
			responses.HandleError(c, err, "failed to get usage summary")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// AnalyticsSeries serves GET <surface>/series: the activity time-series,
// optionally split by the top N groups of a dimension.
//
// @Summary Usage time-series, optionally grouped by a dimension
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param granularity query string false "5min, hour or day (derived from the window when absent)"
// @Param group_by query string false "model, provider, api_key, user, team or organization — as the surface allows"
// @Param top query int false "Groups to return when group_by is set, 1..8 (default 5)"
// @Success 200 {object} tokenusage.AnalyticsSeries
// @Router /v1/usage/me/analytics/series [get]
// @Router /v1/admin/active-org/usage/analytics/series [get]
// @Router /v1/admin/analytics/series [get]
func (h *UsageHandler) AnalyticsSeries(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		g, ok := parseAnalyticsGranularity(c, q.StartDate, q.EndDate)
		if !ok {
			return
		}
		var groupBy tokenusage.BreakdownDimension
		if raw := strings.TrimSpace(c.Query("group_by")); raw != "" {
			dim, valid := tokenusage.ParseBreakdownDimension(raw)
			if !valid || !s.dimensions[dim] {
				c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("group_by %q is not available on this surface", raw)})
				return
			}
			groupBy = dim
		}
		if groupBy.ReadsFactTable() && !rawDimensionWindowOK(c, q, groupBy) {
			return
		}
		top, ok := parseBoundedInt(c, "top", defaultGroupedTop, maxGroupedSeriesTop)
		if !ok {
			return
		}
		out, err := h.usageService.GetAnalyticsSeries(c.Request.Context(), q, g, groupBy, top)
		if err != nil {
			responses.HandleError(c, err, "failed to get usage series")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// AnalyticsBreakdown serves GET <surface>/breakdown?by=: one page of the
// scope grouped by a dimension.
//
// @Summary Usage grouped by model, provider, API key, member, team or organization
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param by query string true "Dimension, as the surface allows"
// @Param sort query string false "tokens (default), cost or requests"
// @Param limit query int false "Rows, 1..200 (default 25)"
// @Param offset query int false "Row offset (default 0)"
// @Success 200 {object} tokenusage.BreakdownPage
// @Router /v1/usage/me/analytics/breakdown [get]
// @Router /v1/admin/active-org/usage/analytics/breakdown [get]
// @Router /v1/admin/analytics/breakdown [get]
func (h *UsageHandler) AnalyticsBreakdown(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		raw := strings.TrimSpace(c.Query("by"))
		dim, valid := tokenusage.ParseBreakdownDimension(raw)
		if raw == "" || !valid || !s.dimensions[dim] {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("by must be one of %s", allowedDimensions(s))})
			return
		}
		if dim.ReadsFactTable() && !rawDimensionWindowOK(c, q, dim) {
			return
		}
		sort, ok := tokenusage.ParseBreakdownSort(strings.TrimSpace(c.Query("sort")))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "sort must be tokens, cost, or requests"})
			return
		}
		limit, ok := parseBoundedInt(c, "limit", defaultBreakdownLimit, maxBreakdownLimit)
		if !ok {
			return
		}
		offset, ok := parseOffset(c)
		if !ok {
			return
		}
		out, err := h.usageService.GetAnalyticsBreakdown(c.Request.Context(), q, dim, sort, limit, offset)
		if err != nil {
			responses.HandleError(c, err, "failed to get usage breakdown")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

func allowedDimensions(s analyticsSurface) string {
	// Fixed order so the message (and its tests) are stable.
	order := []tokenusage.BreakdownDimension{
		tokenusage.BreakdownModel, tokenusage.BreakdownProvider, tokenusage.BreakdownAPIKey,
		tokenusage.BreakdownUser, tokenusage.BreakdownTeam, tokenusage.BreakdownOrganization,
		tokenusage.BreakdownWorkloadClass, tokenusage.BreakdownAgent, tokenusage.BreakdownTag,
	}
	names := make([]string, 0, len(s.dimensions))
	for _, d := range order {
		if s.dimensions[d] {
			names = append(names, string(d))
		}
	}
	return strings.Join(names, ", ")
}

// AnalyticsReliability serves GET <surface>/reliability: outcomes, latency
// percentiles and cache traffic for the window.
//
// @Summary Request outcomes and latency for the window
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Success 200 {object} tokenusage.AnalyticsReliability
// @Router /v1/usage/me/analytics/reliability [get]
// @Router /v1/admin/active-org/usage/analytics/reliability [get]
// @Router /v1/admin/analytics/reliability [get]
func (h *UsageHandler) AnalyticsReliability(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		if !reliabilityWindowOK(c, q) {
			return
		}
		out, err := h.usageService.GetAnalyticsReliability(c.Request.Context(), q)
		if err != nil {
			responses.HandleError(c, err, "failed to get usage reliability")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// AnalyticsReliabilitySeries serves GET <surface>/reliability/series.
//
// @Summary Outcome and latency time-series
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param granularity query string false "5min, hour or day"
// @Success 200 {object} tokenusage.ReliabilitySeries
// @Router /v1/usage/me/analytics/reliability/series [get]
// @Router /v1/admin/active-org/usage/analytics/reliability/series [get]
// @Router /v1/admin/analytics/reliability/series [get]
func (h *UsageHandler) AnalyticsReliabilitySeries(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		if !reliabilityWindowOK(c, q) {
			return
		}
		g, ok := parseAnalyticsGranularity(c, q.StartDate, q.EndDate)
		if !ok {
			return
		}
		out, err := h.usageService.GetAnalyticsReliabilitySeries(c.Request.Context(), q, g)
		if err != nil {
			responses.HandleError(c, err, "failed to get usage reliability series")
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

// AnalyticsRequests serves GET <surface>/requests: the raw generations inside
// the scope, cursor-paginated newest first. Only surfaces that expose it
// register it; calling it on another is a programming error, answered 404.
//
// @Summary Raw generations inside the scope, cursor-paginated
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param status query string false "success or error (default both)"
// @Param routed query bool false "true: only requests that named tokamak/auto"
// @Param route_tier query string false "Only auto-routed requests served from this tier"
// @Param route_reason query string false "Only auto-routed requests with this decision reason (classified, low_confidence_escalated, classifier_failed, no_request_text, classifier_skipped, continuation, correction_escalated)"
// @Param limit query int false "Page size, 1..200 (default 50)"
// @Param cursor query string false "Opaque cursor from the previous page"
// @Success 200 {object} tokenusage.GenerationPage
// @Router /v1/usage/me/analytics/requests [get]
// @Router /v1/admin/active-org/usage/analytics/requests [get]
// @Router /v1/admin/analytics/requests [get]
func (h *UsageHandler) AnalyticsRequests(s analyticsSurface) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !s.requests {
			c.JSON(http.StatusNotFound, gin.H{"error": "request listing is not available on this surface"})
			return
		}
		q, ok := h.parseAnalyticsQuery(c, s)
		if !ok {
			return
		}
		var status tokenusage.RequestStatusFilter
		switch strings.TrimSpace(c.Query("status")) {
		case "":
			status = tokenusage.RequestsAll
		case string(tokenusage.RequestsSuccess):
			status = tokenusage.RequestsSuccess
		case string(tokenusage.RequestsError):
			status = tokenusage.RequestsError
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": "status must be success or error"})
			return
		}
		route, ok := parseRouteFilter(c)
		if !ok {
			return
		}
		limit, ok := parseBoundedInt(c, "limit", defaultListLimit, analyticsRequestsMaxLimit)
		if !ok {
			return
		}
		beforeCreatedAt, beforeID, ok := decodeCursor(c.Query("cursor"))
		if !ok {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cursor"})
			return
		}
		generations, hasMore, err := h.usageService.ListAnalyticsRequests(c.Request.Context(), q, status, route, limit, beforeCreatedAt, beforeID)
		if err != nil {
			responses.HandleError(c, err, "failed to list requests")
			return
		}
		page := tokenusage.GenerationPage{Data: generations}
		if page.Data == nil {
			page.Data = []tokenusage.Generation{}
		}
		if hasMore && len(generations) > 0 {
			last := generations[len(generations)-1]
			page.NextCursor = encodeCursor(last.CreatedAt, last.ID)
		}
		c.JSON(http.StatusOK, page)
	}
}

// parseRouteFilter reads the auto-routing filters of the request listing:
// routed=true, route_tier (a tier name) and route_reason (a decision reason).
// Tier names are the administrator's, so any short label is accepted; the
// reason vocabulary is the router's.
func parseRouteFilter(c *gin.Context) (tokenusage.RouteFilter, bool) {
	var f tokenusage.RouteFilter
	switch strings.TrimSpace(c.Query("routed")) {
	case "", "false":
	case "true":
		f.Routed = true
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "routed must be true or false"})
		return f, false
	}
	if tier := strings.TrimSpace(c.Query("route_tier")); tier != "" {
		if len(tier) > 32 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "route_tier is at most 32 characters"})
			return f, false
		}
		f.Tier = tier
	}
	if reason := strings.TrimSpace(c.Query("route_reason")); reason != "" {
		if !routeReasons[reason] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "route_reason is not a routing decision reason"})
			return f, false
		}
		f.Reason = reason
	}
	return f, true
}

// routeReasons is the router's decision vocabulary.
var routeReasons = map[string]bool{
	string(modelrouter.ReasonClassified): true, string(modelrouter.ReasonLowConfidence): true,
	string(modelrouter.ReasonClassifierFailed): true, string(modelrouter.ReasonNoRequestText): true,
	string(modelrouter.ReasonClassifierSkipped): true, string(modelrouter.ReasonContinuation): true,
	string(modelrouter.ReasonCorrectionEscalated): true,
}

// --- My teams ---------------------------------------------------------------

// myTeamDTO is the picker shape for the caller's teams.
type myTeamDTO struct {
	ID             uint   `json:"id"`
	PublicID       string `json:"public_id"`
	OrganizationID uint   `json:"organization_id"`
	Name           string `json:"name"`
	Slug           string `json:"slug"`
	Role           string `json:"role"`
	// Structure, so a picker can show where the team sits and
	// tell two teams with the same name apart.
	ParentID  *uint    `json:"parent_id"`
	KindKey   string   `json:"kind_key"`
	KindLabel string   `json:"kind_label"`
	Depth     int      `json:"depth"`
	PathNames []string `json:"path_names"`
	PathSlug  string   `json:"path_slug"`
}

// GetMyTeams godoc
// @Summary List the teams the caller belongs to in an organization
// @Description Powers the analytics team picker and the API-key creation forms. Defaults to the caller's active organization; organization_id nominates another organization the caller belongs to. No resolved organization yields an empty list.
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param organization_id query int false "Organization to list teams in; defaults to the caller's active organization. Must be one the caller belongs to."
// @Success 200 {object} map[string][]myTeamDTO
// @Failure 403 {object} map[string]string "organization is outside your access"
// @Router /v1/usage/me/teams [get]
// A nomination is accepted here for the same reason it is on
// /v1/usage/limits/current, and is validated the same way. The key-creation
// forms (the web dialog, `tokamak auth`) let a caller pick which organization
// will PAY for a key, and the team they may attribute it to has to come from
// that organization — not from whichever one they last switched to in the
// browser. Before this, the picker could only ever see the active org, so the
// web form hid the team selector outright whenever the chosen payer was a
// different organization and told the user to go and switch first.
//
// currentStatusOrg is reused rather than reimplemented: it refuses a
// nomination the caller is not a member of with 403, and it membership-checks
// the UNNOMINATED active org too — the token's organization_id survives
// removal from the org (PB-8), so it is not proof of anything on its own. That
// check is new here, and it is the reason this is not a pure addition: a
// former member holding a stale roster row used to see that org's teams.
func (h *UsageHandler) GetMyTeams(c *gin.Context) {
	callerID := callerUserID(c)
	if callerID == 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	out := []myTeamDTO{}
	orgID, ok := h.currentStatusOrg(c, callerID)
	if !ok {
		return
	}
	if orgID == nil || *orgID == 0 || h.teamService == nil {
		c.JSON(http.StatusOK, gin.H{"data": out})
		return
	}
	teams, err := h.teamService.ListTeamsForUser(c.Request.Context(), *orgID, callerID)
	if err != nil {
		responses.HandleError(c, err, "failed to list teams")
		return
	}
	// The path needs the organization's whole tree, not just the caller's
	// teams: a member of engineering/platform/infra may be on none of the two
	// ancestors. Both reads are org-scoped and cheap; a failure degrades to a
	// flat list rather than failing the picker.
	var tree *team.Tree
	kinds := map[uint]team.Kind{}
	if tr, err := h.teamService.LoadTree(c.Request.Context(), *orgID); err == nil {
		tree = tr
	}
	if ks, err := h.teamService.ListKinds(c.Request.Context(), *orgID, true); err == nil {
		for _, k := range ks {
			kinds[k.ID] = k
		}
	}
	for _, t := range teams {
		d := toMyTeamDTO(t)
		d.ParentID = t.ParentID
		d.Depth = t.Depth()
		d.PathNames = []string{t.Name}
		d.PathSlug = t.Slug
		if k, ok := kinds[t.KindID]; ok {
			d.KindKey, d.KindLabel = k.Key, k.Label
		}
		if tree != nil && tree.Node(t.ID) != nil {
			d.PathNames = tree.PathNames(t.ID)
			d.PathSlug = tree.PathSlug(t.ID)
		}
		out = append(out, d)
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

func toMyTeamDTO(t team.UserTeam) myTeamDTO {
	return myTeamDTO{
		ID:             t.ID,
		PublicID:       t.PublicID,
		OrganizationID: t.OrganizationID,
		Name:           t.Name,
		Slug:           t.Slug,
		Role:           string(t.Role),
	}
}
