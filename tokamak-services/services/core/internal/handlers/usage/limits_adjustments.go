package usage

import (
	"errors"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/usagelimits"
)

// Budget window adjustments: an organization's budget
// administrators extend a member's open window by an amount of USD, or reset
// it, and read the log of both. Same permission and containment as the rest
// of /v1/admin/active-org/usage-limits.

type windowAdjustmentRequest struct {
	Note *string `json:"note"`
}

type windowExtendRequest struct {
	AmountUSD decimal.Decimal `json:"amount_usd"`
	Note      *string         `json:"note"`
}

// bindOptionalJSON decodes the body when there is one; an empty body leaves
// out untouched.
func bindOptionalJSON(c *gin.Context, out any) bool {
	if c.Request.Body == nil || c.Request.ContentLength == 0 {
		return true
	}
	if err := c.ShouldBindJSON(out); err != nil && !errors.Is(err, io.EOF) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return false
	}
	return true
}

// actorUserID is the caller who made the adjustment (callerUserID), nil when
// none is known so the log never names user 0.
func actorUserID(c *gin.Context) *uint {
	if id := callerUserID(c); id > 0 {
		return &id
	}
	return nil
}

func writeAdjustmentError(c *gin.Context, err error, fallback string) {
	var validationErr *usagelimits.ValidationError
	switch {
	case errors.As(err, &validationErr):
		c.JSON(http.StatusBadRequest, gin.H{"error": validationErr.Error()})
	case errors.Is(err, usagelimits.ErrAdjustmentNoteLength), errors.Is(err, usagelimits.ErrExtensionTooLarge):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, usagelimits.ErrWindowNotOpen), errors.Is(err, usagelimits.ErrWindowNotExtendable):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	default:
		log.Error().Err(err).Msg("[usage] budget window adjustment failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": fallback})
	}
}

// ExtendOrgUsageLimitWindow adds amount_usd to one open window of a budget in
// the caller's active organization.
func (h *UsageHandler) ExtendOrgUsageLimitWindow(c *gin.Context) {
	orgID, ok := requireActiveOrg(c)
	if !ok {
		return
	}
	window, _, ok := h.scopedWindow(c, h.orgContainment(orgID))
	if !ok {
		return
	}
	var body windowExtendRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "amount_usd is required"})
		return
	}
	extended, err := h.limitService.ExtendWindow(c.Request.Context(), window.ID, body.AmountUSD, body.Note, actorUserID(c))
	if err != nil {
		writeAdjustmentError(c, err, "failed to extend budget window")
		return
	}
	c.JSON(http.StatusOK, extended)
}

// ListOrgBudgetAdjustments is a budget's extend/reset log, newest first.
func (h *UsageHandler) ListOrgBudgetAdjustments(c *gin.Context) {
	policy, ok := h.orgPolicy(c)
	if !ok {
		return
	}
	adjustments, err := h.limitService.ListWindowAdjustments(c.Request.Context(), policy.ID)
	if err != nil {
		log.Error().Err(err).Int64("policy_id", policy.ID).Msg("[usage] could not list budget adjustments")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load budget adjustments"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"adjustments": adjustments})
}
