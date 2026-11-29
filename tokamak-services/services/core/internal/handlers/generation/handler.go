// Package generation serves the plan §4.6 parity surface:
//
//	GET /v1/generation?id=<execution_id>          one generation
//	GET /v1/generations?client_request_id=<value>  the correlation search
//
// # Two paths rather than one polymorphic one
//
// A0 EX-5 makes `client_request_id` a caller-supplied, NON-UNIQUE correlation
// value, so its search must answer a LIST — including a list of length one, and
// including an empty one. Serving both from a single path would mean `data` is
// an object for one query parameter and an array for another, which no typed
// client can model and which invites exactly the mistake the non-uniqueness rule
// exists to prevent: treating the first hit as "the" generation.
//
// So the singular path takes only the canonical id, and the plural path takes
// only the correlation value. Neither can be asked the other's question.
package generation

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/billinggeneration"
	"tokamak/core/internal/responses"
)

// Handler serves the generation reads.
//
// It once carried a SubjectResolver port that translated the caller's numeric
// organization onto a billing subject. That translation was the org-id fallback
// scopeOf deleted (BS-3/PB-8): the readable subject is the SIGNED claim and
// nothing else. The port survived one release to decorate the transition
// warning with the subject the fallback would have published; that release has
// shipped, and a dependency whose only output is a log field is a dependency
// the wiring has to explain forever. The warning stays; the field is gone.
type Handler struct {
	repo billinggeneration.Repository
}

// NewHandler wires the handler.
func NewHandler(repo billinggeneration.Repository) *Handler {
	return &Handler{repo: repo}
}

// GetGeneration godoc
//
//	@Summary		Look up one generation
//	@Description	Returns the billing and metering record for one generation, keyed on the canonical execution id returned in every inference response (`execution_id`, and the `X-Tokamak-Execution-Id` response header).
//	@Tags			Billing
//	@Produce		json
//	@Param			id	query		string	true	"Execution id (UUID)"
//	@Success		200	{object}	envelope
//	@Failure		400	{object}	responses.ErrorResponse	"id is missing or is not a UUID"
//	@Failure		404	{object}	responses.ErrorResponse	"no such generation for the caller's organization"
//	@Router			/v1/generation [get]
func (h *Handler) GetGeneration(c *gin.Context) {
	raw := strings.TrimSpace(c.Query("id"))
	if raw == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"id is required: pass the execution_id returned in the inference response",
			"6c2f9b84-5d31-4e70-bf16-83a4c9e07d52")
		return
	}
	executionID, err := uuid.Parse(raw)
	if err != nil {
		// A malformed id is a CLIENT error and is answered as one, before any query
		// runs. Answering 404 would be defensible for a well-formed id nobody owns,
		// but "this is not a uuid" is a different fact and telling a caller their
		// syntax is fine when it is not costs them the debugging session.
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"id must be a UUID (the execution_id from the inference response)",
			"0b7d3a15-4e28-49c6-9f03-2d61b8a5e7c4")
		return
	}

	scope, ok := h.scopeOf(c)
	if !ok {
		return
	}

	gen, err := h.repo.Get(c.Request.Context(), scope, executionID)
	if err != nil {
		responses.HandleError(c, err, "failed to read the generation")
		return
	}
	if gen == nil {
		// 404, NOT 403, for a generation that belongs to another organization.
		//
		// The scope is in the query's WHERE clause, so this handler cannot tell "no
		// such generation" from "somebody else's generation" — and that is the point
		// rather than a limitation. A 403 would confirm the existence of a foreign
		// execution id to anybody who could guess one, turning the endpoint into an
		// oracle over other orgs' traffic. It also matches this repository's existing
		// convention ("not found or access denied").
		responses.HandleNewError(c, platformerrors.ErrorTypeNotFound,
			"no such generation", "8e5c1d70-9a46-4b23-85f7-1c0e6b4d92a3")
		return
	}
	c.JSON(http.StatusOK, envelope{Data: toDTO(*gen)})
}

