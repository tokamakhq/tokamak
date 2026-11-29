// Package usagereports is the HTTP surface of the organization monthly usage
// report (domain/usagereport): an organization's owners and
// admins list, request and download its reports and set whether last month's
// report is generated and announced automatically
// (/v1/admin/active-org/usage-reports*, /v1/admin/active-org/usage-report-settings).
package usagereports

import (
	"bytes"
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/usagereport"
	"tokamak/core/internal/domain/usagereport/render"
)

// Handler serves the report routes.
type Handler struct {
	svc      *usagereport.Service
	features usagereport.FeatureSource
}

// NewHandler wires the handler.
func NewHandler(svc *usagereport.Service, features usagereport.FeatureSource) *Handler {
	return &Handler{svc: svc, features: features}
}

func activeOrg(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

func actor(c *gin.Context) *uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		id := uint(ar.Principal.ID)
		return &id
	}
	return nil
}

// scope resolves the active organization and reports whether the feature is
// on. It writes the error itself. The acting-organization response header is
// the gateway's to write (it strips any copy an upstream sets), so core does
// not set it here.
func (h *Handler) scope(c *gin.Context) (uint, bool, bool) {
	orgID := activeOrg(c)
	if orgID == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "no active organization"})
		return 0, false, false
	}
	on, err := h.features.FeatureEnabled(c.Request.Context(), orgID, usagereport.FeatureKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve organization features"})
		return 0, false, false
	}
	return orgID, on, true
}

// requireOn is scope for every route but the listing.
func (h *Handler) requireOn(c *gin.Context) (uint, bool) {
	orgID, on, ok := h.scope(c)
	if !ok {
		return 0, false
	}
	if !on {
		c.JSON(http.StatusForbidden, gin.H{"error": "usage reports are not enabled for this organization", "code": "feature_disabled"})
		return 0, false
	}
	return orgID, true
}

func fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, usagereport.ErrInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, usagereport.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	case errors.Is(err, usagereport.ErrExists):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "report_exists"})
	case errors.Is(err, usagereport.ErrNotReady):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "report_not_ready"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "usage report request failed"})
	}
}

// ── DTOs ────────────────────────────────────────────────────────────────────

type reportDTO struct {
	ID         string     `json:"id"`
	Month      string     `json:"month"`
	Label      string     `json:"label"`
	State      string     `json:"state"`
	Partial    bool       `json:"partial"`
	Trigger    string     `json:"trigger"`
	Error      string     `json:"error,omitempty"`
	CreatedBy  *uint      `json:"created_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	NotifiedAt *time.Time `json:"notified_at,omitempty"`
}

func toDTO(r usagereport.Report) reportDTO {
	return reportDTO{ID: r.ID, Month: r.Month.String(), Label: r.Month.Label(), State: string(r.State), Partial: r.Partial,
		Trigger: string(r.Trigger), Error: r.Error, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, FinishedAt: r.FinishedAt,
		NotifiedAt: r.NotifiedAt}
}

type settingsDTO struct {
	MonthlyAuto bool       `json:"monthly_auto"`
	EmailAdmins bool       `json:"email_admins"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

func toSettingsDTO(s usagereport.Settings) settingsDTO {
	out := settingsDTO{MonthlyAuto: s.MonthlyAuto, EmailAdmins: s.EmailAdmins}
	if !s.UpdatedAt.IsZero() {
		t := s.UpdatedAt
		out.UpdatedAt = &t
	}
	return out
}

type listResponse struct {
	FeatureEnabled  bool        `json:"feature_enabled"`
	EmailConfigured bool        `json:"email_configured"`
	Settings        settingsDTO `json:"settings"`
	Reports         []reportDTO `json:"reports"`
}

// List returns the organization's reports and settings.
//
// @Summary List the active organization's monthly usage reports
// @Tags Usage reports
// @Produce json
// @Security BearerAuth
// @Success 200 {object} listResponse
// @Router /v1/admin/active-org/usage-reports [get]
func (h *Handler) List(c *gin.Context) {
	orgID, on, ok := h.scope(c)
	if !ok {
		return
	}
	out := listResponse{FeatureEnabled: on, EmailConfigured: h.svc.EmailConfigured(), Reports: []reportDTO{},
		Settings: toSettingsDTO(usagereport.DefaultSettings(orgID))}
	if !on {
		c.JSON(http.StatusOK, out)
		return
	}
	ctx := c.Request.Context()
	reports, err := h.svc.List(ctx, orgID)
	if err != nil {
		fail(c, err)
		return
	}
	for _, r := range reports {
		out.Reports = append(out.Reports, toDTO(r))
	}
	st, err := h.svc.Settings(ctx, orgID)
	if err != nil {
		fail(c, err)
		return
	}
	out.Settings = toSettingsDTO(st)
	c.JSON(http.StatusOK, out)
}

type createRequest struct {
	Month      string `json:"month" binding:"required"`
	Regenerate bool   `json:"regenerate"`
}

// Create queues a report for one month.
//
// @Summary Generate a monthly usage report for the active organization
// @Tags Usage reports
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body createRequest true "Month (YYYY-MM) and whether to replace an existing report"
// @Success 202 {object} reportDTO
// @Failure 400 {object} map[string]string "Invalid or future month"
// @Failure 403 {object} map[string]string "Usage reports are off for the organization"
// @Failure 409 {object} map[string]string "A report for the month exists; pass regenerate"
// @Router /v1/admin/active-org/usage-reports [post]
func (h *Handler) Create(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	var req createRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "month is required (YYYY-MM)"})
		return
	}
	m, err := usagereport.ParseMonth(req.Month)
	if err != nil {
		fail(c, err)
		return
	}
	r, err := h.svc.Request(c.Request.Context(), orgID, m, req.Regenerate, actor(c), usagereport.TriggerManual)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusAccepted, toDTO(*r))
}

