package captureadmin

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/capture"
)

// The browse surface: search, record detail, sessions, labels and exports.
// Every read of captured content is audit-logged (who opened what); lists are
// logged by filter.

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, strings.ToLower(p))
		}
	}
	return out
}

// splitKeys splits a comma-separated list of opaque keys, keeping case (a
// session key is a client-chosen id, not a tag).
func splitKeys(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseTime reads an optional time query parameter: absent is the zero time,
// present must be RFC3339 (fractional seconds allowed, as the web's
// toISOString sends) or a bare UTC date.
func parseTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.DateOnly, v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("must be an RFC3339 time or a YYYY-MM-DD date, got %q", v)
}

// parseRange reads the from/to query pair.
func parseRange(c *gin.Context) (time.Time, time.Time, error) {
	from, err := parseTime(c.Query("from"))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("from %w", err)
	}
	to, err := parseTime(c.Query("to"))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("to %w", err)
	}
	return from, to, nil
}

// badRange answers a malformed from/to with 400; it reports whether it did.
func badRange(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	return true
}

func filterFrom(c *gin.Context) (capture.Filter, error) {
	from, to, err := parseRange(c)
	if err != nil {
		return capture.Filter{}, err
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	return capture.Filter{Tags: splitList(c.Query("tags")), UserID: c.Query("user_id"), Model: c.Query("model"),
		Client: c.Query("client"), Session: c.Query("session"), Status: c.Query("status"), From: from,
		To: to, Query: c.Query("q"), Cursor: c.Query("cursor"), Limit: limit}, nil
}

// previewRequestFrom reads the export preview's query parameters: the same
// selection a CreateExport body carries, session_keys included.
func previewRequestFrom(c *gin.Context) (capture.ExportRequest, error) {
	from, to, err := parseRange(c)
	if err != nil {
		return capture.ExportRequest{}, err
	}
	maxTurns, _ := strconv.Atoi(c.Query("max_turns"))
	maxTokens, _ := strconv.Atoi(c.Query("max_tokens"))
	return capture.ExportRequest{From: from, To: to, Tags: splitList(c.Query("tags")),
		UserIDs: splitList(c.Query("user_ids")), SessionKeys: splitKeys(c.Query("session_keys")), Format: c.Query("format"),
		Media: c.Query("media"),
		Filters: capture.ExportFilters{ResolvedOnly: c.Query("resolved_only") == "true", MaxTurns: maxTurns, MaxTokens: maxTokens,
			DropLimitExits: c.Query("drop_limit_exits") == "true", OnePerTask: c.Query("one_per_task") == "true"}}, nil
}

func (h *Handler) requireOrg(c *gin.Context) (uint, bool) {
	org := activeOrg(c)
	if org == 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization"})
		return 0, false
	}
	return org, true
}

// List searches captured records.
func (h *Handler) List(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	f, err := filterFrom(c)
	if badRange(c, err) {
		return
	}
	rows, next, sum, err := h.svc.List(c.Request.Context(), org, f)
	if err != nil {
		fail(c, err)
		return
	}
	h.log(c, "capture.records.list", org, gin.H{"tags": f.Tags, "user_id": f.UserID, "model": f.Model, "q": f.Query, "rows": len(rows)}, http.StatusOK, nil)
	var nextCursor any
	if next != "" {
		nextCursor = next
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "next_cursor": nextCursor, "summary": sum})
}

// Detail returns one record with its stored object rehydrated.
func (h *Handler) Detail(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	id := c.Param("executionId")
	d, err := h.svc.Record(c.Request.Context(), org, id, h.presignTTL())
	serveRawLink(&d, id)
	h.log(c, "capture.record.read", org, gin.H{"execution_id": id}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": d})
}

// Sessions lists trajectories.
func (h *Handler) Sessions(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	f, err := filterFrom(c)
	if badRange(c, err) {
		return
	}
	rows, next, err := h.svc.Sessions(c.Request.Context(), org, f)
	if err != nil {
		fail(c, err)
		return
	}
	var nextCursor any
	if next != "" {
		nextCursor = next
	}
	c.JSON(http.StatusOK, gin.H{"data": rows, "next_cursor": nextCursor})
}

// Session returns one trajectory with its records.
func (h *Handler) Session(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	key := c.Param("sessionKey")
	d, err := h.svc.Session(c.Request.Context(), org, key)
	h.log(c, "capture.session.read", org, gin.H{"session_key": key}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": d})
}

// SetLabels stores post-hoc labels on a session.
func (h *Handler) SetLabels(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	var l capture.Labels
	if err := c.ShouldBindJSON(&l); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
		return
	}
	if l.Labels != nil {
		tags, rejected := normalizeTags(l.Labels)
		if rejected > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "labels: every label must match ^[a-z0-9][a-z0-9._:/@-]{0,63}$ (at most 16)"})
			return
		}
		l.Labels = tags
	}
	by, _, _ := actor(c)
	key := c.Param("sessionKey")
	row, err := h.svc.SetLabels(c.Request.Context(), org, key, l, by)
	h.log(c, "capture.session.label", org, gin.H{"session_key": key, "labels": l}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": row})
}

// CreateExport queues a training-data export.
func (h *Handler) CreateExport(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	var req capture.ExportRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return
	}
	by, _, _ := actor(c)
	e, err := h.svc.CreateExport(c.Request.Context(), org, req, by)
	h.log(c, "capture.export.create", org, gin.H{"request": req, "export_id": e.ID}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"data": e})
}

// Exports lists exports.
func (h *Handler) Exports(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	rows, err := h.svc.Exports(c.Request.Context(), org)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": rows})
}

// Export returns one export with download links.
func (h *Handler) Export(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	id := c.Param("exportId")
	e, err := h.svc.ExportWithLinks(c.Request.Context(), org, id, h.presignTTL())
	serveLinks(&e, adminExportsLink)
	// Download links open the exported content: audited like a record read.
	links := 0
	for _, f := range e.Files {
		if f.URL != "" {
			links++
		}
	}
	h.log(c, "capture.export.read", org, gin.H{"export_id": id, "links": links}, statusOf(err), err)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": e})
}

// PreviewExport counts what an export would select.
func (h *Handler) PreviewExport(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	req, err := previewRequestFrom(c)
	if badRange(c, err) {
		return
	}
	p, err := h.svc.PreviewExport(c.Request.Context(), org, req)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": p})
}

func (h *Handler) presignTTL() time.Duration {
	if h.presign > 0 {
		return h.presign
	}
	return 15 * time.Minute
}

// Facets lists the filter values available in a window.
func (h *Handler) Facets(c *gin.Context) {
	org, ok := h.requireOrg(c)
	if !ok {
		return
	}
	from, to, err := parseRange(c)
	if badRange(c, err) {
		return
	}
	f, err := h.svc.Facets(c.Request.Context(), org, from, to)
	if err != nil {
		fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": f})
}
