// Package billingcharge is the resolution outbox of ADR-0002 AT-19: the
// immutable envelope a settlement commits, and the dispatcher that delivers it
// to billing's `/internal/v1/authorizations/{id}/resolve`.
//
// It is a separate package from billingsettle because the two have different
// lifetimes and different failure meanings. Settlement happens once, on the
// request path, inside one transaction. Delivery happens repeatedly, off the
// request path, with a claim, a backoff and a dead-letter queue — and the whole
// point of AT-19b is that delivery re-sends STORED BYTES and derives nothing, so
// the deliverer must not be able to reach the machinery that decided them.
//
// It is a domain package: ports here, Postgres and HTTP in infra (R1).
package billingcharge

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/contract/billingcontract"
)

// ErrAlreadyQueued means an envelope already exists for this attempt.
//
// It is a sentinel because it is an ORDINARY outcome of a race rather than a
// failure: AT-I11 makes one envelope per attempt structural (the execution_id
// primary key), so a second Append is a writer that lost. The settle transaction
// answers it by aborting, which leaves the winner's envelope in place — the only
// answer that keeps "exactly one resolution reaches billing" true.
var ErrAlreadyQueued = errors.New(
	"billingcharge: this attempt already has a resolution envelope; AT-I11 permits exactly one")

// EnvelopeVersion is the `v` field of AT-19's payload.
//
// It is on the wire and it is checked on the way out, not just written on the way
// in: a redrive or a disaster replay may run against a build newer than the one
// that stored the row, and an envelope from a version this build does not
// understand must be refused rather than sent with fields it would silently drop.
const EnvelopeVersion = 1

// supportedEnvelopeVersions is every version this system has EVER written, which is
// a different set from the one it writes NOW.
//
// A delivered envelope is retained for the ADR-0001 AZ-11 replay window so it can be
// re-sent exactly as it was, so reconciliation has to be able to say "this was a
// valid message" about a payload it would no longer produce. The set is what makes
// that distinguishable from a payload carrying a version nobody has ever spoken —
// version 0, i.e. no `v` field at all — which is not history, it is corruption.
//
// It has one member today, and the point of writing it as a set now is that the
// first version bump adds a line here rather than inventing the concept.
var supportedEnvelopeVersions = map[int]bool{1: true}

// SupportedEnvelopeVersion reports whether a stored envelope is one this system has
// ever written.
func SupportedEnvelopeVersion(v int) bool { return supportedEnvelopeVersions[v] }

// Envelope is the AT-19c resolution payload, byte-for-byte as it will be sent.
//
// BOTH RESOLUTIONS CARRY THE SAME FIELD SET. AZ-6b/AT-19c are explicit about it,
// and the reason is that a field present on one and absent on the other is a
// field the protocol notices on a CAPTURE and ignores on a RELEASE. There is no
// justification for that asymmetry: `rated_actual` and `authorized_amount` are
// exactly as meaningful on a release — they are what the loss classification is
// computed from — and `release_reason`/`evidence_kind` are EMPTY on a capture
// rather than absent. One shape is what lets ADR-0001 §6's semantic core be one
// list instead of two that must be kept in sync.
//
// Every amount is a DECIMAL STRING at the canonical 12-digit scale, never a JSON
// number. A JSON number is a float64 in most decoders, and ADR-0001 §6 compares
// operations as STRINGS — so a value rendered at a different scale is a different
// string, and a legitimate redelivery would be classified DIVERGENT and answered
// 409 with an alert (AZ-13): a paged incident manufactured by formatting.
type Envelope struct {
	Version int `json:"v"`

	ChargeEventID   string `json:"charge_event_id"`
	ExecutionID     string `json:"execution_id"`
	ClientRequestID string `json:"client_request_id"`
	Currency        string `json:"currency"`

	Resolution string `json:"resolution"`

	// RatedActualKnown is AT-28l's explicit presence flag. "The provider reported
	// zero cost" and "we never obtained a rated figure" are different facts that
	// both leave rated_actual at zero, and conflating them let a known-zero
	// result be dressed as a positive ESTIMATED loss.
	RatedActualKnown bool   `json:"rated_actual_known"`
	EvidenceKind     string `json:"evidence_kind"`

	RatedActual      string `json:"rated_actual"`
	CustomerCharge   string `json:"customer_charge"`
	AuthorizedAmount string `json:"authorized_amount"`

	LossKind      string `json:"loss_kind"`
	LossAmount    string `json:"loss_amount"`
	LossEstimate  string `json:"loss_estimate"`
	ExposureBound string `json:"exposure_bound"`

	ReleaseReason string `json:"release_reason"`

	PricingVersion          string `json:"pricing_version"`
	SettlementPolicyVersion string `json:"settlement_policy_version"`

	// FenceToken is the token the committing worker held (AT-25). It travels so
	// billing can refuse a lower one, which is what makes fencing cross the
	// process boundary — core-only fencing does not stop two finalizers from both
	// reaching billing.
	FenceToken int64 `json:"fence_token"`

	// OperationEpoch is the operation's immutable creation instant, evaluated by
	// billing's replay-horizon guard (AZ-18) before any payload comparison.
	OperationEpoch time.Time `json:"operation_epoch"`

	// OccurredAt is the SENDER's own timestamp, stored rather than derived at
	// delivery. AT-19a makes the envelope immutable, so re-deriving it at receipt
	// time would mean the stored envelope is not the one that was sent.
	OccurredAt time.Time `json:"occurred_at"`

	// OpID is per-delivery transport identity and is deliberately OUTSIDE the
	// semantic core (AZ-20d): a redelivery is a new op id of the same operation,
	// and comparing it would make every redelivery look divergent.
	//
	// It is stored with the envelope rather than minted per send, and that is the
	// stricter reading of AT-19b's "every delivery of it is byte-identical"
	// (AT-I11a). A fresh op id per attempt would still be protocol-legal, but it
	// would make the envelope not byte-identical, and the property is cheaper to
	// keep than to reason about each time somebody adds a delivery path.
	OpID string `json:"op_id"`
}

