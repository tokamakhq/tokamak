package usage

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"tokamak/contract"
	"tokamak/core/internal/domain/budgetalerts"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/domain/team"
	"tokamak/core/internal/domain/tokenusage"
	"tokamak/core/internal/domain/usagelimits"
	"tokamak/core/internal/domain/user"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// OrgDirectory is the organization read side the usage handlers need: the
// per-organization feature switch that opens the member-facing active-org
// usage routes (organization.FeatureMemberUsageTransparency), the default
// organization, and lookups by id for the per-organization routes and exports.
// AgentDirectory answers which organization an agent's backing principal
// belongs to (auth's service-principal directory). Agents have no membership
// row in core, so an agent budget's target is checked here instead.
type AgentDirectory interface {
	AgentOrganization(ctx context.Context, principalUserID uint) (orgID uint, found bool, err error)
}

type OrgDirectory interface {
	// FeatureEnabled reports whether the organization has the feature on
	// (orgID == 0 resolves to the default organization).
	FeatureEnabled(ctx context.Context, orgID uint, key string) (bool, error)
	GetDefaultOrganization(ctx context.Context) (*organization.Organization, error)
	// GetOrganizationByPublicID lets the per-organization routes accept the
	// `org_…` id clients actually hold; (nil, nil) means no such organization.
	GetOrganizationByPublicID(ctx context.Context, publicID string) (*organization.Organization, error)
	// GetOrganizationByID names an organization for exports; (nil, nil) or an
	// error both leave the row's account name empty rather than failing it.
	GetOrganizationByID(ctx context.Context, id uint) (*organization.Organization, error)
}

// UsageHandler handles token usage API requests
type UsageHandler struct {
	// budgetAlerts reads budget events and their delivery logs; nil answers
	// an empty list.
	budgetAlerts *budgetalerts.Service
	usageService *tokenusage.Service
	limitService *usagelimits.Service
	userService  *user.Service
	orgDirectory OrgDirectory
	// teamService answers the two containment questions the team analytics
	// surface asks — is this team in the caller's org, is the caller on it —
	// and lists the caller's teams for the picker. Nil disables that surface
	// (404) rather than failing boot.
	teamService *team.Service
	// valueReader answers the analytics value view (spend against reported
	// outcomes). Nil answers 503 on that one route rather than failing boot.
	valueReader ValueReader
	toolReader  ToolReader
	// sessionReader answers the Insights session views (handler_sessions.go).
	// Nil answers 503 on those routes rather than failing boot.
	sessionReader SessionReader
	// summaryReader answers the generated-text views (handler_insights.go).
	// Nil, or one that reports itself disabled, answers 503 on those routes.
	summaryReader SummaryReader
	// routingReader answers the tokamak/auto routing report
	// (handler_routing.go). Nil answers 503 on that route.
	routingReader RoutingReader
	// agentDirectory verifies agent budget targets; nil refuses agent budgets.
	agentDirectory AgentDirectory
}

// NewUsageHandler creates a new UsageHandler
// ProvideUsageHandler is the Wire provider: NewUsageHandler plus the budget
// alert service, which only the budget event reads need.
func ProvideUsageHandler(usageService *tokenusage.Service, limitService *usagelimits.Service, userService *user.Service, orgDirectory OrgDirectory, teamService *team.Service, valueReader ValueReader, toolReader ToolReader, sessionReader SessionReader, summaryReader SummaryReader, routingReader RoutingReader, budgetAlerts *budgetalerts.Service, agentDirectory AgentDirectory) *UsageHandler {
	h := NewUsageHandler(usageService, limitService, userService, orgDirectory, teamService, valueReader, toolReader, sessionReader, summaryReader, routingReader)
	h.budgetAlerts = budgetAlerts
	h.agentDirectory = agentDirectory
	return h
}

func NewUsageHandler(usageService *tokenusage.Service, limitService *usagelimits.Service, userService *user.Service, orgDirectory OrgDirectory, teamService *team.Service, valueReader ValueReader, toolReader ToolReader, sessionReader SessionReader, summaryReader SummaryReader, routingReader RoutingReader) *UsageHandler {
	return &UsageHandler{
		usageService:  usageService,
		limitService:  limitService,
		userService:   userService,
		orgDirectory:  orgDirectory,
		teamService:   teamService,
		valueReader:   valueReader,
		toolReader:    toolReader,
		sessionReader: sessionReader,
		summaryReader: summaryReader,
		routingReader: routingReader,
	}
}

// GetMyUsage godoc
// @Summary Get current user's token usage
// @Description Returns token usage summary for the authenticated user within a date range
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {object} tokenusage.UsageResponse
// @Failure 401 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/me [get]
func (h *UsageHandler) GetMyUsage(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	userID := fmt.Sprintf("%d", user.ID)

	startDate, endDate := parseDateRange(c)

	usage, err := h.usageService.GetMyUsage(c.Request.Context(), userID, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get usage"})
		return
	}

	c.JSON(http.StatusOK, usage)
}

// GetMyDailyUsage godoc
// @Summary Get current user's daily token usage
// @Description Returns daily aggregated token usage for the authenticated user
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {array} tokenusage.DailyAggregate
// @Failure 401 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/me/daily [get]
func (h *UsageHandler) GetMyDailyUsage(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	userID := fmt.Sprintf("%d", user.ID)

	startDate, endDate := parseDateRange(c)

	dailyUsage, err := h.usageService.GetMyDailyUsage(c.Request.Context(), userID, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get daily usage"})
		return
	}

	c.JSON(http.StatusOK, dailyUsage)
}

