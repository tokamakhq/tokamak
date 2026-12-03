package captureadmin

import (
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/capture"
)

// Served downloads. A store that cannot presign (local disk on a single-host
// deployment) leaves export and raw-record links to these routes, which sit
// under the same policies as the reads that list them: the organization
// export routes are org.admin, the self route is the caller's own export
// only. Links are relative to the API base ("v1/…"); the browser fetches
// them with its bearer token, so they are never usable on their own.

const (
	adminExportsLink = "v1/admin/active-org/captures/exports/"
	selfExportsLink  = "v1/me/captures/exports/"
	adminRecordsLink = "v1/admin/active-org/captures/records/"
)

// fileLink builds base/<exportId>/files/<name>, escaping each segment; a
// file name may contain "/" (data/part-00000.jsonl.gz), which the
// *fileName route parameter takes whole.
func fileLink(base, exportID, name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return base + url.PathEscape(exportID) + "/files/" + strings.Join(segs, "/")
}

// serveLinks points every file the store could not presign at a served route.
func serveLinks(e *capture.Export, base string) {
	for i := range e.Files {
		if e.Files[i].Served && e.Files[i].URL == "" {
			e.Files[i].URL = fileLink(base, e.ID, e.Files[i].Name)
		}
	}
}

func serveRawLink(d *capture.Detail, executionID string) {
	if d.RawServed && d.RawURL == "" {
		d.RawURL = adminRecordsLink + url.PathEscape(executionID) + "/raw"
	}
}

// fileNameParam is the *fileName catch-all without its leading slash.
func fileNameParam(c *gin.Context) string {
	return strings.TrimPrefix(c.Param("fileName"), "/")
}

// writeAttachment sends body as a download. The disposition is built by
// mime.FormatMediaType (quoting, RFC 2231 for anything non-ASCII), never by
// concatenation, so a file name cannot inject a header; only the base name
// is offered.
func writeAttachment(c *gin.Context, name, contentType string, body []byte) {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)})
	if disposition == "" {
		disposition = "attachment"
	}
	h := c.Writer.Header()
	h.Set("Content-Disposition", disposition)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	c.Data(http.StatusOK, contentType, body)
}

// exportContentType is the type for an export file. Everything but plain
// JSON and the dataset card downloads as bytes.
func exportContentType(name string) string {
	switch {
	case strings.HasSuffix(name, ".gz"):
		return "application/gzip"
	case strings.HasSuffix(name, ".json"):
		return "application/json"
	case strings.HasSuffix(name, ".md"):
		return "text/markdown; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// ExportFile is GET /v1/admin/active-org/captures/exports/:exportId/files/*fileName:
// one file of a finished export, served when the store cannot presign.
func (h *Handler) ExportFile(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	id, name := c.Param("exportId"), fileNameParam(c)
	f, body, err := h.svc.ExportFileBody(c.Request.Context(), org, id, name)
	h.log(c, "capture.export.download", org, gin.H{"export_id": id, "file": name}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	writeAttachment(c, f.Name, exportContentType(f.Name), body)
}

// SelfExportFile is GET /v1/me/captures/exports/:exportId/files/*fileName:
// one file of the caller's own finished export.
func (h *Handler) SelfExportFile(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	id, name := c.Param("exportId"), fileNameParam(c)
	f, body, err := h.svc.SelfExportFileBody(c.Request.Context(), org, user, id, name)
	h.log(c, "capture.export.download", org, gin.H{"scope": capture.ExportScopeSelf, "export_id": id, "file": name}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	writeAttachment(c, f.Name, exportContentType(f.Name), body)
}

// RecordRaw is GET /v1/admin/active-org/captures/records/:executionId/raw:
// one record's stored JSON, served when the store cannot presign. Audited
// like a record read.
func (h *Handler) RecordRaw(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	id := c.Param("executionId")
	body, err := h.svc.RecordRaw(c.Request.Context(), org, id)
	h.log(c, "capture.record.raw", org, gin.H{"execution_id": id}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	writeAttachment(c, id+".json", "application/json", body)
}
