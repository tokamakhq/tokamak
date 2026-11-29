package billing

import (
	"context"
	"fmt"
	"net/url"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingcharge"
)

// ── The resolution dispatcher's transport (ADR-0001 §2 Capture/Release) ──────
//
// It is a method on AuthorizationClient rather than a client of its own, and the
// reason is the protocol rather than convenience: Capture and Release are two more
// operations on the SAME resource, keyed on the same charge_event_id, answered
// with the same envelope shape and the same §9 code vocabulary. A second client
// would be a second place that decodes the two response spellings the billing
// service actually sends (`reserved` for `authorized_amount`, the nested `error`
// object), and the branch that missed one would degrade every differentiated
// refusal into an opaque 503 — the AZ-31 accuracy failure arriving through the
// decoder, for a second time.
//
// THERE ARE NO TRANSPORT RETRIES HERE EITHER, for the reason Authorize states: a
// retry cannot shrink the window that matters. What is different is who retries:
// the dispatcher does, from a durable row with a durable backoff, which is
// strictly better than an in-process loop because it survives a restart.

// resolvePathFor renders the resolve endpoint for one charge event.
//
// The id is path-escaped even though it is a UUID this process minted, for the
// reason C1's status client gives about the billing subject: it arrives here from
// a database column, and a client that trusts a format it does not enforce is one
// schema change away from building a request URL out of arbitrary bytes.
func resolvePathFor(chargeEventID string) string {
	return fmt.Sprintf("%s/%s/resolve", authorizationsPath, url.PathEscape(chargeEventID))
}

// resolveBody is the AT-19c envelope on the wire.
//
// It is a struct of its own rather than the domain's Envelope, so that the
// transport owns the field NAMES the billing service reads. They happen to match
// today; a rename on either side should be a compile error here rather than a
// field the peer silently ignores.
type resolveBody struct {
	// Version is AT-19c's `v`, and its ABSENCE was a defect rather than an omission:
	// the envelope declares a version as part of the payload, so a peer enforcing the
	// versioned contract answers a versionless body with `noncanonical_payload` —
	// which the dispatcher classifies as PERMANENT, so every capture and release
	// would go straight to the dead-letter queue and every customer hold would stand.
	//
	// It is populated from the STORED envelope like everything else here, so a
	// redelivery renders the same bytes (AT-19b).
	Version int `json:"v"`

	Resolution      string `json:"resolution"`
	ExecutionID     string `json:"execution_id"`
	ClientRequestID string `json:"client_request_id"`
	Currency        string `json:"currency"`

	RatedActualKnown bool   `json:"rated_actual_known"`
	RatedActual      string `json:"rated_actual"`
	CustomerCharge   string `json:"customer_charge"`
	AuthorizedAmount string `json:"authorized_amount"`

	LossKind      string `json:"loss_kind"`
	LossAmount    string `json:"loss_amount"`
	LossEstimate  string `json:"loss_estimate"`
	ExposureBound string `json:"exposure_bound"`

	ReleaseReason string `json:"release_reason"`
	EvidenceKind  string `json:"evidence_kind"`

	PricingVersion          string `json:"pricing_version"`
	SettlementPolicyVersion string `json:"settlement_policy_version"`

	FenceToken     int64  `json:"fence_token"`
	OperationEpoch string `json:"operation_epoch"`
	OccurredAt     string `json:"occurred_at"`
	OpID           string `json:"op_id"`
}

// ResolutionRefusal is a peer answer the dispatcher must not keep retrying.
//
// It implements billingcharge.PermanentRefusal, and the set of codes it is built
// for is deliberately narrow: a refusal is permanent only when it is a statement
// about the STORED ENVELOPE, which AT-19a makes immutable — so every retry
// produces the identical answer, forever, while consuming the backoff schedule and
// hiding behind a lag metric that only counts age.
//
// Everything else keeps retrying, including every 5xx and every transport
// failure. That asymmetry is the whole point: the cost of retrying a permanent
// refusal is an invisible backlog, and the cost of NOT retrying a transient one is
// a customer's hold standing forever.
type ResolutionRefusal struct {
	Code   string
	Status int
	Detail string
	// permanent is decided once, at construction, from the code — so the predicate
	// and the classification cannot drift.
	permanent bool
}

func (e *ResolutionRefusal) Error() string {
	return fmt.Sprintf("billing refused the resolution: %d code=%q: %s", e.Status, e.Code, e.Detail)
}

// Permanent implements billingcharge.PermanentRefusal.
func (e *ResolutionRefusal) Permanent() bool { return e.permanent }

