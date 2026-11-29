package usage

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"tokamak/contract"
	"tokamak/core/internal/domain/tokenusage"
)

// Usage API v2 (analytics A6): caller-facing generation detail, filtered
// activity, per-key aggregates, and the recent-generations listing. Every
// endpoint is scoped to the authenticated caller; org- and platform-scoped
// analytics stay on their separately gated surfaces.

const (
	maxListLimit     = 1000
	defaultListLimit = 50
	// maxRangeDays bounds every v2 date range so a single request cannot
	// demand an unbounded scan (R3: validate before the service call).
	maxRangeDays = 366
)

// GetGeneration godoc
// @Summary Get one generation by request id
// @Description Returns the caller's own generation (request-grade usage detail) for a request id
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param id query string true "Request id of the generation"
// @Success 200 {object} tokenusage.Generation
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /v1/generation [get]
func (h *UsageHandler) GetGeneration(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	requestID := strings.TrimSpace(c.Query("id"))
	if requestID == "" || len(requestID) > 255 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id query parameter is required"})
		return
	}

	gen, err := h.usageService.GetMyGeneration(c.Request.Context(), fmt.Sprintf("%d", user.ID), requestID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get generation"})
		return
	}
	if gen == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "generation not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gen})
}

// GetMyActivityV2 godoc
// @Summary Get the caller's activity time-series
// @Description Bucketed requests/tokens/cost from the rollups, filterable by model, provider, and granularity
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 7 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Param granularity query string false "5min (default), hour, or day"
// @Param model query string false "Exact public model id filter"
// @Param provider query string false "Exact provider filter"
// @Param api_key_id query string false "Exact API key id filter; 'none' selects unattributed traffic"
// @Success 200 {array} tokenusage.ActivityPoint
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /v1/usage/me/activity [get]
func (h *UsageHandler) GetMyActivityV2(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	startDate, endDate := parseActivityDateRange(c)
	if !validateRange(c, startDate, endDate) {
		return
	}

	granularity := tokenusage.Activity5Min
	switch strings.TrimSpace(c.Query("granularity")) {
	case "", "5min":
	case "hour":
		granularity = tokenusage.ActivityHour
	case "day":
		granularity = tokenusage.ActivityDay
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "granularity must be 5min, hour, or day"})
		return
	}

	apiKeyID, ok := parseKeyFilter(c)
	if !ok {
		return
	}

	points, err := h.usageService.GetMyActivity(c.Request.Context(), tokenusage.ActivityFilter{
		UserID:      fmt.Sprintf("%d", user.ID),
		StartDate:   startDate,
		EndDate:     endDate,
		Granularity: granularity,
		Model:       strings.ToLower(strings.TrimSpace(c.Query("model"))),
		Provider:    strings.TrimSpace(c.Query("provider")),
		APIKeyID:    apiKeyID,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get activity"})
		return
	}
	c.JSON(http.StatusOK, points)
}

// ListMyRequests godoc
// @Summary List the caller's recent generations
// @Description Cursor-paginated raw generations, newest first, filterable by model, provider, and outcome. Each row carries estimated_cost_usd, model, tokens, created_at, request_id/execution_id and billing_status (final|pending|not_billed|cancelled).
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD)"
// @Param end_date query string false "End date (YYYY-MM-DD)"
// @Param model query string false "Exact public model id filter"
// @Param provider query string false "Exact provider filter"
// @Param status query string false "success or error (default both)"
// @Param api_key_id query string false "Exact API key id filter; 'none' selects unattributed traffic"
// @Param limit query int false "Page size, 1..1000 (default 50)"
// @Param cursor query string false "Opaque cursor from the previous page"
// @Success 200 {object} tokenusage.GenerationPage
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /v1/usage/me/requests [get]
func (h *UsageHandler) ListMyRequests(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	startDate, endDate := parseDateRange(c)
	if !validateRange(c, startDate, endDate) {
		return
	}

	limit := defaultListLimit
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxListLimit {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("limit must be 1..%d", maxListLimit)})
			return
		}
		limit = parsed
	}

	var status tokenusage.RequestStatusFilter
	switch strings.TrimSpace(c.Query("status")) {
	case "":
		status = tokenusage.RequestsAll
	case "success":
		status = tokenusage.RequestsSuccess
	case "error":
		status = tokenusage.RequestsError
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "status must be success or error"})
		return
	}

	apiKeyID, ok := parseKeyFilter(c)
	if !ok {
		return
	}

	beforeCreatedAt, beforeID, ok := decodeCursor(c.Query("cursor"))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid cursor"})
		return
	}

	generations, hasMore, err := h.usageService.ListMyRequests(c.Request.Context(), tokenusage.RequestFilter{
		UserID:          fmt.Sprintf("%d", user.ID),
		Model:           strings.ToLower(strings.TrimSpace(c.Query("model"))),
		Provider:        strings.TrimSpace(c.Query("provider")),
		Status:          status,
		APIKeyID:        apiKeyID,
		StartDate:       startDate,
		EndDate:         endDate,
		Limit:           limit,
		BeforeCreatedAt: beforeCreatedAt,
		BeforeID:        beforeID,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list requests"})
		return
	}

	page := tokenusage.GenerationPage{Data: generations}
	if hasMore && len(generations) > 0 {
		last := generations[len(generations)-1]
		page.NextCursor = encodeCursor(last.CreatedAt, last.ID)
	}
	c.JSON(http.StatusOK, page)
}

