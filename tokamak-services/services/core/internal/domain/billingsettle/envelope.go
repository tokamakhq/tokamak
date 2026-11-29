package billingsettle

import (
	"fmt"

	"github.com/google/uuid"

	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
)

// envelopeRowFor renders the AT-19 envelope from the resolution that was just
// committed.
//
// IT IS DERIVED ONCE, HERE, AND NEVER AGAIN. AT-19b makes every successor
// redeliver the stored bytes: a dispatcher, a redrive and a disaster replay all
// send this exact payload. Two guarantees depend on it — current attempt state
// changes after settlement (late evidence arrives, policy versions roll), so a
// re-derived envelope could silently differ from one already delivered; and
// ADR-0001 AZ-22a may evaluate fence precedence BEFORE payload equality only
// because a lower fence arriving at billing proves a fenced-out writer rather
// than an artefact of re-derivation.
//
// Every amount is rendered with Canonical (StringFixed, not String), because
// ADR-0001 §6 compares operations as STRINGS and a trimmed trailing zero is a
// different string from the one billing's numeric(24,12) column produces — which
// would classify a legitimate redelivery as DIVERGENT and answer 409 with an
// alert (AZ-13).
func envelopeRowFor(a *billingattempt.Attempt, res Resolution) (billingcharge.Row, error) {
	if res.ChargeEventID == nil || *res.ChargeEventID == uuid.Nil {
		// AT-22/AT-I10. Reaching here means a shadow attempt is one line away from
		// the authorization surface, which must be impossible rather than caught.
		return billingcharge.Row{}, fmt.Errorf(
			"billingsettle: attempt %s has no charge_event_id, so it has no authorization to "+
				"resolve; only a CREDIT_AUTHORIZED attempt produces a CAPTURE or RELEASE (AT-22)",
			a.ExecutionID)
	}
	if res.FenceToken <= 0 {
		// AZ-22/AT-19: a fence token is required on CAPTURE/RELEASE, and zero is the
		// never-claimed value. The settle transaction raises the token as part of
		// committing, so reaching this means the raise was dropped — and an envelope
		// carrying zero would make billing's fence precedence compare against a
		// token nobody held.
		return billingcharge.Row{}, fmt.Errorf(
			"billingsettle: attempt %s would emit an envelope with fence token %d; AT-19 requires "+
				"a positive token on a CAPTURE or RELEASE so billing can refuse a lower one (AZ-22)",
			a.ExecutionID, res.FenceToken)
	}

	clientReq := ""
	if a.ClientRequestID != nil {
		clientReq = *a.ClientRequestID
	}
	env := billingcharge.Envelope{
		Version:         billingcharge.EnvelopeVersion,
		ChargeEventID:   res.ChargeEventID.String(),
		ExecutionID:     a.ExecutionID.String(),
		ClientRequestID: clientReq,
		Currency:        res.Currency,
		Resolution:      string(res.Kind),

		RatedActualKnown: res.Money.RatedActualKnown,
		EvidenceKind:     string(res.Money.EvidenceKind),

		RatedActual:      Canonical(res.Money.RatedActual),
		CustomerCharge:   Canonical(res.Money.CustomerCharge),
		AuthorizedAmount: Canonical(res.Money.AuthorizedAmount),

		LossKind: string(res.Money.LossKind),
		// ALL THREE LOSS AMOUNTS TRAVEL, and the two that do not apply travel as an
		// explicit zero rather than being omitted. AZ-6b/AT-19c make the field set
		// identical for both resolutions, and billing's own decoder refuses an absent
		// amount outright ("an absent amount is not zero"): a nullable field that is
		// sometimes absent and sometimes zero is two shapes wearing one name, and a
		// consumer cannot tell a malformed message from a well-formed one.
		LossAmount:    Canonical(res.Money.LossAmount),
		LossEstimate:  Canonical(res.Money.LossEstimate),
		ExposureBound: Canonical(res.Money.ExposureBound),

		ReleaseReason: res.ReleaseReason,

		PricingVersion:          res.PricingVersion,
		SettlementPolicyVersion: res.SettlementPolicyVersion,

		FenceToken:     res.FenceToken,
		OperationEpoch: res.OperationEpoch,
		OccurredAt:     res.OccurredAt,
		// The op id is minted ONCE and stored, so every delivery of this envelope is
		// byte-identical (AT-I11a). It is outside the compared semantic core
		// (AZ-20d), so a stable value cannot make a redelivery look divergent — and a
		// per-send value would break byte-identity for no protocol gain.
		OpID: uuid.NewString(),
	}
	row := billingcharge.Row{
		ExecutionID:      a.ExecutionID,
		ChargeEventID:    *res.ChargeEventID,
		BillingSubjectID: a.BillingSubjectID,
		Resolution:       res.Kind,
		FenceToken:       res.FenceToken,
		Envelope:         env,
		NextAttemptAt:    res.OccurredAt,
		CreatedAt:        res.OccurredAt,
	}
	// VALIDATED BEFORE IT IS STORED, not before it is sent. The row is immutable
	// once committed, so a malformed one is a permanent dead-letter — and a
	// dead-lettered resolution is a customer's hold standing until an operator
	// redrives something that will never succeed. Refusing here rolls the
	// settlement back and leaves the attempt resolvable instead.
	if err := row.Validate(); err != nil {
		return billingcharge.Row{}, fmt.Errorf(
			"billingsettle: refusing to store an envelope that could never be delivered: %w", err)
	}
	return row, nil
}