// GetPlatformUsage godoc
// @Summary Get platform-wide token usage (Admin only)
// @Description Returns total platform token usage including top users and breakdown by model/provider
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {object} AdminPlatformUsageResponse
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage [get]
func (h *UsageHandler) GetPlatformUsage(c *gin.Context) {
	startDate, endDate := parseDateRange(c)
	source := c.DefaultQuery("source", "")

	usage, err := h.usageService.GetPlatformUsage(c.Request.Context(), startDate, endDate, source)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get platform usage"})
		return
	}

	response := toAdminPlatformUsageResponse(usage)
	h.enrichTopUsersWithEmail(c.Request.Context(), response)
	c.JSON(http.StatusOK, response)
}

// GetPlatformUsageByOrganization godoc
// @Summary Get platform token usage grouped by organization (Admin only)
// @Description Returns token usage aggregated per owning organization within a date range
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {object} AdminOrgUsageResponse
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/by-organization [get]
func (h *UsageHandler) GetPlatformUsageByOrganization(c *gin.Context) {
	startDate, endDate := parseDateRange(c)

	organizations, err := h.usageService.GetUsageByOrganization(c.Request.Context(), startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get usage by organization"})
		return
	}
	if organizations == nil {
		organizations = []tokenusage.OrgUsageSummary{}
	}

	c.JSON(http.StatusOK, AdminOrgUsageResponse{
		Period: tokenusage.Period{
			StartDate: startDate,
			EndDate:   endDate,
		},
		Organizations: organizations,
	})
}

// GetAllUsersUsage godoc
// @Summary Get usage for all users (Admin only)
// @Description Returns paginated token usage for all users within a date range
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Param limit query int false "Number of users per page, defaults to 20"
// @Param offset query int false "Offset for pagination, defaults to 0"
// @Success 200 {object} AdminAllUsersUsageResponse
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/users [get]
func (h *UsageHandler) GetAllUsersUsage(c *gin.Context) {
	startDate, endDate := parseDateRange(c)

	limit := 20
	if limitStr := c.Query("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	offset := 0
	if offsetStr := c.Query("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	usage, err := h.usageService.GetAllUsersUsage(c.Request.Context(), startDate, endDate, limit, offset)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get users usage"})
		return
	}

	response := toAdminAllUsersUsageResponse(usage)
	h.enrichAllUsersWithEmail(c.Request.Context(), response)
	c.JSON(http.StatusOK, response)
}

// GetPlatformStatistics godoc
// @Summary Get platform usage statistics (Admin only)
// @Description Returns min/mean/max statistics for tokens, requests, and active users per time period
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD or ISO 8601), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD or ISO 8601), defaults to today"
// @Param granularity query string false "Time granularity: minutes, hours, days (default: days)"
// @Success 200 {object} AdminUsageStatistics
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/statistics [get]
func (h *UsageHandler) GetPlatformStatistics(c *gin.Context) {
	startDate, endDate := parseDateRange(c)
	granularity := tokenusage.ParseGranularity(c.DefaultQuery("granularity", "days"))

	stats, err := h.usageService.GetPlatformStatisticsWithGranularity(c.Request.Context(), startDate, endDate, granularity)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get platform statistics"})
		return
	}

	c.JSON(http.StatusOK, toAdminUsageStatistics(stats))
}

// GetPlatformDailyTrends godoc
// @Summary Get platform usage trends (Admin only)
// @Description Returns aggregated usage data for platform-wide charts with configurable granularity
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD or ISO 8601), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD or ISO 8601), defaults to today"
// @Param granularity query string false "Time granularity: minutes, hours, days (default: days)"
// @Param agent_type query string false "Filter by agent type: claude, minimax, codex. Empty = all."
// @Success 200 {array} AdminPlatformDailyTrend
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/trends/daily [get]
func (h *UsageHandler) GetPlatformDailyTrends(c *gin.Context) {
	startDate, endDate := parseDateRange(c)
	granularity := tokenusage.ParseGranularity(c.DefaultQuery("granularity", "days"))

	agentType := c.Query("agent_type")
	var providerFilter string
	switch agentType {
	case "claude":
		providerFilter = "anthropic"
	case "minimax", "tokamak":
		providerFilter = "minimax"
	case "codex":
		providerFilter = "openai"
	}

	trends, err := h.usageService.GetPlatformTrendsWithGranularity(c.Request.Context(), startDate, endDate, granularity, providerFilter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get daily trends"})
		return
	}

	c.JSON(http.StatusOK, toAdminPlatformDailyTrendsWithGranularity(trends, granularity))
}