// GetMyKeyUsage godoc
// @Summary Get the caller's usage per API key
// @Description Aggregates requests/tokens/cost/errors per API key; the null key groups unattributed traffic
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {array} tokenusage.KeyUsageSummary
// @Failure 401 {object} map[string]string
// @Router /v1/usage/me/keys [get]
func (h *UsageHandler) GetMyKeyUsage(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	startDate, endDate := parseDateRange(c)
	if !validateRange(c, startDate, endDate) {
		return
	}

	summaries, err := h.usageService.GetMyKeyUsage(c.Request.Context(), fmt.Sprintf("%d", user.ID), startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get key usage"})
		return
	}
	c.JSON(http.StatusOK, summaries)
}

// GetMyKeyDetail godoc
// @Summary Get one API key's usage drilldown
// @Description Totals, a daily series, and recent generations for one of the caller's keys; 'none' selects unattributed traffic
// @Tags Usage
// @Produce json
// @Security BearerAuth
// @Param apiKeyId path string true "API key id (UUID), or 'none' for unattributed traffic"
// @Param start_date query string false "Start date (YYYY-MM-DD), defaults to 30 days ago"
// @Param end_date query string false "End date (YYYY-MM-DD), defaults to today"
// @Success 200 {object} tokenusage.KeyUsageDetail
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /v1/usage/me/keys/{apiKeyId} [get]
func (h *UsageHandler) GetMyKeyDetail(c *gin.Context) {
	user, ok := contract.AppUserFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	apiKeyID, ok := validKeyFilterValue(c, c.Param("apiKeyId"))
	if !ok {
		return
	}
	startDate, endDate := parseDateRange(c)
	if !validateRange(c, startDate, endDate) {
		return
	}

	detail, err := h.usageService.GetMyKeyDetail(c.Request.Context(), fmt.Sprintf("%d", user.ID), apiKeyID, startDate, endDate)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get key usage detail"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": detail})
}

// parseKeyFilter reads the optional api_key_id query filter. Empty means
// "all"; otherwise the value must be a UUID or the literal "none"
// (unattributed traffic). Writes the 400 itself and reports whether to
// continue.
func parseKeyFilter(c *gin.Context) (string, bool) {
	raw := strings.TrimSpace(c.Query("api_key_id"))
	if raw == "" {
		return "", true
	}
	return validKeyFilterValue(c, raw)
}

// validKeyFilterValue validates a non-empty key filter or path value.
func validKeyFilterValue(c *gin.Context, raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == tokenusage.KeyFilterUnattributed {
		return raw, true
	}
	if _, err := uuid.Parse(raw); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "api_key_id must be a UUID or 'none'"})
		return "", false
	}
	return raw, true
}

// validateRange enforces the sanity every v2 range query shares (R3).
// Writes the error response itself and reports whether to continue.
func validateRange(c *gin.Context, start, end time.Time) bool {
	if end.Before(start) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "end_date must not precede start_date"})
		return false
	}
	if end.Sub(start) > maxRangeDays*24*time.Hour {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("date range must not exceed %d days", maxRangeDays)})
		return false
	}
	return true
}

// encodeCursor/decodeCursor wrap the keyset position in an opaque token:
// base64("<RFC3339Nano>|<id>"). Opaque so callers cannot construct offsets,
// stable because (created_at, id) is the listing's sort key.
func encodeCursor(createdAt time.Time, id int64) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(createdAt.UTC().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)))
}

func decodeCursor(raw string) (time.Time, int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, 0, true
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, 0, false
	}
	parts := strings.SplitN(string(decoded), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, 0, false
	}
	createdAt, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, 0, false
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return time.Time{}, 0, false
	}
	return createdAt, id, true
}