var _ billingcharge.PermanentRefusal = (*ResolutionRefusal)(nil)

// permanentResolutionCodes are the ADR-0001 §11 answers that can only ever
// repeat.
//
// Each one is a statement about the envelope or about a state that is terminal on
// the billing side, and neither changes when the same bytes arrive again:
//
//   - noncanonical_payload      the payload is not a valid intent at all (AZ-20f)
//   - authorization_semantics_conflict, capture_conflict, release_conflict:
//     a DIVERGENT retry under a used key (AZ-13). The
//     stored operation is not going to change.
//   - already_captured / already_released / cancel_over_capture /
//     authorization_cancelled / already_terminal
//     billing is terminal in a way this envelope cannot
//     meet (AT-33a). Re-sending is the §11 row-14
//     platform-loss page, not a recovery.
//   - unknown_authorization     there is no row to resolve. A delayed Authorize
//     could in principle create one, but AZ-6 has core
//     mint the key BEFORE authorizing, so by settlement
//     time an absent row means the Authorize was never
//     accepted — and a capture against nothing is the
//     §11 page rather than a retry.
//   - outside_replay_horizon    AZ-18. The epoch is in the immutable envelope, so
//     time only makes this worse.
//
// FENCED_OUT IS NOT ON THE LIST, deliberately. AT-19a makes a fenced-out writer
// unable to produce an envelope at all, so a fenced_out answer means that
// guarantee was violated somewhere — it is a reconciliation alarm, and parking it
// in the DLQ (where a human looks) is what happens anyway once the retries run
// out. Treating it as permanent immediately would lose the retries that would
// prove it is not transient.
var permanentResolutionCodes = map[string]bool{
	billingcontract.CodeNoncanonicalPayload:    true,
	billingcontract.CodeSemanticsConflict:      true,
	billingcontract.CodeCaptureConflict:        true,
	billingcontract.CodeReleaseConflict:        true,
	billingcontract.CodeAlreadyCaptured:        true,
	billingcontract.CodeAlreadyReleased:        true,
	billingcontract.CodeCancelOverCapture:      true,
	billingcontract.CodeAuthorizationCancelled: true,
	billingcontract.CodeAlreadyTerminal:        true,
	billingcontract.CodeUnknownAuthorization:   true,
	billingcontract.CodeOutsideReplayHorizon:   true,
}

// DeliveryEnabled reports whether a billing peer is configured, which is the charge
// dispatcher's gate (billingcharge.DeliveryGate).
//
// It is deliberately NOT the activation ceiling. A resolution releases or captures a
// hold billing is ALREADY holding, so gating it on the current mode would let an
// operator rolling back to DISABLED during an incident strand every outstanding
// authorization for the duration of the rollback. What makes delivery genuinely
// impossible is having nowhere to send it.
func (c *AuthorizationClient) DeliveryEnabled() bool { return c.Configured() }

var _ billingcharge.DeliveryGate = (*AuthorizationClient)(nil)

