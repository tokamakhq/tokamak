package internalapi

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/adminconfig"
)

// --- GET /v1/internal/runtime-config/:service ---

// RuntimeConfig delivers one peer service's admin overrides.
//
// This is the override delivery path a peer binary has no other way to get:
// core owns the admin_config store, the peer owns the process that must apply
// the value, and neither can read the other's environment. The payload carries
// ONLY keys an operator has actually overridden, so an absent key means "keep
// resolving this yourself" and a key that disappears between polls means
// "reverted" — see adminconfig.PeerSnapshot.
//
// Failure is deliberately never a 200 with an empty body: the caller treats
// any non-200 as "keep the snapshot you have", so a transient store failure
// must not read as "every override was cleared".
//
// @Tags internal
func (h *Handler) RuntimeConfig(c *gin.Context) {
	if h.runtimeConfig == nil {
		writeError(c, http.StatusServiceUnavailable, "runtime configuration is not available")
		return
	}
	service := strings.TrimSpace(c.Param("service"))
	if service == "" {
		writeError(c, http.StatusBadRequest, "service required")
		return
	}
	snapshot, err := h.runtimeConfig.PeerSnapshot(c.Request.Context(), service)
	if err != nil {
		if errors.Is(err, adminconfig.ErrNotPeerService) {
			writeError(c, http.StatusNotFound, "service has no admin-editable settings")
			return
		}
		log.Error().Err(err).Str("service", service).
			Msg("internal runtime-config: cannot read the settings store")
		writeError(c, http.StatusServiceUnavailable, "runtime configuration is temporarily unavailable")
		return
	}
	c.JSON(http.StatusOK, snapshot)
}
