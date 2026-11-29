package outcomes

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"strconv"
	"time"
	"tokamak/contract"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/domain/routingcost"
	"tokamak/core/internal/responses"
)

// BeginRun godoc
// @Summary Declare a workload run
// @Tags Outcomes
// @Produce json
// @Accept json
// @Param body body outcome.RunInput true "Request"
// @Success 200 {object} outcome.Run
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-runs [post]
func (h *Handler) BeginRun(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var in outcome.RunInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, gin.H{"error": "invalid run body"})
		return
	}
	run, err := h.svc.BeginRun(c.Request.Context(), a, in)
	if err != nil {
		responses.HandleError(c, err, "workload run request failed")
		return
	}
	c.JSON(201, run)
}

// ReadRun godoc
// @Summary Read own workload run
// @Tags Outcomes
// @Produce json
// @Param runId path string true "Identifier"
// @Success 200 {object} outcome.RunReport
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-runs/{runId} [get]
func (h *Handler) ReadRun(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	run, err := h.svc.ReadRun(c.Request.Context(), a, c.Param("runId"))
	if err != nil {
		responses.HandleError(c, err, "workload run request failed")
		return
	}
	c.JSON(200, run)
}

// EndRun godoc
// @Summary End a workload run
// @Tags Outcomes
// @Produce json
// @Param runId path string true "Identifier"
// @Success 200 {object} outcome.RunReport
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/workload-runs/{runId}/end [post]
func (h *Handler) EndRun(c *gin.Context) {
	a, ok := actorOf(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var in struct {
		State string `json:"state"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(400, gin.H{"error": "invalid end-run body"})
		return
	}
	run, err := h.svc.EndRun(c.Request.Context(), a, c.Param("runId"), in.State)
	if err != nil {
		responses.HandleError(c, err, "workload run request failed")
		return
	}
	c.JSON(200, run)
}

// ValidateRun validates correlation before any upstream work or money admission.
// The header cannot nominate another organization or reporter's run.
func (r *Route) ValidateRun() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Tokamak-Run-Id")
		if id == "" {
			c.Next()
			return
		}
		a, ok := actorOf(c)
		if !ok {
			c.Abort()
			return
		}
		run, err := r.handler.svc.RunForAdmission(c.Request.Context(), a, id)
		if err != nil {
			responses.HandleError(c, err, "workload run request failed")
			c.Abort()
			return
		}
		if run.State != "running" || time.Since(run.StartedAt) > 31*24*time.Hour {
			c.AbortWithStatusJSON(409, gin.H{"error": "run is closed or expired"})
			return
		}
		models, err := r.handler.svc.ApprovedModels(c.Request.Context(), a, run.Workload)
		if err != nil {
			responses.HandleError(c, err, "workload policy lookup failed")
			c.Abort()
			return
		}
		c.Request = c.Request.WithContext(routingcost.WithApprovedModels(c.Request.Context(), models))
		c.Set("validated_workload_run_id", id)
		c.Next()
	}
}

// Verify godoc
// @Summary Verify outcome acceptance
// @Tags Outcomes
// @Produce json
// @Accept json
// @Param body body outcome.Verification true "Request"
// @Param outcomeId path string true "Identifier"
// @Success 200 {object} outcome.Outcome
// @Failure 400 {object} responses.ErrorResponse
// @Failure 403 {object} responses.ErrorResponse
// @Router /v1/outcomes/{outcomeId}/verify [post]
func (h *Handler) Verify(c *gin.Context) {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || (ar.Principal.APIKeyID != "" && ar.Principal.KeyClass != contract.KeyClassManagement) {
		c.AbortWithStatusJSON(403, gin.H{"error": "verification requires a session or management credential"})
		return
	}

	a, ok := actorOf(c)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("outcomeId"), 10, 64)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid outcome ID"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	var v outcome.Verification
	if err := c.ShouldBindJSON(&v); err != nil {
		c.JSON(400, gin.H{"error": "invalid verification"})
		return
	}
	o, err := h.svc.Verify(c.Request.Context(), a, id, v)
	if err != nil {
		responses.HandleError(c, err, "outcome verification failed")
		return
	}
	c.JSON(200, o)
}