// Resolve delivers one stored envelope (ADR-0001 Capture/Release, AT-19b).
//
// IT DERIVES NOTHING. Every field on the wire comes from the envelope the settle
// transaction committed, including the op id and both timestamps — AT-19b makes
// every delivery byte-identical, and a value minted here would break that for no
// protocol gain. The only thing this method chooses is the URL.
func (c *AuthorizationClient) Resolve(ctx context.Context, e billingcharge.Envelope) error {
	if !c.Configured() {
		return fmt.Errorf("%w: billing client is not configured", errBillingUnavailableForResolve)
	}
	if e.Version != billingcharge.EnvelopeVersion {
		// A stored envelope from a version this build does not speak. Sending it would
		// put a payload on the wire whose field set this code does not know, and the
		// peer's answer would name the wrong fault. The dispatcher already refuses such
		// a row before it gets here (Row.Validate); this is the same check at the
		// transport, because the transport is the last thing that could send it.
		return &ResolutionRefusal{
			Code:      billingcontract.CodeNoncanonicalPayload,
			Status:    0,
			Detail:    fmt.Sprintf("stored envelope is at version %d, this build speaks %d", e.Version, billingcharge.EnvelopeVersion),
			permanent: true,
		}
	}
	body := resolveBody{
		Version:         e.Version,
		Resolution:      e.Resolution,
		ExecutionID:     e.ExecutionID,
		ClientRequestID: e.ClientRequestID,
		Currency:        e.Currency,

		RatedActualKnown: e.RatedActualKnown,
		RatedActual:      e.RatedActual,
		CustomerCharge:   e.CustomerCharge,
		AuthorizedAmount: e.AuthorizedAmount,

		LossKind:      e.LossKind,
		LossAmount:    e.LossAmount,
		LossEstimate:  e.LossEstimate,
		ExposureBound: e.ExposureBound,

		ReleaseReason: e.ReleaseReason,
		EvidenceKind:  e.EvidenceKind,

		PricingVersion:          e.PricingVersion,
		SettlementPolicyVersion: e.SettlementPolicyVersion,

		FenceToken: e.FenceToken,
		// RFC3339Nano, matching every other operation this client sends. The
		// instants come from the stored envelope, so a redelivery renders the same
		// bytes.
		OperationEpoch: e.OperationEpoch.UTC().Format(rfc3339Nano),
		OccurredAt:     e.OccurredAt.UTC().Format(rfc3339Nano),
		OpID:           e.OpID,
	}

	status, resp, err := c.post(ctx, resolvePathFor(e.ChargeEventID), body)
	if err != nil {
		// A transport failure. Unknown whether anything landed, which is exactly why
		// the dispatcher retries the same bytes: billing answers a redelivery with the
		// stored result (AZ-12), so a duplicate is a no-op and a lost one is a hold
		// that never resolves.
		return err
	}

	op := billingcontract.OpCapture
	if e.Resolution == string(billingcontract.ResolutionRelease) {
		op = billingcontract.OpRelease
	}
	if resolutionAcknowledged(op, status, resp.Code) {
		// DELIVERED. Only the protocol's own (status, code) pairs count — a 2xx
		// carrying some other code is not an acknowledgement, and treating it as one
		// would mark a resolution delivered that billing did not apply.
		return nil
	}
	if status >= 200 && status < 300 {
		// A 2xx whose code the protocol does not pair with this operation. It means
		// the peer is not speaking the protocol, and the 503-equivalent alone would
		// be indistinguishable from an outage — so it is alerted on as well as
		// refused.
		c.alertProtocolMismatch(op, status, resp.Code,
			"a 2xx that is not one of the protocol's acknowledgements for this resolution")
	}
	return &ResolutionRefusal{
		Code:      resp.Code,
		Status:    status,
		Detail:    resp.detail(),
		permanent: permanentResolutionCodes[resp.Code],
	}
}

// resolutionAcknowledged reports whether (status, code) means the resolution was
// APPLIED.
//
// It is derived from the contract's own outcome table rather than listed here, for
// the reason the acknowledgement sets in authorization_client.go give: a second
// opinion about which answers mean "done" is a second opinion about which charges
// happened. The predicate is `HTTP < 400 AND the resulting state is the matching
// terminal` — matching, never crossing (AT-33a): a CAPTURE meets CAPTURED and a
// RELEASE meets RELEASED, and a capture answered with RELEASED is the §11 row-14
// platform-loss page rather than a delivery.
func resolutionAcknowledged(op billingcontract.AuthorizationOp, status int, code string) bool {
	want := billingcontract.AuthorizationCaptured
	if op == billingcontract.OpRelease {
		want = billingcontract.AuthorizationReleased
	}
	for _, from := range billingcontract.AllAuthorizationStates() {
		for _, rel := range []billingcontract.PayloadRelation{
			billingcontract.PayloadNA, billingcontract.PayloadEqual,
		} {
			out, ok := billingcontract.TransitionAuthorization(from, op, rel)
			if !ok || out.HTTPStatus != status || out.Code != code {
				continue
			}
			if out.HTTPStatus < 400 && out.Next == want {
				return true
			}
		}
	}
	return false
}

// rfc3339Nano is the timestamp format every operation on this client sends.
const rfc3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

// errBillingUnavailableForResolve is the unconfigured-client answer.
//
// It is a plain error rather than billingadmission.ErrBillingUnavailable because
// the DISPATCHER's response to it is different from the coordinator's: there is no
// customer waiting, no refusal to render and nothing to compensate. The row stays
// in the outbox and the backlog metric rises, which is the correct signal for "a
// deployment is holding settlements it cannot deliver".
var errBillingUnavailableForResolve = fmt.Errorf(
	"billing: no billing peer is configured, so committed resolutions cannot be delivered")

// There is deliberately NO status-based retryability rule here. The dispatcher
// decides retryability from PermanentRefusal, and a second rule keyed on the HTTP
// status would be a second answer to the same question — with the two disagreeing
// exactly where it costs money: a 409 that is permanent and a 409 that is not.
