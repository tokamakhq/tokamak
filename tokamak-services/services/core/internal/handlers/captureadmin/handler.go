// Package captureadmin is the HTTP surface of data capture's controls: an
// organization's admins read and change what is recorded and where it goes
// (/v1/admin/active-org/capture-*), and platform admins see the same settings
// and counts per organization (/v1/admin/organizations/:id/capture). Every
// write is audit-logged; a destination secret goes in and never comes out.
package captureadmin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/application/audit"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/capture"
)

// Handler serves the capture control routes.
type Handler struct {
	svc     *capture.Service
	audit   *audit.AdminAuditLogger
	presign time.Duration
	// observe, when set (tests), sees every audit entry the handler writes.
	observe func(audit.AdminAuditEntry)
}

// NewHandler wires the handler; audit may be nil.
func NewHandler(svc *capture.Service, auditLogger *audit.AdminAuditLogger, cfg *config.Config) *Handler {
	h := &Handler{svc: svc, audit: auditLogger}
	if cfg != nil {
		h.presign = cfg.CapturePresignTTL
	}
	return h
}

// Service exposes the capture service to sibling handlers.
func (h *Handler) Service() *capture.Service { return h.svc }

func activeOrg(c *gin.Context) uint {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.OrgID > 0 {
		return uint(ar.Principal.OrgID)
	}
	return 0
}

func actor(c *gin.Context) (*uint, string, string) {
	if ar, ok := contract.AuthorizedRequestFromContext(c); ok && ar.Principal.ID > 0 {
		id := uint(ar.Principal.ID)
		return &id, strconv.FormatInt(ar.Principal.ID, 10), ar.Principal.Email
	}
	return nil, "", ""
}

func (h *Handler) log(c *gin.Context, action string, orgID uint, payload any, status int, err error) {
	if h.audit == nil && h.observe == nil {
		return
	}
	_, id, email := actor(c)
	entry := audit.AdminAuditEntry{AdminUserID: id, AdminEmail: email, Action: action,
		Resource: "organization_capture", ResourceID: strconv.FormatUint(uint64(orgID), 10), Payload: payload,
		StatusCode: status, IPAddress: c.ClientIP(), UserAgent: c.Request.UserAgent(), Error: err}
	if h.observe != nil {
		h.observe(entry)
	}
	if h.audit != nil {
		h.audit.Log(c.Request.Context(), entry)
	}
}

func fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, capture.ErrInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, capture.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	case errors.Is(err, capture.ErrNotMember):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "not_a_member"})
	case errors.Is(err, capture.ErrSelfExportDisabled):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "code": "member_export_disabled"})
	case errors.Is(err, capture.ErrExportInProgress):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "export_in_progress"})
	case errors.Is(err, capture.ErrStorageIntegrity):
		// The detail (sizes, names) stays server-side.
		_ = c.Error(err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the stored object is incomplete or damaged", "code": "storage_integrity"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}

// ── DTOs ────────────────────────────────────────────────────────────────────

type destinationDTO struct {
	Bucket      string     `json:"bucket"`
	Region      string     `json:"region"`
	Endpoint    string     `json:"endpoint"`
	Prefix      string     `json:"prefix"`
	PathStyle   bool       `json:"path_style"`
	AccessKeyID string     `json:"access_key_id"`
	SecretSet   bool       `json:"secret_set"`
	VerifiedAt  *time.Time `json:"verified_at,omitempty"`
	LastError   *string    `json:"last_error,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func toDestinationDTO(d capture.Destination) *destinationDTO {
	return &destinationDTO{Bucket: d.Bucket, Region: d.Region, Endpoint: d.Endpoint, Prefix: d.Prefix, PathStyle: d.PathStyle,
		AccessKeyID: d.MaskedAccessKey(), SecretSet: d.SecretCiphertext != "", VerifiedAt: d.VerifiedAt, LastError: d.LastError,
		UpdatedAt: d.UpdatedAt}
}

type overviewDTO struct {
	Available       bool             `json:"available"`
	FeatureEnabled  bool             `json:"feature_enabled"`
	Settings        capture.Settings `json:"settings"`
	Destination     *destinationDTO  `json:"destination"`
	DestinationKind string           `json:"destination_kind"`
	PlatformBucket  *platformBucket  `json:"platform_bucket"`
	Stats           capture.Stats    `json:"stats"`
	CipherAvailable bool             `json:"cipher_available"`
}

type platformBucket struct {
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	QuotaBytes int64  `json:"quota_bytes"`
}

func (h *Handler) overview(c *gin.Context, orgID uint) (overviewDTO, error) {
	ctx := c.Request.Context()
	out := overviewDTO{Available: h.svc.Available(), DestinationKind: capture.DestinationPlatform}
	if !out.Available {
		return out, nil
	}
	st, on, err := h.svc.Settings(ctx, orgID)
	if err != nil {
		return out, err
	}
	out.Settings, out.FeatureEnabled = st, on
	if d, err := h.svc.Destination(ctx, orgID); err == nil {
		out.Destination = toDestinationDTO(d)
		out.DestinationKind = capture.DestinationOrg
	}
	if p, err := h.svc.StoreFor(ctx, orgID, capture.DestinationPlatform); err == nil {
		out.PlatformBucket = &platformBucket{Bucket: p.Bucket(), Prefix: p.Prefix(), QuotaBytes: h.svc.Config().PlatformQuotaBytes}
	}
	out.Stats, _ = h.svc.Stats(ctx, orgID)
	out.CipherAvailable = h.svc.CipherAvailable()
	return out, nil
}

// ── active organization ─────────────────────────────────────────────────────

// GetSettings returns the active organization's capture settings, destination
// (without its secret) and counters.
func (h *Handler) GetSettings(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	out, err := h.overview(c, org)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

type settingsRequest struct {
	Mode                *string   `json:"mode"`
	Images              *string   `json:"images"`
	RawSSE              *bool     `json:"raw_sse"`
	RetentionDays       *int      `json:"retention_days"`
	MemberOptOutAllowed *bool     `json:"member_opt_out_allowed"`
	MemberSelfExport    *bool     `json:"member_self_export"`
	RequireTag          *bool     `json:"require_tag"`
	Redact              *bool     `json:"redact"`
	DefaultTags         *[]string `json:"default_tags"`
}

func (h *Handler) updateSettings(c *gin.Context, org uint) {
	var req settingsRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	before, _, err := h.svc.Settings(c.Request.Context(), org)
	if err != nil {
		fail(c, err)
		return
	}
	next := before
	if req.Mode != nil {
		next.Mode = capture.Mode(*req.Mode)
	}
	if req.Images != nil {
		next.Images = capture.Images(*req.Images)
	}
	if req.RawSSE != nil {
		next.RawSSE = *req.RawSSE
	}
	if req.RetentionDays != nil {
		next.RetentionDays = *req.RetentionDays
	}
	if req.MemberOptOutAllowed != nil {
		next.MemberOptOutAllowed = *req.MemberOptOutAllowed
	}
	if req.MemberSelfExport != nil {
		next.MemberSelfExport = *req.MemberSelfExport
	}
	if req.RequireTag != nil {
		next.RequireTag = *req.RequireTag
	}
	if req.Redact != nil {
		next.Redact = *req.Redact
	}
	if req.DefaultTags != nil {
		tags, rejected := normalizeTags(*req.DefaultTags)
		if rejected > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "default_tags: every tag must match ^[a-z0-9][a-z0-9._:/@-]{0,63}$ (at most 16)"})
			return
		}
		next.DefaultTags = tags
	}
	next.OrganizationID = org
	next.UpdatedBy, _, _ = actor(c)
	saved, err := h.svc.UpdateSettings(c.Request.Context(), next)
	h.log(c, "capture.settings.update", org, gin.H{"before": before, "after": next}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": saved})
}

// UpdateSettings changes the active organization's settings (partial).
func (h *Handler) UpdateSettings(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	h.updateSettings(c, org)
}

type destinationRequest struct {
	Bucket          string `json:"bucket"`
	Region          string `json:"region"`
	Endpoint        string `json:"endpoint"`
	Prefix          string `json:"prefix"`
	PathStyle       bool   `json:"path_style"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// SetDestination stores the active organization's own bucket and verifies it.
func (h *Handler) SetDestination(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	var req destinationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	d, err := h.svc.SetDestination(c.Request.Context(), capture.Destination{OrganizationID: org, Bucket: req.Bucket,
		Region: req.Region, Endpoint: req.Endpoint, Prefix: req.Prefix, PathStyle: req.PathStyle,
		AccessKeyID: req.AccessKeyID, SecretAccessKey: req.SecretAccessKey})
	h.log(c, "capture.destination.set", org, gin.H{"bucket": req.Bucket, "region": req.Region, "endpoint": req.Endpoint,
		"prefix": req.Prefix, "secret_changed": req.SecretAccessKey != ""}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	// Verify immediately so the page shows the outcome of the save.
	if verified, verr := h.svc.VerifyDestination(c.Request.Context(), org); verr == nil || verified.Bucket != "" {
		d = verified
	}
	c.JSON(http.StatusOK, gin.H{"data": toDestinationDTO(d)})
}

// DeleteDestination returns the organization to the platform bucket.
func (h *Handler) DeleteDestination(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	err := h.svc.DeleteDestination(c.Request.Context(), org)
	h.log(c, "capture.destination.delete", org, nil, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// VerifyDestination runs the put/get/delete probe again.
func (h *Handler) VerifyDestination(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	d, err := h.svc.VerifyDestination(c.Request.Context(), org)
	var probe *capture.ProbeError
	switch {
	case err == nil:
		c.JSON(http.StatusOK, gin.H{"data": toDestinationDTO(d), "ok": true})
	case errors.As(err, &probe):
		// The probe error is generic by construction (no hosts, no bodies);
		// the service logged the cause.
		c.JSON(http.StatusOK, gin.H{"data": toDestinationDTO(d), "ok": false, "error": probe.Error(), "error_code": probe.Code})
	default:
		fail(c, err)
	}
}

// RetryDeadLetters re-queues the organization's dead-lettered records.
func (h *Handler) RetryDeadLetters(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	n, err := h.svc.RetryDeadLetters(c.Request.Context(), org)
	h.log(c, "capture.dead_letters.retry", org, gin.H{"rows": n}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"requeued": n}})
}

type purgeRequest struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// UserID narrows the purge to one principal's records: a person, or the
	// backing principal of an agent (its principal_user_id). Empty = everyone.
	UserID string `json:"user_id"`
}

// Purge deletes captured records and their objects in a date range.
// A record whose object could not be deleted keeps its index row; the
// answer is then 502 with purge_incomplete and both counts, and repeating the
// purge retries exactly those records.
func (h *Handler) Purge(c *gin.Context) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return
	}
	var req purgeRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.From.IsZero() || req.To.IsZero() || !req.To.After(req.From) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from and to (RFC 3339, to after from) are required"})
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	if req.UserID != "" {
		if id, err := strconv.ParseUint(req.UserID, 10, 64); err != nil || id == 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a numeric user id"})
			return
		}
	}
	n, err := h.svc.Purge(c.Request.Context(), org, req.UserID, req.From, req.To)
	var partial *capture.PurgeIncompleteError
	failed := 0
	status := statusOf(err)
	if errors.As(err, &partial) {
		failed, status = partial.Failed, http.StatusBadGateway
	}
	h.log(c, "capture.purge", org, gin.H{"from": req.From, "to": req.To, "user_id": req.UserID, "records": n, "failed": failed}, status, err)
	switch {
	case partial != nil:
		c.JSON(http.StatusBadGateway, gin.H{"error": partial.Error(), "code": "purge_incomplete",
			"data": gin.H{"deleted": n, "failed": failed}})
	case err != nil:
		fail(c, err)
	default:
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": n, "failed": 0}})
	}
}

// ── platform ────────────────────────────────────────────────────────────────

func orgParam(c *gin.Context) (uint, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil || id == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid organization id"})
		return 0, false
	}
	return uint(id), true
}

// PlatformGet is the console's view of one organization: settings, where the
// data goes and counts. Never a record body.
func (h *Handler) PlatformGet(c *gin.Context) {
	org, ok := orgParam(c)
	if !ok {
		return
	}
	out, err := h.overview(c, org)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// PlatformUpdateSettings lets a platform admin set an organization's mode and
// retention (the organization's admins can change them afterwards).
func (h *Handler) PlatformUpdateSettings(c *gin.Context) {
	org, ok := orgParam(c)
	if !ok {
		return
	}
	h.updateSettings(c, org)
}

func statusOf(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, capture.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, capture.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, capture.ErrNotMember), errors.Is(err, capture.ErrSelfExportDisabled):
		return http.StatusForbidden
	case errors.Is(err, capture.ErrExportInProgress):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}