// Row is one outbox record: the envelope plus what the dispatcher needs to route
// and retry it without parsing json.
type Row struct {
	ExecutionID      uuid.UUID
	ChargeEventID    uuid.UUID
	BillingSubjectID string
	Resolution       billingcontract.SettlementResolution
	FenceToken       int64
	Envelope         Envelope

	// Dispatch state, read-only to a caller that is not the dispatcher.
	Attempts         int
	NextAttemptAt    time.Time
	LastError        string
	DispatchedAt     *time.Time
	DeadLetteredAt   *time.Time
	DeadLetterReason string
	ClaimedBy        *string
	ClaimUntil       *time.Time
	ClaimGeneration  int64
	CreatedAt        time.Time
}

// Terminal reports whether the dispatcher is done with this row, either way.
func (r Row) Terminal() bool { return r.DispatchedAt != nil || r.DeadLetteredAt != nil }

// Validate rejects a row the dispatcher must not be given.
//
// Each check is a way a malformed row would produce a money message the protocol
// cannot answer, and every one of them is also a table constraint (migration
// the schema) — the constraint is what a repair command cannot route around, this is
// what gives a caller an error it can read.
func (r Row) Validate() error {
	if r.ExecutionID == uuid.Nil {
		return fmt.Errorf("billingcharge: an envelope needs its execution_id (A0 EX-3)")
	}
	if r.ChargeEventID == uuid.Nil {
		// AT-22: only CREDIT_AUTHORIZED attempts produce CAPTURE/RELEASE. A row
		// here with no charge event would be a shadow attempt about to be sent to an
		// authorization endpoint, which AT-I10 forbids for its whole life.
		return fmt.Errorf("billingcharge: an envelope needs its charge_event_id; a SHADOW or " +
			"FREE_STATUS_APPROVED attempt must never reach the authorization endpoints (AT-22)")
	}
	switch r.Resolution {
	case billingcontract.ResolutionCapture, billingcontract.ResolutionRelease:
	default:
		return fmt.Errorf("billingcharge: %q is not a dispatchable resolution; only CAPTURE and "+
			"RELEASE are operations on the authorization surface (AT-22)", r.Resolution)
	}
	if r.FenceToken <= 0 {
		// AZ-22/AT-19: a fence token is required on CAPTURE/RELEASE, and zero is
		// the never-claimed value. Sending it would make billing's fence
		// precedence compare against a token nobody held.
		return fmt.Errorf("billingcharge: an envelope needs a positive fence token (AT-19, AZ-22)")
	}
	if r.Envelope.Version != EnvelopeVersion {
		return fmt.Errorf(
			"billingcharge: envelope %s is at version %d and this build speaks %d; an envelope "+
				"from a version this build does not understand is refused rather than sent with "+
				"fields it would drop", r.ExecutionID, r.Envelope.Version, EnvelopeVersion)
	}
	if r.Envelope.Resolution != string(r.Resolution) {
		return fmt.Errorf(
			"billingcharge: envelope %s carries resolution %q while its row says %q; the two are "+
				"the same fact and a disagreement means one of them was written by something "+
				"that did not know about the other",
			r.ExecutionID, r.Envelope.Resolution, r.Resolution)
	}
	if r.Envelope.ExecutionID != r.ExecutionID.String() {
		return fmt.Errorf(
			"billingcharge: envelope %s is stamped for execution %q; a settlement delivered "+
				"under another attempt's id is a charge attributed to the wrong generation "+
				"(A0 EX-3)", r.ExecutionID, r.Envelope.ExecutionID)
	}
	if r.Envelope.ChargeEventID != r.ChargeEventID.String() {
		return fmt.Errorf(
			"billingcharge: envelope %s is stamped for charge event %q and its row says %q",
			r.ExecutionID, r.Envelope.ChargeEventID, r.ChargeEventID)
	}
	if r.Envelope.FenceToken != r.FenceToken {
		return fmt.Errorf(
			"billingcharge: envelope %s carries fence %d and its row says %d; billing evaluates "+
				"fence precedence from the PAYLOAD, so the row's copy is only an index and the "+
				"two must agree", r.ExecutionID, r.Envelope.FenceToken, r.FenceToken)
	}
	if r.Envelope.OccurredAt.IsZero() || r.Envelope.OperationEpoch.IsZero() {
		return fmt.Errorf(
			"billingcharge: envelope %s is missing occurred_at or operation_epoch; billing "+
				"refuses both (AZ-17, AT-19c)", r.ExecutionID)
	}
	if strings.TrimSpace(r.Envelope.Currency) == "" {
		return fmt.Errorf(
			"billingcharge: envelope %s states no currency; an amount without its currency is "+
				"not a money value", r.ExecutionID)
	}
	return nil
}

// MarshalJSON is not overridden and MUST NOT be: the stored bytes are the
// envelope, and a custom marshaller would give delivery a second chance to
// disagree with what was committed (AT-I11a).

// DecodeEnvelope parses a stored envelope.
//
// It exists so the one place that turns bytes back into a payload is also the one
// place that refuses an unknown version, rather than every reader having to
// remember to check.
func DecodeEnvelope(raw []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return Envelope{}, fmt.Errorf("billingcharge: decode stored envelope: %w", err)
	}
	if e.Version != EnvelopeVersion {
		return Envelope{}, fmt.Errorf(
			"billingcharge: stored envelope is at version %d and this build speaks %d",
			e.Version, EnvelopeVersion)
	}
	return e, nil
}
