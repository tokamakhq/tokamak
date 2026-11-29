// Package platformstatus serves the deployment status: the full feature view
// for platform admins and a redacted component summary for anyone.
package platformstatus

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	domain "tokamak/core/internal/domain/platformstatus"
)

const (
	// adminMaxAge is how stale a cached snapshot the console accepts;
	// ?refresh=true asks for one no older than adminRefreshMaxAge.
	adminMaxAge        = 15 * time.Second
	adminRefreshMaxAge = 2 * time.Second
	// publicMaxAge bounds how often anonymous callers can cause probes.
	publicMaxAge = 30 * time.Second
)

// Source produces status snapshots (infra/platformstatus.Collector).
type Source interface {
	Snapshot(ctx context.Context, maxAge time.Duration) domain.Snapshot
}

// Handler serves both status routes.
type Handler struct {
	source Source
}

// NewHandler builds the handler.
func NewHandler(source Source) *Handler {
	return &Handler{source: source}
}

// Admin godoc
// @Summary      Deployment status (platform)
// @Description  Every feature and integration of this deployment: whether it is enabled, configured and working, with the evidence behind each answer. Secrets are never included.
// @Tags         Platform status
// @Produce      json
// @Param        refresh  query  bool  false  "Collect a fresh snapshot instead of one up to 15 seconds old"
// @Success      200 {object} map[string]any
// @Router       /v1/admin/status [get]
func (h *Handler) Admin(ctx *gin.Context) {
	maxAge := adminMaxAge
	if ctx.Query("refresh") == "true" {
		maxAge = adminRefreshMaxAge
	}
	ctx.Header("Cache-Control", "no-store")
	ctx.JSON(http.StatusOK, h.source.Snapshot(ctx.Request.Context(), maxAge))
}

// Public godoc
// @Summary      Deployment status (public)
// @Description  Component-level status for a status page: overall state, environment and one line per component. Carries no settings, versions or check details. Always 200; read the status field.
// @Tags         Platform status
// @Produce      json
// @Success      200 {object} map[string]any
// @Router       /v1/status [get]
func (h *Handler) Public(ctx *gin.Context) {
	// CORS is the gateway's: it strips upstream CORS headers and answers a
	// status site's origin per CORS_ALLOWED_ORIGINS / GATEWAY_CORS_STRICT.
	ctx.Header("Cache-Control", "public, max-age=30")
	ctx.JSON(http.StatusOK, domain.Public(h.source.Snapshot(ctx.Request.Context(), publicMaxAge)))
}
