package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/domain/billing"
)

// activationRequest is POST /internal/v1/ops/wallets/:billingSubjectId/activation.
//
// There is NO actor field. The actor is the authenticated ops principal
// (servicetoken.go via opsActor), so a body cannot claim to be somebody else.
// The other six mutating verbs accept `on_behalf_of` for a human name; this one
// has never had a caller asking for it, so it stays without.
type activationRequest struct {
	State       string     `json:"state"`
	EffectiveAt *time.Time `json:"effective_at"`
	Reason      string     `json:"reason"`
	// Force overrides the two-phase rule: ENFORCED from anything but a
	// past-effective ENFORCING. It is audited as such.
	Force bool `json:"force"`
}

// PostWalletActivation is the runbook's activation verb (P2). ENFORCED is
// refused unless the wallet is ENFORCING with a past effective_at, or `force` is
// set — the two-phase rule, so a customer is announced to before they are
// charged.
func (o *OpsAPI) PostWalletActivation(c *gin.Context) {
	if o.Activation == nil {
		writeError(c, billing.ErrInternal("no activation store is wired into the ops surface", nil))
		return
	}
	var req activationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, billing.ErrInvalidRequest("malformed JSON body"))
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(c, billing.ErrInvalidRequest("reason is required: an activation change is audited"))
		return
	}
	// Through the SHARED helper, so this verb and the six older ones cannot drift
	// about what an actor is. It was the only verb that got this right, and it
	// getting it right in its own private way is how the rule failed to spread.
	actor, ok := opsActor(c)
	if !ok {
		// Unreachable behind ServiceTokenAuth; asserted because the audit row must
		// never record an empty actor.
		writeMissingOpsActor(c)
		return
	}
	subject := c.Param("billingSubjectId")
	w, err := o.Activation.SetActivation(c.Request.Context(), billing.SetActivationCommand{
		SubjectID:   subject,
		State:       billing.ActivationState(strings.ToUpper(strings.TrimSpace(req.State))),
		EffectiveAt: req.EffectiveAt,
		Reason:      req.Reason,
		Actor:       actor,
		Force:       req.Force,
		Now:         o.now(),
	})
	if err != nil {
		writeError(c, err)
		return
	}
	log.Warn().
		Str("billing_subject_id", subject).
		Str("actor", actor).
		Str("state", string(w.ActivationState)).
		Int64("epoch", w.ActivationEpoch).
		Bool("force", req.Force).
		Str("reason", req.Reason).
		Msg("operator changed a wallet's activation state")
	c.JSON(http.StatusOK, gin.H{
		"billing_subject_id": subject,
		"activation_state":   string(w.ActivationState),
		"activation_epoch":   w.ActivationEpoch,
		"effective_at":       w.ActivationEffectiveAt,
		"actor":              actor,
		"as_of":              o.now(),
	})
}