type detailResponse struct {
	Report   reportDTO             `json:"report"`
	Snapshot *usagereport.Snapshot `json:"snapshot"`
}

// Get returns one report and, once it is done, its snapshot.
//
// @Summary One monthly usage report with its figures
// @Tags Usage reports
// @Produce json
// @Security BearerAuth
// @Param reportId path string true "Report id"
// @Success 200 {object} detailResponse
// @Failure 404 {object} map[string]string
// @Router /v1/admin/active-org/usage-reports/{reportId} [get]
func (h *Handler) Get(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	r, snap, err := h.svc.Snapshot(c.Request.Context(), orgID, c.Param("reportId"))
	if err != nil && !errors.Is(err, usagereport.ErrNotReady) {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, detailResponse{Report: toDTO(*r), Snapshot: snap})
}

// HTML downloads the report document.
//
// @Summary Download a monthly usage report as HTML (prints to PDF)
// @Tags Usage reports
// @Produce html
// @Security BearerAuth
// @Param reportId path string true "Report id"
// @Success 200 {string} string "HTML document"
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string "The report has not finished"
// @Router /v1/admin/active-org/usage-reports/{reportId}/report.html [get]
func (h *Handler) HTML(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	r, snap, err := h.svc.Snapshot(c.Request.Context(), orgID, c.Param("reportId"))
	if err != nil {
		fail(c, err)
		return
	}
	var buf bytes.Buffer
	if err := render.HTML(&buf, r.ID, snap); err != nil {
		fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+render.FileBase(snap)+`.html"`)
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "text/html; charset=utf-8", buf.Bytes())
}

// Zip downloads the CSV bundle.
//
// @Summary Download a monthly usage report as a zip of CSV files
// @Tags Usage reports
// @Produce application/zip
// @Security BearerAuth
// @Param reportId path string true "Report id"
// @Success 200 {file} file "Zip of CSV files"
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string "The report has not finished"
// @Router /v1/admin/active-org/usage-reports/{reportId}/report.zip [get]
func (h *Handler) Zip(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	_, snap, err := h.svc.Snapshot(c.Request.Context(), orgID, c.Param("reportId"))
	if err != nil {
		fail(c, err)
		return
	}
	var buf bytes.Buffer
	if err := render.Zip(&buf, snap); err != nil {
		fail(c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+render.FileBase(snap)+`.zip"`)
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// GetSettings returns the organization's report settings.
//
// @Summary The active organization's usage report settings
// @Tags Usage reports
// @Produce json
// @Security BearerAuth
// @Success 200 {object} settingsDTO
// @Router /v1/admin/active-org/usage-report-settings [get]
func (h *Handler) GetSettings(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	st, err := h.svc.Settings(c.Request.Context(), orgID)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toSettingsDTO(st))
}

type settingsRequest struct {
	MonthlyAuto *bool `json:"monthly_auto"`
	EmailAdmins *bool `json:"email_admins"`
}

// UpdateSettings changes the organization's report settings. Omitted fields
// keep their value.
//
// @Summary Change the active organization's usage report settings
// @Tags Usage reports
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body settingsRequest true "Fields to change"
// @Success 200 {object} settingsDTO
// @Failure 400 {object} map[string]string
// @Router /v1/admin/active-org/usage-report-settings [put]
func (h *Handler) UpdateSettings(c *gin.Context) {
	orgID, ok := h.requireOn(c)
	if !ok {
		return
	}
	var req settingsRequest
	if err := c.ShouldBindJSON(&req); err != nil || (req.MonthlyAuto == nil && req.EmailAdmins == nil) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "set monthly_auto and/or email_admins"})
		return
	}
	ctx := c.Request.Context()
	st, err := h.svc.Settings(ctx, orgID)
	if err != nil {
		fail(c, err)
		return
	}
	if req.MonthlyAuto != nil {
		st.MonthlyAuto = *req.MonthlyAuto
	}
	if req.EmailAdmins != nil {
		st.EmailAdmins = *req.EmailAdmins
	}
	st.OrganizationID = orgID
	st.UpdatedBy = actor(c)
	saved, err := h.svc.SaveSettings(ctx, st)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toSettingsDTO(saved))
}