// GetLeaderboard godoc
// @Summary Get user leaderboard (Admin only)
// @Description Returns paginated user leaderboard ranked by token usage
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Param sort_by query string false "Sort by field: tokens (default), requests, daily_avg, performance"
// @Param limit query int false "Number of entries per page, defaults to 10"
// @Param offset query int false "Offset for pagination, defaults to 0"
// @Param internal_only query bool false "Filter to internal users only (INTERNAL_EMAIL domains or approved invites). Defaults to false — leaderboard shows all users unless explicitly opted in."
// @Param agent_type query string false "Filter by worker type: claude, minimax, research. Empty = all."
// @Success 200 {object} AdminLeaderboardResponse
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/leaderboard [get]
func (h *UsageHandler) GetLeaderboard(c *gin.Context) {
	startDate, endDate := parseDateRange(c)

	sortBy := c.DefaultQuery("sort_by", "tokens")
	if sortBy != "tokens" && sortBy != "requests" && sortBy != "daily_avg" && sortBy != "performance" {
		sortBy = "tokens"
	}

	limit := 10
	if limitStr := c.Query("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 && parsed <= 100 {
			limit = parsed
		}
	}

	offset := 0
	if offsetStr := c.Query("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	// Default to ALL users; callers opt in to the internal-only view (BUG 3 fix).
	internalOnly := parseBoolQuery(c, "internal_only", false)

	agentType := c.Query("agent_type")
	var providerFilter string
	switch agentType {
	case "claude":
		providerFilter = "anthropic"
	case "minimax":
		providerFilter = "minimax"
	case "research":
		providerFilter = "research"
	}

	filter := tokenusage.LeaderboardFilter{
		StartDate:    startDate,
		EndDate:      endDate,
		SortBy:       sortBy,
		Limit:        limit,
		Offset:       offset,
		InternalOnly: internalOnly,
		Provider:     providerFilter,
	}

	leaderboard, err := h.usageService.GetLeaderboard(c.Request.Context(), filter)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get leaderboard"})
		return
	}

	response := toAdminLeaderboardResponse(leaderboard)
	h.enrichLeaderboardWithEmail(c.Request.Context(), response)
	c.JSON(http.StatusOK, response)
}

// GetPlatformStats godoc
// @Summary Get platform statistics (Admin only)
// @Description Returns aggregated platform statistics for stats cards
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Param internal_only query bool false "Filter to internal users only. Defaults to false."
// @Success 200 {object} AdminPlatformStats
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/stats [get]
func (h *UsageHandler) GetPlatformStats(c *gin.Context) {
	startDate, endDate := parseDateRange(c)

	internalOnly := parseBoolQuery(c, "internal_only", false)

	stats, err := h.usageService.GetPlatformStats(c.Request.Context(), startDate, endDate, internalOnly)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get platform stats"})
		return
	}

	response := toAdminPlatformStats(stats)
	h.enrichPlatformStatsWithEmail(c.Request.Context(), response)
	c.JSON(http.StatusOK, response)
}

// GetAdminUserUsageEnhanced godoc
// @Summary Get enhanced detailed usage for a specific user (Admin only)
// @Description Returns enhanced detailed token usage for a specific user including insights
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param userId path string true "User ID"
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Param internal_only query bool false "Filter for internal user ranking. Defaults to false."
// @Success 200 {object} AdminUserUsageDetailEnhanced
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/users/{userId}/enhanced [get]
func (h *UsageHandler) GetAdminUserUsageEnhanced(c *gin.Context) {
	userID := c.Param("userId")
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user ID required"})
		return
	}

	startDate, endDate := parseDateRange(c)

	internalOnly := parseBoolQuery(c, "internal_only", false)

	usage, err := h.usageService.GetUserEnhancedDetails(c.Request.Context(), userID, startDate, endDate, internalOnly)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get user usage"})
		return
	}

	response := toAdminUserUsageDetailEnhanced(usage)
	h.enrichUserUsageDetailEnhanced(c.Request.Context(), response)
	c.JSON(http.StatusOK, response)
}

// GetAdminUserUsage godoc
// @Summary Get detailed usage for a specific user (Admin only)
// @Description Returns detailed token usage for a specific user including breakdown by model/provider
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param userId path string true "User ID"
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {object} AdminUserUsageDetail
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /v1/usage/users/{userId} [get]
func (h *UsageHandler) GetAdminUserUsage(c *gin.Context) {
	userID := c.Param("userId")
	if userID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user ID required"})
		return
	}

	startDate, endDate := parseDateRange(c)

	usage, err := h.usageService.GetAdminUserUsage(c.Request.Context(), userID, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get user usage"})
		return
	}

	response := toAdminUserUsageDetail(usage)
	c.JSON(http.StatusOK, response)
}

