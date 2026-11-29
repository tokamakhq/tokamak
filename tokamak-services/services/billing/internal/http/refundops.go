package httpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/app/deposits"
	"tokamak/billing/internal/domain/billing"
)

// The audited admin refund verb (plan §5 row B4b).
//
// This file is the one place the ops surface learns about the refund saga, on the
// same seam ops.go draws for the reconciler: the HANDLER knows how to read a
// request and render an outcome, the interface knows nothing about Stripe, and
// the service behind it is the single driver every refund path shares.

// DepositRefunder is the refund saga's operator entry point.
//
// It is the app service's own request/outcome pair rather than a narrowed local
// mirror because — unlike the reconciler, whose inputs are two strings — the
// refund request's fields ARE the audit record (actor, reason, the amount the
// admin typed), and re-declaring them here would be a second place for a field to
// go missing between the wire and the audit row.
type DepositRefunder interface {
	RefundDeposit(ctx context.Context, req deposits.RefundDepositRequest) (deposits.RefundOutcome, error)
}

// opsRefundRequest is the verb's body.
type opsRefundRequest struct {
	// OnBehalfOf is the human the operator is acting for — a support ticket's
	// requester, the customer who asked. DESCRIPTIVE only: the audited actor is
	// the verified ops principal (opsActor), because `refund_orders.actor` is the
	// column an investigation into "who sent this money back" starts from and a
	// caller-supplied value records a claim rather than a fact.
	//
	// `Actor` is the same field under its old name, accepted so the existing ops
	// scripts keep working and folded into OnBehalfOf. It is logged, echoed and
	// stored as `refund_orders.on_behalf_of`, and no longer reaches the actor
	// column.
	OnBehalfOf string `json:"on_behalf_of"`
	Actor      string `json:"actor"`
	Reason     string `json:"reason"`
	// RequestedAmount is the decimal string the admin typed, or empty for "the
	// whole refundable principal". A partial amount is REFUSED BY NAME (refunds
	// are full-only at launch); the field exists so that refusal can quote the
	// figure the admin asked for rather than silently widening it.
	RequestedAmount string `json:"requested_amount"`
}