// ListGenerations godoc
//
//	@Summary		Search generations by client request id
//	@Description	Returns every generation the caller's organization correlated under one caller-supplied `client_request_id`, newest first. The value is deliberately NOT unique (A0 EX-5), so the answer is always a list.
//	@Tags			Billing
//	@Produce		json
//	@Param			client_request_id	query		string	true	"The caller-supplied correlation value"
//	@Param			limit				query		int		false	"Page size (default 50, max 200)"
//	@Success		200					{object}	listEnvelope
//	@Failure		400					{object}	responses.ErrorResponse	"client_request_id is missing"
//	@Router			/v1/generations [get]
func (h *Handler) ListGenerations(c *gin.Context) {
	clientRequestID := strings.TrimSpace(c.Query("client_request_id"))
	if clientRequestID == "" {
		responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
			"client_request_id is required",
			"4a90e6c3-1b57-4d82-9e04-7f2c58a3b61d")
		return
	}

	scope, ok := h.scopeOf(c)
	if !ok {
		return
	}

	limit := billinggeneration.DefaultListLimit
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || parsed <= 0 {
			responses.HandleNewError(c, platformerrors.ErrorTypeValidation,
				"limit must be a positive integer",
				"2d4b7f81-6c09-4e35-a7b2-93f051c8d64e")
			return
		}
		// CLAMPED, not refused. A caller asking for more than the page cap has made a
		// reasonable request that this endpoint answers partially; refusing it would
		// turn a page-size preference into an error they cannot act on.
		if parsed > billinggeneration.MaxListLimit {
			parsed = billinggeneration.MaxListLimit
		}
		limit = parsed
	}

	gens, err := h.repo.ListByClientRequestID(c.Request.Context(), scope, clientRequestID, limit)
	if err != nil {
		responses.HandleError(c, err, "failed to search generations")
		return
	}

	// An EMPTY ARRAY, never null, and never a 404. "No generation carried that
	// correlation value" is a definite, successful answer to a search; a 404 would
	// say the search itself does not exist.
	data := make([]generationDTO, 0, len(gens))
	for i := range gens {
		data = append(data, toDTO(gens[i]))
	}
	c.JSON(http.StatusOK, listEnvelope{Data: data, HasMore: len(data) == limit})
}

// scopeOf resolves the caller's identity into both spellings the storage halves
// use, and writes the refusal itself when it cannot.
//
// THE SUBJECT HALF COMES FROM THE SIGNED `tokamak.billing.subject_id` CLAIM, not
// from translating the numeric organization claim, and the two are not
// interchangeable (BS-3/PB-8).
//
// This is the READ side of the same defect the credit gate carried on the spend
// side. Auth emits an EMPTY subject — never an empty organization id — when the
// caller is no longer an admissible payer for their active org (the
// admissibility subquery in `sessionIdentityColumns` requires a live ACTIVE
// membership). A user removed from the org they were last active in keeps
// `users.active_organization_id`, so translating that id here handed them the
// org's per-request CHARGES — the attempt-row half — for every generation it
// ever billed. Reading the claim instead means an unbound caller matches no
// attempt row at all: `Get` falls through to the usage half, whose
// `NOT EXISTS (billing_attempts …)` clause excludes every billed generation, and
// `ListByClientRequestID` answers an empty list because the attempt table is the
// only place `client_request_id` lives.
//
// The NUMERIC id deliberately stays as the tenancy filter for the unbilled half.
// That half is `token_usage`, which is attributed by numeric org throughout the
// service; changing its tenancy model is a different question from who pays, and
// answering it here would make every generation on a billing-DISABLED deployment
// invisible to the customer who produced it.
func (h *Handler) scopeOf(c *gin.Context) (billinggeneration.Scope, bool) {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.Principal.OrgID <= 0 {
		// A principal with no organization owns no generations. It is a 403 rather
		// than a 404 because the caller's own identity is the problem and telling them
		// so is not an oracle over anybody else's data — the same distinction the
		// usage surface already draws.
		responses.HandleNewError(c, platformerrors.ErrorTypeForbidden,
			"no active organization", "7b13f5e2-0c68-4a91-8d47-2e5906c3b8fa")
		return billinggeneration.Scope{}, false
	}

	scope := billinggeneration.Scope{
		OrganizationID:   uint(ar.Principal.OrgID),
		BillingSubjectID: strings.TrimSpace(ar.Principal.BillingSubjectID),
	}
	if scope.BillingSubjectID == "" {
		h.warnPayerClaimAbsent(c, ar.Principal.OrgID)
	}
	return scope, true
}

// warnPayerClaimAbsent is the one-release transition warning for a caller whose
// signed payer claim is absent while a numeric organization is present — exactly
// the case the deleted fallback used to answer with that organization's charges.
//
// It is a WARN rather than a refusal because the answer is now CORRECT: such a
// caller sees no billed generations, which is the same thing they see for any
// other organization's traffic. The log exists so an operator can tell that
// population apart from "this customer has no generations" while the rollout
// finishes.
func (h *Handler) warnPayerClaimAbsent(_ *gin.Context, orgID int64) {
	// The numeric organization is the whole of what this warning can name: core
	// no longer translates it to a billing subject anywhere on the read path, so
	// the subject the deleted fallback would have published is not computed even
	// for the log. An operator sizing the affected population has the org id and
	// the spend-side twin of this event in creditgate.
	log.Warn().
		Str("event", "billing.payer_claim_absent").
		Int64("organization_id", orgID).
		Msg("[generation] this caller carries a numeric organization but no signed " +
			"billing-subject claim, so no billed generation is readable; core no longer derives " +
			"the readable subject from the numeric claim (BS-3/PB-8)")
}