// AdminUsageSummary is a usage summary for admin responses.
type AdminUsageSummary struct {
	Model                 string `json:"model,omitempty"`
	Provider              string `json:"provider,omitempty"`
	TotalPromptTokens     int64  `json:"total_prompt_tokens"`
	TotalCompletionTokens int64  `json:"total_completion_tokens"`
	TotalTokens           int64  `json:"total_tokens"`
	RequestCount          int64  `json:"request_count"`
	EstimatedCostUSD      string `json:"estimated_cost_usd,omitempty"`
	CacheReadTokens       int64  `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens   int64  `json:"cache_creation_tokens,omitempty"`
}

// AdminUserUsage represents a top user usage entry.
type AdminUserUsage struct {
	UserID                string `json:"user_id"`
	Email                 string `json:"email,omitempty"`
	TotalPromptTokens     int64  `json:"total_prompt_tokens"`
	TotalCompletionTokens int64  `json:"total_completion_tokens"`
	TotalTokens           int64  `json:"total_tokens"`
	RequestCount          int64  `json:"request_count"`
	EstimatedCostUSD      string `json:"estimated_cost_usd,omitempty"`
}

// AdminUserUsageDetail represents detailed usage for a specific user.
type AdminUserUsageDetail struct {
	UserID                string              `json:"user_id"`
	Email                 string              `json:"email,omitempty"`
	Username              string              `json:"username,omitempty"`
	TotalPromptTokens     int64               `json:"total_prompt_tokens"`
	TotalCompletionTokens int64               `json:"total_completion_tokens"`
	TotalTokens           int64               `json:"total_tokens"`
	RequestCount          int64               `json:"request_count"`
	EstimatedCostUSD      string              `json:"estimated_cost_usd,omitempty"`
	ByModel               []AdminUsageSummary `json:"by_model,omitempty"`
	ByProvider            []AdminUsageSummary `json:"by_provider,omitempty"`

	// Name and PrincipalKind ("agent") label an organization's agent, which
	// has no email. Filled by the scoped member listings.
	Name          string `json:"name,omitempty"`
	PrincipalKind string `json:"principal_kind,omitempty"`
}

// AdminPlatformUsageResponse represents platform usage data.
type AdminPlatformUsageResponse struct {
	Period       tokenusage.Period   `json:"period"`
	TotalUsage   AdminUsageSummary   `json:"total_usage"`
	ByModel      []AdminUsageSummary `json:"by_model"`
	ByProvider   []AdminUsageSummary `json:"by_provider"`
	TopUsers     []AdminUserUsage    `json:"top_users"`
	OwnerCostUSD string              `json:"owner_cost_usd,omitempty"`
}

// AdminOrgUsageResponse represents platform usage grouped by organization.
type AdminOrgUsageResponse struct {
	Period        tokenusage.Period            `json:"period"`
	Organizations []tokenusage.OrgUsageSummary `json:"organizations"`
}

// AdminAllUsersUsageResponse represents paginated user usage data without estimated costs.
type AdminAllUsersUsageResponse struct {
	Period tokenusage.Period      `json:"period"`
	Users  []AdminUserUsageDetail `json:"users"`
	Total  int64                  `json:"total"`
}

// AdminStatRow represents min/mean/max values for admin responses.
type AdminStatRow struct {
	Min  int64   `json:"min"`
	Mean float64 `json:"mean"`
	Max  int64   `json:"max"`
}

// AdminUsageStatistics represents platform statistics without cost data.
type AdminUsageStatistics struct {
	Period            tokenusage.Period `json:"period"`
	TotalDays         int               `json:"total_days"`
	TotalPeriods      int               `json:"total_periods"`
	Granularity       string            `json:"granularity"`
	TokensPerDay      AdminStatRow      `json:"tokens_per_day"`
	RequestsPerDay    AdminStatRow      `json:"requests_per_day"`
	ActiveUsersPerDay AdminStatRow      `json:"active_users_per_day"`
}

// AdminPlatformDailyTrend represents daily trend data for admin responses.
type AdminPlatformDailyTrend struct {
	Date                  string          `json:"date"`
	TotalPromptTokens     int64           `json:"total_prompt_tokens"`
	TotalCompletionTokens int64           `json:"total_completion_tokens"`
	TotalTokens           int64           `json:"total_tokens"`
	RequestCount          int64           `json:"request_count"`
	ActiveUsers           int64           `json:"active_users"`
	EstimatedCostUSD      decimal.Decimal `json:"estimated_cost_usd"`
}

// AdminUserDailyUsage represents daily usage for mini charts.
type AdminUserDailyUsage struct {
	Date        string `json:"date"`
	TotalTokens int64  `json:"total_tokens"`
}

// AdminLeaderboardEntry represents a single leaderboard entry.
type AdminLeaderboardEntry struct {
	Rank                  int     `json:"rank"`
	UserID                string  `json:"user_id"`
	Email                 string  `json:"email,omitempty"`
	Username              string  `json:"username,omitempty"`
	TotalPromptTokens     int64   `json:"total_prompt_tokens"`
	TotalCompletionTokens int64   `json:"total_completion_tokens"`
	TotalTokens           int64   `json:"total_tokens"`
	RequestCount          int64   `json:"request_count"`
	DailyAvgTokens        float64 `json:"daily_avg_tokens"`
	AvgTokensPerRequest   float64 `json:"avg_tokens_per_request"`
	// Deprecated: alias for AvgTokensPerRequest. Drop after v2.6 (target: 2026-09-01).
	Performance      float64               `json:"performance"`
	EstimatedCostUSD string                `json:"estimated_cost_usd"`
	DailyUsage       []AdminUserDailyUsage `json:"daily_usage,omitempty"`
}

// AdminLeaderboardResponse represents the paginated leaderboard response.
type AdminLeaderboardResponse struct {
	Period  tokenusage.Period       `json:"period"`
	Entries []AdminLeaderboardEntry `json:"entries"`
	Total   int64                   `json:"total"`
	Limit   int                     `json:"limit"`
	Offset  int                     `json:"offset"`
}

// AdminPlatformStats represents platform statistics for stats cards.
type AdminPlatformStats struct {
	Period        tokenusage.Period `json:"period"`
	TotalUsers    int64             `json:"total_users"`
	TotalTokens   int64             `json:"total_tokens"`
	TotalRequests int64             `json:"total_requests"`
	TopUserTokens int64             `json:"top_user_tokens"`
	TopUserID     string            `json:"top_user_id"`
	TopUserEmail  string            `json:"top_user_email,omitempty"`
}

// AdminDailyUsageDetail represents daily usage for enhanced user detail.
type AdminDailyUsageDetail struct {
	Date         string `json:"date"`
	TotalTokens  int64  `json:"total_tokens"`
	RequestCount int64  `json:"request_count"`
}

// AdminUserUsageDetailEnhanced represents enhanced user detail for modal.
type AdminUserUsageDetailEnhanced struct {
	UserID                string                  `json:"user_id"`
	Email                 string                  `json:"email,omitempty"`
	Username              string                  `json:"username,omitempty"`
	JoinedDate            string                  `json:"joined_date,omitempty"`
	TotalPromptTokens     int64                   `json:"total_prompt_tokens"`
	TotalCompletionTokens int64                   `json:"total_completion_tokens"`
	TotalTokens           int64                   `json:"total_tokens"`
	RequestCount          int64                   `json:"request_count"`
	DaysActive            int                     `json:"days_active"`
	GlobalRank            int                     `json:"global_rank"`
	DailyAvgTokens        float64                 `json:"daily_avg_tokens"`
	PeakUsageDay          *AdminDailyUsageDetail  `json:"peak_usage_day,omitempty"`
	MostUsedModel         string                  `json:"most_used_model,omitempty"`
	LastUpdated           string                  `json:"last_updated"`
	ByModel               []AdminUsageSummary     `json:"by_model,omitempty"`
	ByProvider            []AdminUsageSummary     `json:"by_provider,omitempty"`
	DailyUsage            []AdminDailyUsageDetail `json:"daily_usage,omitempty"`
}

func toAdminUsageSummary(summary tokenusage.UsageSummary) AdminUsageSummary {
	adminSummary := AdminUsageSummary{
		Model:                 summary.Model,
		Provider:              summary.Provider,
		TotalPromptTokens:     summary.TotalPromptTokens,
		TotalCompletionTokens: summary.TotalCompletionTokens,
		TotalTokens:           summary.TotalTokens,
		RequestCount:          summary.RequestCount,
		CacheReadTokens:       summary.CacheReadTokens,
		CacheCreationTokens:   summary.CacheCreationTokens,
	}

	if !summary.EstimatedCostUSD.IsZero() {
		adminSummary.EstimatedCostUSD = summary.EstimatedCostUSD.StringFixed(4)
	}

	return adminSummary
}

func toAdminUsageSummaries(summaries []tokenusage.UsageSummary) []AdminUsageSummary {
	result := make([]AdminUsageSummary, 0, len(summaries))
	for _, summary := range summaries {
		result = append(result, toAdminUsageSummary(summary))
	}
	return result
}

func toAdminUserUsage(user tokenusage.UserUsage) AdminUserUsage {
	adminUser := AdminUserUsage{
		UserID:                user.UserID,
		TotalPromptTokens:     user.TotalPromptTokens,
		TotalCompletionTokens: user.TotalCompletionTokens,
		TotalTokens:           user.TotalTokens,
		RequestCount:          user.RequestCount,
	}
	if !user.EstimatedCostUSD.IsZero() {
		adminUser.EstimatedCostUSD = user.EstimatedCostUSD.StringFixed(4)
	}
	return adminUser
}

func toAdminUserUsages(users []tokenusage.UserUsage) []AdminUserUsage {
	result := make([]AdminUserUsage, 0, len(users))
	for _, user := range users {
		result = append(result, toAdminUserUsage(user))
	}
	return result
}

func toAdminUserUsageDetailValue(detail tokenusage.UserUsageDetail) AdminUserUsageDetail {
	adminDetail := AdminUserUsageDetail{
		UserID:                detail.UserID,
		Email:                 detail.Email,
		Username:              detail.Username,
		TotalPromptTokens:     detail.TotalPromptTokens,
		TotalCompletionTokens: detail.TotalCompletionTokens,
		TotalTokens:           detail.TotalTokens,
		RequestCount:          detail.RequestCount,
		Name:                  detail.Name,
		PrincipalKind:         detail.PrincipalKind,
	}
	if !detail.EstimatedCostUSD.IsZero() {
		adminDetail.EstimatedCostUSD = detail.EstimatedCostUSD.StringFixed(4)
	}

	if len(detail.ByModel) > 0 {
		adminDetail.ByModel = toAdminUsageSummaries(detail.ByModel)
	}

	if len(detail.ByProvider) > 0 {
		adminDetail.ByProvider = toAdminUsageSummaries(detail.ByProvider)
	}

	return adminDetail
}

func toAdminUserUsageDetail(detail *tokenusage.UserUsageDetail) *AdminUserUsageDetail {
	if detail == nil {
		return nil
	}
	adminDetail := toAdminUserUsageDetailValue(*detail)
	return &adminDetail
}

// ToAdminPlatformUsageResponse converts a domain platform usage response to the admin DTO.
// Exported so other analytics endpoints can reuse the same wire format.
func ToAdminPlatformUsageResponse(usage *tokenusage.PlatformUsageResponse) *AdminPlatformUsageResponse {
	return toAdminPlatformUsageResponse(usage)
}

func toAdminPlatformUsageResponse(usage *tokenusage.PlatformUsageResponse) *AdminPlatformUsageResponse {
	if usage == nil {
		return nil
	}
	resp := &AdminPlatformUsageResponse{
		Period:     usage.Period,
		TotalUsage: toAdminUsageSummary(usage.TotalUsage),
		ByModel:    toAdminUsageSummaries(usage.ByModel),
		ByProvider: toAdminUsageSummaries(usage.ByProvider),
		TopUsers:   toAdminUserUsages(usage.TopUsers),
	}
	// Surface owner cost from the pre-computed estimated cost in usage summaries
	if !usage.TotalUsage.EstimatedCostUSD.IsZero() {
		resp.OwnerCostUSD = usage.TotalUsage.EstimatedCostUSD.StringFixed(4)
	}
	return resp
}

func toAdminAllUsersUsageResponse(usage *tokenusage.AllUsersUsageResponse) *AdminAllUsersUsageResponse {
	if usage == nil {
		return nil
	}
	users := make([]AdminUserUsageDetail, 0, len(usage.Users))
	for _, user := range usage.Users {
		users = append(users, toAdminUserUsageDetailValue(user))
	}
	return &AdminAllUsersUsageResponse{
		Period: usage.Period,
		Users:  users,
		Total:  usage.Total,
	}
}

// ToAdminUsageStatistics converts domain statistics to the admin DTO.
// Exported for reuse by other analytics endpoints.
func ToAdminUsageStatistics(stats *tokenusage.UsageStatistics) *AdminUsageStatistics {
	return toAdminUsageStatistics(stats)
}

func toAdminUsageStatistics(stats *tokenusage.UsageStatistics) *AdminUsageStatistics {
	if stats == nil {
		return nil
	}
	granularity := string(stats.Granularity)
	if granularity == "" {
		granularity = "days"
	}
	totalPeriods := stats.TotalPeriods
	if totalPeriods == 0 {
		totalPeriods = stats.TotalDays
	}
	return &AdminUsageStatistics{
		Period:       stats.Period,
		TotalDays:    stats.TotalDays,
		TotalPeriods: totalPeriods,
		Granularity:  granularity,
		TokensPerDay: AdminStatRow{
			Min:  stats.TokensPerDay.Min,
			Mean: stats.TokensPerDay.Mean,
			Max:  stats.TokensPerDay.Max,
		},
		RequestsPerDay: AdminStatRow{
			Min:  stats.RequestsPerDay.Min,
			Mean: stats.RequestsPerDay.Mean,
			Max:  stats.RequestsPerDay.Max,
		},
		ActiveUsersPerDay: AdminStatRow{
			Min:  stats.ActiveUsersPerDay.Min,
			Mean: stats.ActiveUsersPerDay.Mean,
			Max:  stats.ActiveUsersPerDay.Max,
		},
	}
}

func toAdminPlatformDailyTrends(trends []tokenusage.PlatformDailyTrend) []AdminPlatformDailyTrend {
	result := make([]AdminPlatformDailyTrend, 0, len(trends))
	for _, t := range trends {
		result = append(result, AdminPlatformDailyTrend{
			Date:                  t.Date.Format("2006-01-02"),
			TotalPromptTokens:     t.TotalPromptTokens,
			TotalCompletionTokens: t.TotalCompletionTokens,
			TotalTokens:           t.TotalTokens,
			RequestCount:          t.RequestCount,
			EstimatedCostUSD:      t.EstimatedCostUSD,
			ActiveUsers:           t.ActiveUsers,
		})
	}
	return result
}

// ToAdminPlatformDailyTrendsWithGranularity converts domain trends to the admin DTO.
// Exported for reuse by other analytics endpoints.
func ToAdminPlatformDailyTrendsWithGranularity(trends []tokenusage.PlatformDailyTrend, granularity tokenusage.Granularity) []AdminPlatformDailyTrend {
	return toAdminPlatformDailyTrendsWithGranularity(trends, granularity)
}

func toAdminPlatformDailyTrendsWithGranularity(trends []tokenusage.PlatformDailyTrend, granularity tokenusage.Granularity) []AdminPlatformDailyTrend {
	if granularity == tokenusage.GranularityDays {
		return toAdminPlatformDailyTrends(trends)
	}

	result := make([]AdminPlatformDailyTrend, 0, len(trends))
	for _, t := range trends {
		result = append(result, AdminPlatformDailyTrend{
			Date:                  t.Date.Format("2006-01-02T15:04:05Z"),
			TotalPromptTokens:     t.TotalPromptTokens,
			TotalCompletionTokens: t.TotalCompletionTokens,
			TotalTokens:           t.TotalTokens,
			RequestCount:          t.RequestCount,
			ActiveUsers:           t.ActiveUsers,
			EstimatedCostUSD:      t.EstimatedCostUSD,
		})
	}
	return result
}

func toAdminLeaderboardResponse(leaderboard *tokenusage.LeaderboardResponse) *AdminLeaderboardResponse {
	if leaderboard == nil {
		return nil
	}

	entries := make([]AdminLeaderboardEntry, 0, len(leaderboard.Entries))
	for _, e := range leaderboard.Entries {
		dailyUsage := make([]AdminUserDailyUsage, 0, len(e.DailyUsage))
		for _, d := range e.DailyUsage {
			dailyUsage = append(dailyUsage, AdminUserDailyUsage{
				Date:        d.Date.Format("2006-01-02"),
				TotalTokens: d.TotalTokens,
			})
		}

		entries = append(entries, AdminLeaderboardEntry{
			Rank:                  e.Rank,
			UserID:                e.UserID,
			Email:                 e.Email,
			Username:              e.Username,
			TotalPromptTokens:     e.TotalPromptTokens,
			TotalCompletionTokens: e.TotalCompletionTokens,
			TotalTokens:           e.TotalTokens,
			RequestCount:          e.RequestCount,
			DailyAvgTokens:        e.DailyAvgTokens,
			AvgTokensPerRequest:   e.AvgTokensPerRequest,
			Performance:           e.AvgTokensPerRequest, // Deprecated alias; drop after v2.6 (2026-09-01).
			EstimatedCostUSD:      e.EstimatedCostUSD.String(),
			DailyUsage:            dailyUsage,
		})
	}

	return &AdminLeaderboardResponse{
		Period:  leaderboard.Period,
		Entries: entries,
		Total:   leaderboard.Total,
		Limit:   leaderboard.Limit,
		Offset:  leaderboard.Offset,
	}
}

func toAdminPlatformStats(stats *tokenusage.PlatformStats) *AdminPlatformStats {
	if stats == nil {
		return nil
	}

	return &AdminPlatformStats{
		Period:        stats.Period,
		TotalUsers:    stats.TotalUsers,
		TotalTokens:   stats.TotalTokens,
		TotalRequests: stats.TotalRequests,
		TopUserTokens: stats.TopUserTokens,
		TopUserID:     stats.TopUserID,
		TopUserEmail:  stats.TopUserEmail,
	}
}

func toAdminUserUsageDetailEnhanced(detail *tokenusage.UserUsageDetailEnhanced) *AdminUserUsageDetailEnhanced {
	if detail == nil {
		return nil
	}

	// Convert daily usage
	dailyUsage := make([]AdminDailyUsageDetail, 0, len(detail.DailyUsage))
	for _, d := range detail.DailyUsage {
		dailyUsage = append(dailyUsage, AdminDailyUsageDetail{
			Date:         d.Date.Format("2006-01-02"),
			TotalTokens:  d.TotalTokens,
			RequestCount: d.RequestCount,
		})
	}

	// Convert peak usage day
	var peakUsageDay *AdminDailyUsageDetail
	if detail.PeakUsageDay != nil {
		peakUsageDay = &AdminDailyUsageDetail{
			Date:         detail.PeakUsageDay.Date.Format("2006-01-02"),
			TotalTokens:  detail.PeakUsageDay.TotalTokens,
			RequestCount: detail.PeakUsageDay.RequestCount,
		}
	}

	// Convert joined date
	joinedDate := ""
	if detail.JoinedDate != nil {
		joinedDate = detail.JoinedDate.Format("2006-01-02")
	}

	return &AdminUserUsageDetailEnhanced{
		UserID:                detail.UserID,
		Email:                 detail.Email,
		Username:              detail.Username,
		JoinedDate:            joinedDate,
		TotalPromptTokens:     detail.TotalPromptTokens,
		TotalCompletionTokens: detail.TotalCompletionTokens,
		TotalTokens:           detail.TotalTokens,
		RequestCount:          detail.RequestCount,
		DaysActive:            detail.DaysActive,
		GlobalRank:            detail.GlobalRank,
		DailyAvgTokens:        detail.DailyAvgTokens,
		PeakUsageDay:          peakUsageDay,
		MostUsedModel:         detail.MostUsedModel,
		LastUpdated:           detail.LastUpdated.Format("2006-01-02T15:04:05Z"),
		ByModel:               toAdminUsageSummaries(detail.ByModel),
		ByProvider:            toAdminUsageSummaries(detail.ByProvider),
		DailyUsage:            dailyUsage,
	}
}

func (h *UsageHandler) enrichTopUsersWithEmail(ctx context.Context, response *AdminPlatformUsageResponse) {
	if response == nil || h.userService == nil || len(response.TopUsers) == 0 {
		return
	}

	for i := range response.TopUsers {
		userID := response.TopUsers[i].UserID
		parsedID, err := strconv.ParseUint(userID, 10, 64)
		if err != nil {
			continue
		}

		userProfile, err := h.userService.GetByID(ctx, uint(parsedID))
		if err != nil || userProfile == nil {
			continue
		}

		email := ""
		if userProfile.Email != nil {
			email = strings.TrimSpace(*userProfile.Email)
		}
		if email == "" && userProfile.Username != nil {
			candidate := strings.TrimSpace(*userProfile.Username)
			if strings.Contains(candidate, "@") {
				email = candidate
			}
		}
		if email == "" {
			continue
		}

		response.TopUsers[i].Email = email
	}
}

func (h *UsageHandler) enrichAllUsersWithEmail(ctx context.Context, response *AdminAllUsersUsageResponse) {
	if response == nil || h.userService == nil || len(response.Users) == 0 {
		return
	}

	for i := range response.Users {
		userID := response.Users[i].UserID
		parsedID, err := strconv.ParseUint(userID, 10, 64)
		if err != nil {
			continue
		}

		userProfile, err := h.userService.GetByID(ctx, uint(parsedID))
		if err != nil || userProfile == nil {
			continue
		}

		email := ""
		if userProfile.Email != nil {
			email = strings.TrimSpace(*userProfile.Email)
		}
		if email == "" && userProfile.Username != nil {
			candidate := strings.TrimSpace(*userProfile.Username)
			if strings.Contains(candidate, "@") {
				email = candidate
			}
		}
		if email != "" {
			response.Users[i].Email = email
		}

		// Also set username if available
		if userProfile.Username != nil {
			response.Users[i].Username = strings.TrimSpace(*userProfile.Username)
		}
	}
}

func (h *UsageHandler) enrichLeaderboardWithEmail(ctx context.Context, response *AdminLeaderboardResponse) {
	if response == nil || h.userService == nil || len(response.Entries) == 0 {
		return
	}

	for i := range response.Entries {
		userID := response.Entries[i].UserID
		parsedID, err := strconv.ParseUint(userID, 10, 64)
		if err != nil {
			continue
		}

		userProfile, err := h.userService.GetByID(ctx, uint(parsedID))
		if err != nil || userProfile == nil {
			continue
		}

		email := ""
		if userProfile.Email != nil {
			email = strings.TrimSpace(*userProfile.Email)
		}
		if email == "" && userProfile.Username != nil {
			candidate := strings.TrimSpace(*userProfile.Username)
			if strings.Contains(candidate, "@") {
				email = candidate
			}
		}
		if email != "" {
			response.Entries[i].Email = email
		}

		// Also set username if available
		if userProfile.Username != nil {
			response.Entries[i].Username = strings.TrimSpace(*userProfile.Username)
		}
	}
}

func (h *UsageHandler) enrichPlatformStatsWithEmail(ctx context.Context, response *AdminPlatformStats) {
	if response == nil || h.userService == nil || response.TopUserID == "" {
		return
	}

	parsedID, err := strconv.ParseUint(response.TopUserID, 10, 64)
	if err != nil {
		return
	}

	userProfile, err := h.userService.GetByID(ctx, uint(parsedID))
	if err != nil || userProfile == nil {
		return
	}

	email := ""
	if userProfile.Email != nil {
		email = strings.TrimSpace(*userProfile.Email)
	}
	if email == "" && userProfile.Username != nil {
		candidate := strings.TrimSpace(*userProfile.Username)
		if strings.Contains(candidate, "@") {
			email = candidate
		}
	}
	if email != "" {
		response.TopUserEmail = email
	}
}

func (h *UsageHandler) enrichUserUsageDetailEnhanced(ctx context.Context, response *AdminUserUsageDetailEnhanced) {
	if response == nil || h.userService == nil || response.UserID == "" {
		return
	}

	parsedID, err := strconv.ParseUint(response.UserID, 10, 64)
	if err != nil {
		return
	}

	userProfile, err := h.userService.GetByID(ctx, uint(parsedID))
	if err != nil || userProfile == nil {
		return
	}

	email := ""
	if userProfile.Email != nil {
		email = strings.TrimSpace(*userProfile.Email)
	}
	if email == "" && userProfile.Username != nil {
		candidate := strings.TrimSpace(*userProfile.Username)
		if strings.Contains(candidate, "@") {
			email = candidate
		}
	}
	if email != "" {
		response.Email = email
	}

	// Also set username if available
	if userProfile.Username != nil {
		response.Username = strings.TrimSpace(*userProfile.Username)
	}

	// Set joined date from user profile
	if userProfile.CreatedAt.Year() > 1 {
		response.JoinedDate = userProfile.CreatedAt.Format("2006-01-02")
	}
}

// maxDateRange is the maximum allowed date range for usage queries (1 year)
const maxDateRange = 365 * 24 * time.Hour

// parseDateTime attempts to parse a date/time string in multiple formats
// Supports: ISO 8601 (RFC3339), date-only (YYYY-MM-DD)
// Returns the parsed time and whether it was a date-only format
func parseDateTime(s string) (time.Time, bool, error) {
	// Try ISO 8601 / RFC3339 format first (e.g., "2026-02-04T18:19:47.214Z")
	if parsed, err := time.Parse(time.RFC3339, s); err == nil {
		return parsed, false, nil
	}
	// Try RFC3339Nano for higher precision
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return parsed, false, nil
	}
	// Try date-only format (e.g., "2026-02-04")
	if parsed, err := time.Parse("2006-01-02", s); err == nil {
		return parsed, true, nil
	}
	return time.Time{}, false, fmt.Errorf("unable to parse date/time: %s", s)
}

// parseBoolQuery parses a bool query param using strconv.ParseBool semantics
// (accepts 1/t/T/TRUE/true/True and 0/f/F/FALSE/false/False). Missing or
// unparseable values fall back to defaultValue. Tighter than the previous
// `c.Query("k") == "false"` pattern, which silently accepted any other input
// as `true`.
func parseBoolQuery(c *gin.Context, key string, defaultValue bool) bool {
	raw := c.Query(key)
	if raw == "" {
		return defaultValue
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return defaultValue
	}
	return v
}

// parseDateRange extracts start and end dates from query parameters
// It validates that startDate is before endDate and limits the maximum range to 1 year
// Supports both ISO datetime (for realtime queries) and date-only (for daily queries)
func parseDateRange(c *gin.Context) (time.Time, time.Time) {
	now := time.Now()
	endDate := now
	startDate := now.AddDate(0, 0, -30) // Default to last 30 days

	if startStr := c.Query("start_date"); startStr != "" {
		if parsed, isDateOnly, err := parseDateTime(startStr); err == nil {
			if isDateOnly {
				// For date-only, use start of day
				startDate = parsed
			} else {
				// For datetime, use exact time
				startDate = parsed
			}
		}
	}

	if endStr := c.Query("end_date"); endStr != "" {
		if parsed, isDateOnly, err := parseDateTime(endStr); err == nil {
			if isDateOnly {
				// For date-only, use end of day
				endDate = parsed.Add(24 * time.Hour)
			} else {
				// For datetime, use exact time
				endDate = parsed
			}
		}
	}

	// Ensure startDate is before endDate
	if startDate.After(endDate) {
		startDate, endDate = endDate, startDate
	}

	// Limit maximum range to prevent performance issues
	if endDate.Sub(startDate) > maxDateRange {
		startDate = endDate.Add(-maxDateRange)
	}

	return startDate, endDate
}

// parseActivityDateRange extracts start and end dates for activity queries (default 7 days)
// Supports both ISO datetime and date-only formats
func parseActivityDateRange(c *gin.Context) (time.Time, time.Time) {
	now := time.Now()
	endDate := now
	startDate := now.AddDate(0, 0, -7) // Default to last 7 days

	if startStr := c.Query("start_date"); startStr != "" {
		if parsed, isDateOnly, err := parseDateTime(startStr); err == nil {
			if isDateOnly {
				startDate = parsed
			} else {
				startDate = parsed
			}
		}
	}

	if endStr := c.Query("end_date"); endStr != "" {
		if parsed, isDateOnly, err := parseDateTime(endStr); err == nil {
			if isDateOnly {
				endDate = parsed.Add(24 * time.Hour)
			} else {
				endDate = parsed
			}
		}
	}

	return startDate, endDate
}
