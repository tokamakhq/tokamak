// Package outcomes serves the outcome reporting surface — the Tokenomics
// "value" link between AI spend and what it produced:
//
//	POST /v1/outcomes   report an outcome (idempotent on external_id)
//	GET  /v1/outcomes   the reporter's own outcomes
//
// The value VIEW (spend per outcome, cost per KLOC, attributed share) is not
// here: it is one more route of the analytics family, mounted at every scope
// level with that level's gate — see handlers/usage handler_value.go.
package outcomes

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/outcome"
	"tokamak/core/internal/responses"
)

// maxReportBytes bounds a report body. 500 execution ids at 36 bytes plus the
// metadata fits in a fraction of this; anything larger is not a report.
const maxReportBytes = 256 << 10

// Handler serves the outcome routes.
type Handler struct {
	svc *outcome.Service
}

// NewHandler wires the handler.
func NewHandler(svc *outcome.Service) *Handler {
	return &Handler{svc: svc}
}

// actorOf is the reporter as the signed principal describes it. Organization,
// team and key are the credential's; the user is the resolved app user when
// the gateway stamped one, else the principal's id.
func actorOf(c *gin.Context) (outcome.Actor, bool) {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return outcome.Actor{}, false
	}
	if ar.Principal.OrgID <= 0 {
		c.JSON(http.StatusForbidden, gin.H{"error": "no active organization: outcomes are reported against the credential's organization"})
		return outcome.Actor{}, false
	}
	actor := outcome.Actor{
		OrganizationID: ar.Principal.OrgID,
		TeamID:         ar.Principal.TeamID,
		APIKeyID:       strings.TrimSpace(ar.Principal.APIKeyID),
	}
	if u, ok := contract.AppUserFromContext(c); ok && u != nil {
		actor.UserID = int64(u.ID) //nolint:gosec // G115: database-issued positive id; the conversion cannot overflow
	} else if ar.Principal.ID > 0 {
		actor.UserID = ar.Principal.ID
	}
	return actor, true
}

// Record godoc
//
//	@Summary		Report an outcome
//	@Description	Records a business outcome — a merged pull request, a closed ticket, a completed task — and attributes the spend that produced it, from the execution ids named or the reporter's usage in a window. Idempotent within the authenticated reporter namespace; amendments require an expected revision and reason. Run linkage supports late usage. Window linkage is exploratory. Reporter identity comes from the credential, never the body.
//	@Tags			Outcomes
//	@Accept			json
//	@Produce		json
//	@Param			body	body		outcome.Report	true	"The outcome"
//	@Success		201		{object}	outcome.Recorded	"Created"
//	@Success		200		{object}	outcome.Recorded	"Updated an existing external_id"
//	@Failure		400		{object}	responses.ErrorResponse
//	@Failure		403		{object}	responses.ErrorResponse	"No active organization"
//	@Router			/v1/outcomes [post]
func (h *Handler) Record(c *gin.Context) {
	actor, ok := actorOf(c)
	if !ok {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxReportBytes)
	var report outcome.Report
	if err := c.ShouldBindJSON(&report); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "report body exceeds 256 KiB"})
			return
		}
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"body must be a JSON outcome report: "+err.Error(), "d5ad3ffb-364e-4082-fb87-b3d25e7a9bac")
		return
	}
	rec, err := h.svc.Record(c.Request.Context(), actor, report)
	if err != nil {
		responses.HandleError(c, err, "failed to record the outcome")
		return
	}
	status := http.StatusOK
	if rec.Created {
		status = http.StatusCreated
	}
	c.JSON(status, rec)
}

// List godoc
//
//	@Summary		List my outcomes
//	@Description	The outcomes this credential reported (the key's, or the user's), newest first. Defaults to the last 30 days.
//	@Tags			Outcomes
//	@Produce		json
//	@Param			start_date	query		string	false	"YYYY-MM-DD or RFC 3339"
//	@Param			end_date	query		string	false	"YYYY-MM-DD or RFC 3339"
//	@Param			kind		query		string	false	"Only this kind"
//	@Param			limit		query		int		false	"1–200, default 50"
//	@Param			offset		query		int		false	"Default 0"
//	@Success		200			{object}	outcome.ListPage
//	@Router			/v1/outcomes [get]
func (h *Handler) List(c *gin.Context) {
	actor, ok := actorOf(c)
	if !ok {
		return
	}
	var q outcome.ListQuery
	var err error
	if q.Start, ok = parseTimeParam(c, "start_date", false); !ok {
		return
	}
	if q.End, ok = parseTimeParam(c, "end_date", true); !ok {
		return
	}
	q.Kind = strings.ToLower(strings.TrimSpace(c.Query("kind")))
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if q.Limit, err = strconv.Atoi(raw); err != nil || q.Limit <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "limit must be a positive integer"})
			return
		}
	}
	if raw := strings.TrimSpace(c.Query("offset")); raw != "" {
		if q.Offset, err = strconv.Atoi(raw); err != nil || q.Offset < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "offset must be a non-negative integer"})
			return
		}
	}
	page, err := h.svc.ListMine(c.Request.Context(), actor, q)
	if err != nil {
		responses.HandleError(c, err, "failed to list outcomes")
		return
	}
	c.JSON(http.StatusOK, page)
}

// parseTimeParam reads a YYYY-MM-DD or RFC 3339 query value; a date-only end
// bound is exclusive of the next day (the whole day is included).
func parseTimeParam(c *gin.Context, name string, endOfDay bool) (time.Time, bool) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return time.Time{}, true
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		if endOfDay {
			t = t.Add(24 * time.Hour)
		}
		return t.UTC(), true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), true
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": name + " must be YYYY-MM-DD or RFC 3339"})
	return time.Time{}, false
}