// PostDepositRefund is POST /internal/v1/ops/deposits/:depositId/refund.
//
// It answers synchronously when the provider does — the ordinary card case — and
// otherwise leaves a durable order the resume sweep finishes, saying so in the
// response rather than pretending to be synchronous. A deployment whose store
// predates the B4b schema answers a retryable 503 (refundPortMissing inside the
// service), which is a deploy-ordering statement and not a refusal of the refund.
func (o *OpsAPI) PostDepositRefund(c *gin.Context) {
	if o.Refunder == nil {
		writeError(c, billing.ErrInternal("no refunder is wired into the ops surface", nil))
		return
	}
	var req opsRefundRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	// THE SHARED RULE, not a second copy of it. This verb binds its own body type
	// (it adds `requested_amount`), so it cannot use `bindOpsAction` — but the
	// reason-and-actor requirement is the same one every mutating ops verb is
	// held to, and it lives in one function so the two cannot drift.
	actor, ok := o.requireReasonAndActor(c, req.Reason,
		"a refund is a discretionary movement of a customer's money and an "+
			"unjustified one is indistinguishable from a bug")
	if !ok {
		return
	}
	// The same fold the other verbs use (opsActionRequest.onBehalfOf), not a
	// second copy of it.
	onBehalfOf := opsActionRequest{OnBehalfOf: req.OnBehalfOf, Actor: req.Actor}.onBehalfOf()
	if !requireOnBehalfOfFits(c, onBehalfOf) {
		return
	}
	depositID := c.Param("depositId")
	out, err := o.Refunder.RefundDeposit(c.Request.Context(), deposits.RefundDepositRequest{
		DepositID:       depositID,
		Actor:           actor,
		OnBehalfOf:      onBehalfOf,
		Reason:          req.Reason,
		RequestedAmount: strings.TrimSpace(req.RequestedAmount),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("deposit_id", depositID).
		Str("refund_order_id", out.Order.RefundOrderID).
		Str("actor", actor).
		Str("on_behalf_of", onBehalfOf).
		Str("reason", req.Reason).
		Bool("created", out.Created).
		Bool("settled_by_this_call", out.Settled).
		Str("state", string(out.Order.State)).
		Msg("operator refund verb ran")
	c.JSON(http.StatusOK, gin.H{
		"refund_order": refundOrderToDTO(out.Order, o.now()),
		"created":      out.Created,
		// TWO fields, because the operator and the caller are asking different
		// questions and one boolean used to answer both wrongly.
		//
		// `settled` is DERIVED FROM STATE: is this refund done? A retry of a verb whose
		// first call settled the order reported `settled: false` — true of that HTTP
		// request and the opposite of what the human pressing the button wanted to
		// know, since the money had in fact gone back.
		//
		// `settled_by_this_call` is the exactly-once fact: whether THIS request wrote
		// the `refund_debit`. It is what a script driving the verb needs in order to
		// tell a fresh settlement from a replay.
		"settled":              out.Order.State == billing.RefundOrderSucceeded,
		"settled_by_this_call": out.Settled,
		// Echoed so a script can see WHICH actor was recorded, rather than assuming
		// the one it sent was. It is not the one it sent.
		"actor":        actor,
		"on_behalf_of": onBehalfOf,
	})
}

// opsRefundOrderResponse is the refund order as the ops surface renders it.
type opsRefundOrderResponse struct {
	RefundOrderID string `json:"refund_order_id"`
	// Provider is the adapter the refund is (or will be) issued at (MP-4).
	Provider  string `json:"provider,omitempty"`
	DepositID string `json:"deposit_id"`
	SubjectID string `json:"billing_subject_id"`
	State     string `json:"state"`
	Amount    string `json:"amount"`
	Currency  string `json:"currency"`
	// ProviderRefundID is empty until the provider names its object; after that it
	// is the id B4a's external path treats as claimed.
	ProviderRefundID     string `json:"provider_refund_id,omitempty"`
	ProviderRefundStatus string `json:"provider_refund_status,omitempty"`
	FailureReason        string `json:"failure_reason,omitempty"`
	Actor                string `json:"actor"`
	// OnBehalfOf is the human the operator acted for, if the request named one.
	OnBehalfOf string `json:"on_behalf_of,omitempty"`
	Reason     string `json:"reason"`
	AgeSeconds int64  `json:"age_seconds"`
}

func refundOrderToDTO(o billing.RefundOrder, now time.Time) opsRefundOrderResponse {
	age := int64(0)
	if !o.CreatedAt.IsZero() && now.After(o.CreatedAt) {
		age = int64(now.Sub(o.CreatedAt) / time.Second)
	}
	return opsRefundOrderResponse{
		RefundOrderID:        o.RefundOrderID,
		Provider:             string(o.Provider),
		DepositID:            o.DepositID,
		SubjectID:            o.SubjectID,
		State:                string(o.State),
		Amount:               o.Amount.String(),
		Currency:             o.Currency,
		ProviderRefundID:     o.ProviderRefundID,
		ProviderRefundStatus: o.ProviderRefundStatus,
		FailureReason:        o.FailureReason,
		Actor:                o.Actor,
		OnBehalfOf:           o.OnBehalfOf,
		Reason:               o.Reason,
		AgeSeconds:           age,
	}
}

// GetRefundOrders is GET /internal/v1/ops/refund-orders — the queue view.
//
// `in_flight=true` (the default) answers the question an operator actually asks:
// which refunds still owe an outcome, oldest first, with how much customer credit
// they are holding out of `available`.
func (o *OpsAPI) GetRefundOrders(c *gin.Context) {
	if o.RefundReader == nil {
		writeError(c, billing.ErrInternal("no refund reader is wired into the ops surface", nil))
		return
	}
	inFlight := true
	if v := strings.TrimSpace(c.Query("in_flight")); v != "" {
		inFlight = v != "false"
	}
	orders, err := o.RefundReader.ListRefundOrders(c.Request.Context(), billing.RefundOrderQuery{
		InFlightOnly: inFlight,
		SubjectID:    strings.TrimSpace(c.Query("billing_subject_id")),
		DepositID:    strings.TrimSpace(c.Query("deposit_id")),
		Now:          o.now(),
		Limit:        200,
	})
	if err != nil {
		writeError(c, err)
		return
	}
	now := o.now()
	out := make([]opsRefundOrderResponse, 0, len(orders))
	for _, ord := range orders {
		out = append(out, refundOrderToDTO(ord, now))
	}
	c.JSON(http.StatusOK, gin.H{"refund_orders": out, "count": len(out)})
}

// RefundOrderReader is the queue view's read port — the two RefundStore reads the
// listing needs, so this file never sees the write half.
type RefundOrderReader interface {
	ListRefundOrders(ctx context.Context, q billing.RefundOrderQuery) ([]billing.RefundOrder, error)
}
