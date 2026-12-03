package captureadmin

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/core/internal/domain/capture"
)

// The member surface (/v1/me/captures/*): any member of the active
// organization exports the requests they sent themselves, when the
// organization's administrators allow it (member_self_export). The subject is
// always the authenticated caller; a body naming anyone else is refused. The
// gateway pins the organization to the caller's own and admits management-
// class keys only; this file re-checks both, and the service confirms the
// live membership, because these routes carry no RBAC permission.

// selfCaller resolves the caller of a self route: a person (session, or a
// personal management key), never an agent key or a service principal, in
// their active organization. It answers 403 and reports false otherwise.
func selfCaller(c *gin.Context) (org, user uint, ok bool) {
	ar, present := contract.AuthorizedRequestFromContext(c)
	if !present || ar.Principal.ID <= 0 || ar.Principal.OrgID <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return 0, 0, false
	}
	p := ar.Principal
	if p.ServiceAccountID != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "an agent or service cannot export a member's data"})
		return 0, 0, false
	}
	// An allow-list, not a deny-list: these routes carry no RBAC permission,
	// so only a person (session) or a person's key is admitted; a service,
	// an unknown principal and any type added later are refused.
	switch p.Type {
	case contract.PrincipalUser, contract.PrincipalAPIKey:
	default:
		c.JSON(http.StatusForbidden, gin.H{"error": "an agent or service cannot export a member's data"})
		return 0, 0, false
	}
	// Captured prompts are management-plane data: an inference key never
	// reads them, even its owner's own.
	if (p.Type == contract.PrincipalAPIKey || p.APIKeyID != "") && p.KeyClass != contract.KeyClassManagement {
		c.JSON(http.StatusForbidden, gin.H{"error": "a management key or a signed-in session is required"})
		return 0, 0, false
	}
	return uint(p.OrgID), uint(p.ID), true //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
}

// SelfSummary is GET /v1/me/captures/summary: whether the active organization
// records, whether the caller may export, and the caller's own counts.
func (h *Handler) SelfSummary(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	from, to, err := parseRange(c)
	if badRange(c, err) {
		return
	}
	out, err := h.svc.SelfSummary(c.Request.Context(), org, user, from, to)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": out})
}

// SelfPreviewExport is GET /v1/me/captures/exports/preview.
func (h *Handler) SelfPreviewExport(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	req, err := previewRequestFrom(c)
	if badRange(c, err) {
		return
	}
	req.Annotations = c.Query("annotations") == "true"
	p, err := h.svc.PreviewSelfExport(c.Request.Context(), org, user, req)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

// SelfCreateExport is POST /v1/me/captures/exports.
func (h *Handler) SelfCreateExport(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	var req capture.ExportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	e, err := h.svc.CreateSelfExport(c.Request.Context(), org, user, req)
	h.log(c, "capture.export.create", org, gin.H{"scope": capture.ExportScopeSelf, "request": req, "export_id": e.ID}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": e})
}

// SelfExports is GET /v1/me/captures/exports: the caller's own exports.
func (h *Handler) SelfExports(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	rows, err := h.svc.SelfExports(c.Request.Context(), org, user)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows})
}

// SelfExport is GET /v1/me/captures/exports/:exportId: one of the caller's
// own exports with download links; anything else is 404.
func (h *Handler) SelfExport(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	id := c.Param("exportId")
	e, err := h.svc.SelfExportWithLinks(c.Request.Context(), org, user, id, h.presignTTL())
	serveLinks(&e, selfExportsLink)
	links := 0
	for _, f := range e.Files {
		if f.URL != "" {
			links++
		}
	}
	h.log(c, "capture.export.read", org, gin.H{"scope": capture.ExportScopeSelf, "export_id": id, "links": links}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": e})
}
