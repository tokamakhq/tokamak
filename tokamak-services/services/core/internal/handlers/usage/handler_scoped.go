package usage

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/responses"
)

// Scoped usage analytics for the delegated org/team dashboards. Org variants
// ride the gateway's org.usage_limits.manage gate on
// /v1/admin/active-org/usage*; team variants are gated core-side by
// ResolveTeamRef + RequireTeamPermission(team.usage_limits.manage).

func (h *UsageHandler) getScopedUsage(c *gin.Context, scope tokenusage.ScopeFilter) {
	startDate, endDate := parseDateRange(c)
	usage, err := h.usageService.GetScopedUsage(c.Request.Context(), scope, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get usage"})
		return
	}
	c.JSON(http.StatusOK, toAdminPlatformUsageResponse(usage))
}

func (h *UsageHandler) getScopedTrends(c *gin.Context, scope tokenusage.ScopeFilter) {
	startDate, endDate := parseDateRange(c)
	granularity := tokenusage.ParseGranularity(c.DefaultQuery("granularity", "days"))
	trends, err := h.usageService.GetScopedTrends(c.Request.Context(), scope, startDate, endDate, granularity)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get usage trends"})
		return
	}
	c.JSON(http.StatusOK, toAdminPlatformDailyTrendsWithGranularity(trends, granularity))
}

func (h *UsageHandler) getScopedMembers(c *gin.Context, scope tokenusage.ScopeFilter) {
	startDate, endDate := parseDateRange(c)
	limit := parsePositiveIntQuery(c, "limit", 50)
	offset := parsePositiveIntQuery(c, "offset", 0)
	members, err := h.usageService.GetScopedMemberUsage(c.Request.Context(), scope, startDate, endDate, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get member usage"})
		return
	}
	c.JSON(http.StatusOK, toAdminAllUsersUsageResponse(members))
}

func parsePositiveIntQuery(c *gin.Context, name string, fallback int) int {
	raw := c.Query(name)
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 0 {
		return fallback
	}
	return parsed
}

// --- Org (active-org) variants -------------------------------------------

func (h *UsageHandler) GetOrgUsage(c *gin.Context) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return
	}
	h.getScopedUsage(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetOrgUsageTrends(c *gin.Context) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return
	}
	h.getScopedTrends(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetOrgUsageMembers(c *gin.Context) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return
	}
	h.getScopedMembers(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

// --- Platform variants (any organization by id) ----------------------------
// Mounted on the internal-email platform usage surface so platform admins
// can inspect a specific organization from the organizations management page
// without switching their active org.

// requirePathOrg reads the organization from the path. It accepts both forms
// a caller can hold: the numeric internal id, and the `org_…` public id that
// every organization listing returns as the stable identifier. The admin
// console displays and searches on the public id, so that is the form it
// hands this route — and until this accepted it, the route answered
// 400 "invalid orgId" to the id the rest of the API had just given out.
func (h *UsageHandler) requirePathOrg(c *gin.Context) (uint, bool) {
	raw := c.Param("orgId")
	if organization.IsPublicID(raw) {
		if h.orgDirectory == nil {
			// Wire always injects the directory; this is a test-time shape. It is
			// still named for what it is — the resolver is missing, the id is not
			// malformed — so a misconfigured deployment is not read as a bad client.
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "organization resolver unavailable"})
			return 0, false
		}
		org, err := h.orgDirectory.GetOrganizationByPublicID(c.Request.Context(), raw)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve organization"})
			return 0, false
		}
		if org == nil || org.ID == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "organization not found"})
			return 0, false
		}
		return org.ID, true
	}
	parsed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || parsed == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid orgId"})
		return 0, false
	}
	return uint(parsed), true
}

func (h *UsageHandler) GetOrganizationUsageByID(c *gin.Context) {
	orgID, ok := h.requirePathOrg(c)
	if !ok {
		return
	}
	h.getScopedUsage(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetOrganizationUsageTrendsByID(c *gin.Context) {
	orgID, ok := h.requirePathOrg(c)
	if !ok {
		return
	}
	h.getScopedTrends(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetOrganizationUsageMembersByID(c *gin.Context) {
	orgID, ok := h.requirePathOrg(c)
	if !ok {
		return
	}
	h.getScopedMembers(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

// --- Active-org member variants --------------------------------------------
// Read-only org usage for ordinary members, gated on
// organization.FeatureMemberUsageTransparency — ON by default, switched OFF
// per organization by a platform operator (PATCH
// /v1/admin/organizations/:id/features). Org admins keep using the
// gateway-gated /v1/admin/active-org/usage* surface; this exists so every
// member can see what the organization is spending without being handed
// org-admin standing.
//
// DATA-EXPOSURE DECISION: the /members variant and the analytics breakdowns
// return per-member usage (email + tokens + cost), so every member of an
// organization that has not opted out can see every other member's spend.
// That is what the switch means. It is also the SOLE barrier: these routes are
// AuthzAuthOnly, so requireMemberOrgUsageAccess below is the only gate — it
// must stay a real per-organization lookup. Do not widen it with a "default
// org" exception or platform standing, and do not let a lookup failure fall
// through to allow.
//
// History. Until September 2026 this surface was open to every member of the
// platform DEFAULT organization with no switch at all — in a large
// deployment that meant every member of the home organization reading each
// colleague's spend while the People page told them usage was restricted.
// The switch first defaulted OFF and was then flipped back ON deliberately, with the opt-out as the control: shared spend is shared
// information, and the organizations that want it admin-only store an explicit
// false. The People page copy has to agree with whichever way this resolves.

func (h *UsageHandler) requireMemberOrgUsageAccess(c *gin.Context) (uint, bool) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return 0, false
	}
	if h.orgDirectory == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "organization usage is restricted to administrators"})
		return 0, false
	}
	enabled, err := h.orgDirectory.FeatureEnabled(c.Request.Context(), orgID, organization.FeatureMemberUsageTransparency)
	if err != nil {
		// HandleError maps a domain NotFound (unknown org) to 404 and
		// everything else to 500, so callers never see a 500 for a bad id.
		responses.HandleError(c, err, "failed to resolve organization")
		return 0, false
	}
	if !enabled {
		c.JSON(http.StatusForbidden, gin.H{"error": "organization usage is restricted to administrators"})
		return 0, false
	}
	return orgID, true
}

func (h *UsageHandler) GetActiveOrgMemberUsage(c *gin.Context) {
	orgID, ok := h.requireMemberOrgUsageAccess(c)
	if !ok {
		return
	}
	h.getScopedUsage(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetActiveOrgMemberUsageTrends(c *gin.Context) {
	orgID, ok := h.requireMemberOrgUsageAccess(c)
	if !ok {
		return
	}
	h.getScopedTrends(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

func (h *UsageHandler) GetActiveOrgMemberUsageMembers(c *gin.Context) {
	orgID, ok := h.requireMemberOrgUsageAccess(c)
	if !ok {
		return
	}
	h.getScopedMembers(c, tokenusage.ScopeFilter{OrganizationID: &orgID})
}

// --- Team variants --------------------------------------------------------
