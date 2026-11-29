// Package billingops is the operator surface for a settlement whose resolution
// could not be delivered.
//
// It exists because the dead-letter queue is otherwise a one-way door. The
// dispatcher parks an envelope after its retry schedule runs out or after billing
// refuses it permanently, and every parked row is a customer's hold still standing
// on the billing side — money owed, with no mechanism to send it. A DLQ with no
// redrive is not a queue, it is a hole with an alert on it.
//
// THREE THINGS SHAPE THE SURFACE:
//
//  1. IT IS AUDITED, IN THE SAME TRANSACTION as the change (billingsettle.Ops).
//     AT-36 audits the discretionary release "precisely because it is a
//     discretionary loss", and a redrive re-sends a money message while a forced
//     park stops one being sent. A log line written afterwards is not a record: a
//     crash between the change and the log leaves a repaired row with no repairer,
//     which is indistinguishable from a machine having done it.
//
//  2. THE ACTOR COMES FROM THE VERIFIED PRINCIPAL, never from the body. An
//     operator-supplied "actor" field is an audit trail that says whatever the
//     caller typed, and the whole point of the row is that somebody owns the
//     money movement.
//
//  3. IT READS BEFORE IT WRITES. The GET is not decoration: an alert names an
//     execution id, and an operator deciding whether to redrive needs to see why
//     it was parked and how many times it failed. Acting without that is how a
//     malformed envelope gets redriven twelve more times.
package billingops

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"tokamak/contract"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingsettle"
)

// Handler serves the settlement-repair surface.
type Handler struct {
	ops    *billingsettle.Ops
	outbox billingcharge.Repository
	log    zerolog.Logger
}

// NewHandler wires the operator surface. Both dependencies are nil-tolerant: a
// deployment with billing switched off still mounts the routes, and they answer
// 503 rather than panicking — a route that only exists once billing is on is a
// route nobody has called.
func NewHandler(ops *billingsettle.Ops, outbox billingcharge.Repository, log zerolog.Logger) *Handler {
	return &Handler{
		ops: ops, outbox: outbox,
		log: log.With().Str("component", "billing-settlement-ops").Logger(),
	}
}

// envelopeDTO is what an operator sees before deciding.
//
// IT CARRIES NO MONEY FIGURES AND NO ENVELOPE PAYLOAD. The decision this surface
// supports is "should this be sent again", which turns on the dispatch state and
// the reason it stopped — and the payload is immutable, so showing it would invite
// somebody to ask for it to be edited. The amounts live in
// `billing_settlement_resolutions` where the audit trail is.
type envelopeDTO struct {
	ExecutionID      string `json:"execution_id"`
	ChargeEventID    string `json:"charge_event_id"`
	BillingSubjectID string `json:"billing_subject_id"`
	Resolution       string `json:"resolution"`
	FenceToken       int64  `json:"fence_token"`

	Attempts      int    `json:"attempts"`
	NextAttemptAt string `json:"next_attempt_at"`
	LastError     string `json:"last_error"`

	DispatchedAt     string `json:"dispatched_at,omitempty"`
	DeadLetteredAt   string `json:"dead_lettered_at,omitempty"`
	DeadLetterReason string `json:"dead_letter_reason,omitempty"`

	ClaimedBy  string `json:"claimed_by,omitempty"`
	ClaimUntil string `json:"claim_until,omitempty"`
	CreatedAt  string `json:"created_at"`
}

const rfc3339 = "2006-01-02T15:04:05.999999999Z07:00"

func toDTO(row billingcharge.Row) envelopeDTO {
	out := envelopeDTO{
		ExecutionID:      row.ExecutionID.String(),
		ChargeEventID:    row.ChargeEventID.String(),
		BillingSubjectID: row.BillingSubjectID,
		Resolution:       string(row.Resolution),
		FenceToken:       row.FenceToken,
		Attempts:         row.Attempts,
		NextAttemptAt:    row.NextAttemptAt.UTC().Format(rfc3339),
		LastError:        row.LastError,
		DeadLetterReason: row.DeadLetterReason,
		CreatedAt:        row.CreatedAt.UTC().Format(rfc3339),
	}
	if row.DispatchedAt != nil {
		out.DispatchedAt = row.DispatchedAt.UTC().Format(rfc3339)
	}
	if row.DeadLetteredAt != nil {
		out.DeadLetteredAt = row.DeadLetteredAt.UTC().Format(rfc3339)
	}
	if row.ClaimedBy != nil {
		out.ClaimedBy = *row.ClaimedBy
	}
	if row.ClaimUntil != nil {
		out.ClaimUntil = row.ClaimUntil.UTC().Format(rfc3339)
	}
	return out
}

