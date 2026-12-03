package captureadmin

import (
	"errors"
	"fmt"
	"io"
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

// headBytes is how much of a download is read before the status is
// committed: a source that fails within it gets an error response instead.
const headBytes = 32 << 10

// readHead fills buf from r, stopping early only on an error (io.EOF when
// the source ended).
func readHead(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// writeAttachment streams d as a download, closing it. The disposition is
// built by mime.FormatMediaType (quoting, RFC 2231 for anything non-ASCII),
// never by concatenation, so a file name cannot inject a header; only the
// base name is offered. Content-Length is the object's size when the store
// knows it.
//
// A source failure must never look like a complete file. Within the first
// headBytes nothing is committed yet, so it gets an error response; after
// that the status is on the wire, so the transfer must be aborted: the
// result says so (aborted), and the caller, after auditing the outcome,
// panics with http.ErrAbortHandler so net/http drops the connection (no
// terminating chunk, or short of Content-Length) and the client sees a
// failed transfer. No recovery middleware on the core engines catches that
// panic.
//
// The result is the download's real outcome for the audit log: the status
// sent and the error that ended it (nil for a complete transfer).
func writeAttachment(c *gin.Context, name, contentType string, d capture.Download) (status int, aborted bool, err error) {
	defer d.Body.Close()
	head := make([]byte, headBytes)
	n, err := readHead(d.Body, head)
	done := errors.Is(err, io.EOF)
	if done && d.Size >= 0 && int64(n) != d.Size {
		// The source ended before (or past) its known length: nothing is
		// committed yet, so this is an error response, not a short file.
		err, done = fmt.Errorf("stored object ended at %d of %d bytes: %w", n, d.Size, io.ErrUnexpectedEOF), false
	}
	if err != nil && !done {
		_ = c.Error(err) // the cause stays server-side: it may name local paths
		c.JSON(http.StatusInternalServerError, gin.H{"error": "the stored object could not be read"})
		return http.StatusInternalServerError, false, err
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)})
	if disposition == "" {
		disposition = "attachment"
	}
	hd := c.Writer.Header()
	hd.Set("Content-Type", contentType)
	hd.Set("Content-Disposition", disposition)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Cache-Control", "no-store")
	if d.Size >= 0 {
		hd.Set("Content-Length", strconv.FormatInt(d.Size, 10))
	}
	c.Status(http.StatusOK)
	if _, err := c.Writer.Write(head[:n]); err != nil {
		_ = c.Error(err)
		return http.StatusOK, true, err
	}
	if done {
		return http.StatusOK, false, nil
	}
	copied, err := io.Copy(c.Writer, d.Body)
	if err == nil && d.Size >= 0 && int64(n)+copied != d.Size {
		// An ordinary EOF short of the known length is not a complete file.
		err = fmt.Errorf("stored object ended at %d of %d bytes: %w", int64(n)+copied, d.Size, io.ErrUnexpectedEOF)
	}
	if err != nil {
		_ = c.Error(err)
		return http.StatusOK, true, err
	}
	return http.StatusOK, false, nil
}

// serveDownload streams d, then audits the real outcome: a complete
// transfer, a failure before anything was committed (an error response), or
// a transfer aborted after the headers (outcome "aborted"; the connection is
// then dropped by panicking with http.ErrAbortHandler, after the entry is
// written).
func (h *Handler) serveDownload(c *gin.Context, action string, org uint, payload gin.H, name, contentType string, d capture.Download) {
	status, aborted, err := writeAttachment(c, name, contentType, d)
	switch {
	case aborted:
		payload["outcome"] = "aborted"
	case err != nil:
		payload["outcome"] = "failed"
	default:
		payload["outcome"] = "complete"
	}
	h.log(c, action, org, payload, status, err)
	if aborted {
		panic(http.ErrAbortHandler)
	}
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
// one file of a finished export, served only when the store cannot presign
// (a presigning store's file is not found here: its links go to the bucket).
func (h *Handler) ExportFile(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	id, name := c.Param("exportId"), fileNameParam(c)
	payload := gin.H{"export_id": id, "file": name}
	f, d, err := h.svc.ExportFileDownload(c.Request.Context(), org, id, name)
	if err != nil {
		h.log(c, "capture.export.download", org, payload, statusOf(err), err)
		fail(c, err)
		return
	}
	h.serveDownload(c, "capture.export.download", org, payload, f.Name, exportContentType(f.Name), d)
}

// SelfExportFile is GET /v1/me/captures/exports/:exportId/files/*fileName:
// one file of the caller's own finished export.
func (h *Handler) SelfExportFile(c *gin.Context) {
	org, user, ok := selfCaller(c)
	if !ok {
		return
	}
	id, name := c.Param("exportId"), fileNameParam(c)
	payload := gin.H{"scope": capture.ExportScopeSelf, "export_id": id, "file": name}
	f, d, err := h.svc.SelfExportFileDownload(c.Request.Context(), org, user, id, name)
	if err != nil {
		h.log(c, "capture.export.download", org, payload, statusOf(err), err)
		fail(c, err)
		return
	}
	h.serveDownload(c, "capture.export.download", org, payload, f.Name, exportContentType(f.Name), d)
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
	payload := gin.H{"execution_id": id}
	d, err := h.svc.RecordRawDownload(c.Request.Context(), org, id)
	if err != nil {
		h.log(c, "capture.record.raw", org, payload, statusOf(err), err)
		fail(c, err)
		return
	}
	h.serveDownload(c, "capture.record.raw", org, payload, id+".json", "application/json", d)
}
