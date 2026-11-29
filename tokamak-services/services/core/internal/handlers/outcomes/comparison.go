package outcomes

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/responses"
)

// CreateExperiment godoc
// @Summary Predeclare a workload experiment
// @Tags Outcomes
// @Produce json
// @Accept json
// @Param body body outcome.Experiment true "Request"
// @Success 200 {object} outcome.Experiment
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-experiments [post]
func (h *Handler) CreateExperiment(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var e outcome.Experiment
	if err := c.ShouldBindJSON(&e); err != nil {
		c.Status(400)
		return
	}
	out, err := h.svc.CreateExperiment(c.Request.Context(), a, e)
	if err != nil {
		responses.HandleError(c, err, "experiment declaration failed")
		return
	}
	c.JSON(201, out)
}

// Compare godoc
// @Summary Compare workload cohorts
// @Tags Outcomes
// @Produce json
// @Param experimentId path string true "Identifier"
// @Success 200 {object} outcome.Comparison
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-experiments/{experimentId} [get]
func (h *Handler) Compare(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	out, err := h.svc.Compare(c.Request.Context(), a, c.Param("experimentId"))
	if err != nil {
		responses.HandleError(c, err, "comparison failed")
		return
	}
	c.JSON(200, out)
}

// Promote godoc
// @Summary Promote a verified workload policy
// @Tags Outcomes
// @Produce json
// @Param experimentId path string true "Identifier"
// @Success 200 {object} outcome.Comparison
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-experiments/{experimentId}/promote [post]
func (h *Handler) Promote(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	out, err := h.svc.Promote(c.Request.Context(), a, c.Param("experimentId"))
	if err != nil {
		responses.HandleError(c, err, "promotion gates failed")
		return
	}
	c.JSON(200, out)
}