// Get answers with one envelope's dispatch state.
func (h *Handler) Get(c *gin.Context) {
	if h == nil || h.outbox == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "billing settlement is not configured"})
		return
	}
	id, ok := executionID(c)
	if !ok {
		return
	}
	row, err := h.outbox.Get(c.Request.Context(), id)
	if err != nil {
		h.log.Error().Err(err).Str("execution_id", id.String()).
			Msg("could not read a resolution envelope for the operator surface")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not read the resolution envelope"})
		return
	}
	if row == nil {
		// An attempt with no envelope is a SETTLEMENT problem rather than a delivery
		// one, and the reconciler reports it as AT-I11. Saying so is more useful than
		// a bare 404: the operator's next step is different.
		c.JSON(http.StatusNotFound, gin.H{
			"error": "no resolution envelope exists for this execution; if the attempt is " +
				"SETTLED this is an AT-I11 inconsistency for the reconciler rather than a " +
				"delivery failure to redrive",
		})
		return
	}
	c.JSON(http.StatusOK, toDTO(*row))
}

// repairRequest is the operator's decision.
//
// THERE IS NO `actor` FIELD, deliberately: it is taken from the verified principal.
// An audit row that records what the caller typed records nothing.
type repairRequest struct {
	Action string `json:"action"`
	Reason string `json:"reason"`
}

// Repair applies one audited operator action.
func (h *Handler) Repair(c *gin.Context) {
	if h == nil || h.ops == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "billing settlement is not configured"})
		return
	}
	id, ok := executionID(c)
	if !ok {
		return
	}
	var body repairRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	actor := actorOf(c)
	if actor == "" {
		// No verified principal means no owner for the money movement. It is a 401
		// rather than a fallback to "unknown": an unattributed repair is the thing the
		// audit row exists to prevent.
		c.JSON(http.StatusUnauthorized, gin.H{
			"error": "a settlement repair must be attributable to a verified principal",
		})
		return
	}

	err := h.ops.Repair(c.Request.Context(), billingsettle.RepairCommand{
		ExecutionID: id,
		Action:      billingsettle.RepairAction(strings.TrimSpace(body.Action)),
		Actor:       actor,
		Reason:      strings.TrimSpace(body.Reason),
	})
	if err != nil {
		h.answerRepairFailure(c, id, actor, body.Action, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"execution_id": id.String(),
		"action":       body.Action,
		"actor":        actor,
	})
}

// answerRepairFailure maps a repair failure onto the status that tells the operator
// what to do next.
//
// COLLAPSING THESE INTO ONE STATUS IS AN OPERATIONAL COST, not an aesthetic one. An
// earlier version answered every failure 409 with the raw error text, which meant a
// database outage looked like a terminal operator mistake — telling them to stop
// trying while a money message stayed parked — and it put internal error text in
// front of a caller. The three classes are the ones billingsettle.Ops distinguishes:
//
//	ErrRepairInvalid   400  the COMMAND is wrong; retrying it unchanged is pointless
//	ErrRepairNotFound  404  there is nothing to repair, and the reconciler owns why
//	ErrRepairConflict  409  the STATE does not permit it; look again rather than retry
//	anything else      503  something underneath failed; RETRY, and page
//
// The 503's body is deliberately OPAQUE. An unexpected repository error can carry a
// query, a constraint name or a hostname, and the operator's next action is the same
// either way — retry — so the detail goes to the log where it is useful.
func (h *Handler) answerRepairFailure(c *gin.Context, id uuid.UUID, actor, action string, err error) {
	switch {
	case errors.Is(err, billingsettle.ErrRepairInvalid):
		h.log.Warn().Err(err).Str("execution_id", id.String()).Str("actor", actor).
			Str("action", action).Msg("a settlement repair command was not valid")
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	case errors.Is(err, billingsettle.ErrRepairNotFound):
		h.log.Warn().Err(err).Str("execution_id", id.String()).Str("actor", actor).
			Msg("a settlement repair named an execution with no envelope")
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, billingsettle.ErrRepairConflict):
		h.log.Warn().Err(err).Str("execution_id", id.String()).Str("actor", actor).
			Str("action", action).Msg("a settlement repair was refused by the envelope's state")
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	default:
		// A storage or transaction failure. It is a 503 because the operator SHOULD
		// retry, and it is logged at error level because a money message is still
		// parked and nobody has been able to move it.
		h.log.Error().Err(err).Str("execution_id", id.String()).Str("actor", actor).
			Str("action", action).
			Msg("a settlement repair failed for an infrastructure reason; the resolution is " +
				"still undelivered")
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "the settlement repair could not be applied; retry",
		})
	}
}

// executionID parses and validates the path parameter, answering the client on
// failure.
func executionID(c *gin.Context) (uuid.UUID, bool) {
	raw := strings.TrimSpace(c.Param("execution_id"))
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "execution_id must be a uuid"})
		return uuid.Nil, false
	}
	return id, true
}

// actorOf names the operator from the VERIFIED principal.
//
// It prefers the email because that is what an audit reader recognises, and falls
// back to the principal's own identifier. It never reads a header or a body field:
// those are caller-supplied, and an audit trail of caller-supplied names is an
// audit trail of nothing.
func actorOf(c *gin.Context) string {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok {
		return ""
	}
	if email := strings.TrimSpace(ar.Principal.Email); email != "" {
		return email
	}
	if ar.Principal.ID != 0 {
		return string(ar.Principal.Type) + ":" + strconv.FormatInt(ar.Principal.ID, 10)
	}
	return ""
}
