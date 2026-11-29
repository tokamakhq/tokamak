package billingattempt

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
)

// ProviderAttempt is one child provider interaction (AT-13).
//
// A fallback APPENDS a child; it does not create a new attempt and does not mint
// a new execution_id. Two reasons, and both are load-bearing: execution_id is
// 1:1 with a customer-visible generation (A0 EX-1), and one credit authorization
// covers the route-plan MAXIMUM across every child rather than one authorization
// per provider.
//
// AT-15: a settlement MUST NOT be derived from a child alone. The attempt-level
// resolution is the single financial statement; children are the evidence it
// rests on.
// ProviderAttemptState is the child's own lifecycle.
//
// It exists because AT-7's argument applies one level down and was missing: the
// child used to be written only after the provider accepted, so a crash between
// the call and that write left no record of WHICH provider was contacted or with
// what request identity — leaving the finalizer an attempt it knows was
// dispatched and no handle to query.
type ProviderAttemptState string

const (
	// ProviderDispatching is committed BEFORE the outbound call. From here on the
	// provider may have been contacted.
	ProviderDispatching ProviderAttemptState = "DISPATCHING"

	// ProviderAccepted means the provider replied and its request id (or
	// first-byte evidence) is recorded.
	ProviderAccepted ProviderAttemptState = "ACCEPTED"

	// ProviderFailed means the call failed without acceptance. The row is KEPT:
	// AT-14 makes a failed provider's cost platform loss rather than nothing, so
	// the record is evidence, not litter.
	ProviderFailed ProviderAttemptState = "FAILED"
)

type ProviderAttempt struct {
	ExecutionID uuid.UUID

	// ChildSeq orders the children within one attempt. Assigned by the
	// repository, not the caller: two concurrent appends choosing their own
	// sequence would collide on the uniqueness constraint, and the loser would
	// lose its evidence.
	ChildSeq int

	// State is the child's own lifecycle (see ProviderAttemptState).
	State ProviderAttemptState

	// RequestKey is minted by CORE before the outbound call, exactly as
	// charge_event_id is minted before Authorize (AZ-6) and for the same reason: a
	// lost response must leave core holding the key it needs to ask again. It is
	// what a crash-retry presents to a provider that honours request idempotency,
	// so a retried generation cannot be billed twice by the provider.
	RequestKey *uuid.UUID

	ProviderKey   string
	ProviderModel *string

	// ProviderRequestID is persisted as early as possible (AT-32 S7). It is the
	// only handle a finalizer has for querying the provider (AT-26), so a
	// settlement whose child never recorded it can only fall back to local
	// inference.
	ProviderRequestID *string

	// PricingVersion and PricingSnapshot are the child's OWN (AT-13). A fallback
	// child priced at the parent's version would be rated against a catalog that
	// never applied to it.
	PricingVersion  string
	PricingSnapshot json.RawMessage

	EvidenceKind     billingcontract.EvidenceKind
	RatedActualKnown bool
	RatedActual      *decimal.Decimal

	// Billable is per child because AT-14 makes a failed provider's cost before a
	// successful fallback platform loss in v1: the customer is charged for the
	// serving provider only.
	Billable bool
	Outcome  string

	PromptTokens     *int
	CompletionTokens *int

	StartedAt  time.Time
	FinishedAt *time.Time

	// CallLeaseUntil is the instant until which the caller that opened — or last
	// took over — this provider call OWNS it. It is the discriminator that makes a
	// resume winner-only.
	//
	// A DISPATCHING child says "a provider call was issued and its outcome is
	// unknown", and two things can be true of it: a caller is still waiting on the
	// response, or the caller is gone. Only elapsed time distinguishes them, so the
	// child carries the deadline rather than a reader computing it — a reader that
	// computes "is this stale?" and then acts on the answer has a window between the
	// two in which another reader computes the same answer, and both then call the
	// provider. That is two real generations at any provider without request
	// idempotency, billed to one authorization, and it also races the two outcome
	// annotations: the loser's write matches zero rows and strands an attempt whose
	// provider actually answered.
	//
	// So a takeover is a CONDITIONAL UPDATE on this column, exactly as the
	// compensation claim is one on the attempt, and the lease is refreshed by the
	// winner. NULL means no owner was ever declared: that is claimable, because the
	// alternative — an unresumable child — would leave the interaction permanently
	// unrecoverable.
	CallLeaseUntil *time.Time

	// CallOwner names the process holding the lease, so a stuck provider call can
	// be traced to one rather than merely observed.
	CallOwner *string
}

// ProviderCallClaim is the takeover of one attempt's unresolved provider call.
//
// Every condition for a LAWFUL resume is in the claim, so the conditional update
// either takes the call over or writes nothing at all. That matters because the
// refusals are not rare paths: a caller whose plan names a different provider must
// not have refreshed a lease on the way to being refused, and inside a rolled-back
// transaction it would not have — but the rule should not depend on the caller
// being inside one.
type ProviderCallClaim struct {
	ExecutionID uuid.UUID

	// ProviderKey is the provider the caller intends to call. It is part of the
	// PREDICATE: resuming a child committed for a different provider would hand the
	// caller a request key minted for somebody else, and the annotation afterwards
	// would file this provider's request id against that provider's evidence.
	ProviderKey string

	// OwnerID names the claiming process.
	OwnerID string

	// Now is the claim instant.
	Now time.Time

	// Lease is how long the winner owns the call before another retrier may take it
	// over. It is the same bound the first caller was given, so a takeover does not
	// hand out a shorter or longer ownership than the original.
	Lease time.Duration
}

// Validate rejects a claim that could not be safe.
func (c ProviderCallClaim) Validate() error {
	if c.ExecutionID == uuid.Nil {
		return fmt.Errorf("a provider-call claim needs an execution_id")
	}
	if c.ProviderKey == "" {
		return fmt.Errorf("a provider-call claim must name the provider it intends to call, or it " +
			"could resume an interaction committed for a different one")
	}
	if c.OwnerID == "" {
		return fmt.Errorf("a provider-call claim must name its owner, or a stuck call cannot be traced")
	}
	if c.Lease <= 0 {
		return fmt.Errorf("a provider-call claim needs a positive lease, or the call it takes over " +
			"is immediately takeable again and the exclusion means nothing")
	}
	return nil
}

// Validate enforces the coherence rules that are also table CHECKs, so a caller
// gets a readable error instead of a constraint violation.
func (p *ProviderAttempt) Validate() error {
	if p.ExecutionID == uuid.Nil {
		return fmt.Errorf("a provider attempt must name its parent execution_id")
	}
	if p.ProviderKey == "" {
		return fmt.Errorf("a provider attempt must name its provider")
	}
	if p.PricingVersion == "" {
		return fmt.Errorf("a provider attempt carries its own pricing_version (AT-13)")
	}
	switch p.State {
	case ProviderDispatching, ProviderAccepted, ProviderFailed:
	case "":
		return fmt.Errorf("a provider attempt must name its state")
	default:
		return fmt.Errorf("unknown provider attempt state %q", p.State)
	}
	// A child still DISPATCHING has, by definition, no evidence yet, so it cannot
	// be billable — the AT-39 rule stated for the state where it is easiest to get
	// wrong.
	if p.State == ProviderDispatching && (p.Billable || p.RatedActualKnown) {
		return fmt.Errorf("a DISPATCHING child has no evidence yet, so it cannot be billable or " +
			"carry a rated figure (AT-39)")
	}
	// AT-28l: "the provider reported zero cost" and "we never obtained a rated
	// figure" are different facts that both leave the amount at zero, so the
	// presence flag and the amount must agree.
	if !p.RatedActualKnown && p.RatedActual != nil && !p.RatedActual.IsZero() {
		return fmt.Errorf("rated_actual must be zero or absent when no rated figure exists (AT-28l)")
	}
	if p.EvidenceKind == billingcontract.EvidenceAbsent && p.RatedActualKnown {
		return fmt.Errorf("evidence_kind absent contradicts a known rated figure (AT-28l)")
	}
	if p.EvidenceKind == billingcontract.EvidenceAuthoritative && !p.RatedActualKnown {
		return fmt.Errorf("evidence_kind authoritative means the provider reported usage, so a " +
			"rated figure must exist (AT-28l)")
	}
	// AT-39: a customer charge requires durable evidence attributable to the
	// serving provider. A child marked billable with no figure asserts the
	// opposite of what it is being used to justify.
	if p.Billable && (!p.RatedActualKnown || p.EvidenceKind == billingcontract.EvidenceAbsent) {
		return fmt.Errorf("a billable child needs durable evidence and a rated figure (AT-39)")
	}
	if p.RatedActual != nil && p.RatedActual.IsNegative() {
		return fmt.Errorf("rated_actual must be non-negative (AT-28c)")
	}
	return nil
}

// ProviderOutcome is the annotation applied to a child once its call resolves.
//
// It is a narrow struct rather than a full ProviderAttempt because the caller at
// that point knows only what HAPPENED, not the child's whole identity — and
// passing a whole entity would invite it to rewrite the pricing snapshot or the
// request key that were committed before the call.
type ProviderOutcome struct {
	ExecutionID uuid.UUID
	ChildSeq    int

	// State must be ACCEPTED or FAILED. A child never returns to DISPATCHING.
	State ProviderAttemptState

	// ProviderRequestID is the provider's own identifier, when it issues one.
	ProviderRequestID *string

	// Outcome is a short reason, for a FAILED child.
	Outcome string

	At time.Time
}

// Validate rejects an annotation that would corrupt the child's meaning.
func (o ProviderOutcome) Validate() error {
	if o.ExecutionID == uuid.Nil {
		return fmt.Errorf("a provider outcome must name its attempt")
	}
	if o.ChildSeq < 0 {
		return fmt.Errorf("a provider outcome must name its child")
	}
	switch o.State {
	case ProviderAccepted, ProviderFailed:
		return nil
	case ProviderDispatching:
		return fmt.Errorf("a child never returns to DISPATCHING: the call has already resolved")
	default:
		return fmt.Errorf("unknown provider outcome state %q", o.State)
	}
}

// ProviderRepository is the child-record port. It is separate from Repository
// because the two have different write patterns — the attempt is a guarded state
// machine, a child is append-then-annotate — and merging them would put an
// append with no state precondition next to methods that are nothing but
// preconditions.
type ProviderRepository interface {
	// AppendProvider inserts a child and returns its assigned sequence. It MUST
	// join the caller's ambient transaction so the child and the parent's state
	// change commit together: a PROVIDER_ACCEPTED attempt with no child is a row
	// asserting the provider replied while holding no record of which provider.
	AppendProvider(ctx context.Context, p *ProviderAttempt) (int, error)

	// ClaimStaleProviderCall atomically takes over an attempt's unresolved provider
	// call and returns the child, or reports that it is not the caller's to take.
	//
	// It is ONE STATEMENT for the same reason the compensation claim is: the thing
	// it authorises — issuing the outbound call under the committed request key — is
	// not idempotent at a provider that does not honour request keys, so a
	// read-then-act would let two retriers both decide they had won.
	//
	// `claimed` false means the call is not resumable by this caller: the lease is
	// still live, the child names a different provider, it carries no request key, or
	// it resolved between the caller's read and this statement. All four mean "not
	// yours", and the caller composes the reason from the child it already read.
	ClaimStaleProviderCall(ctx context.Context, c ProviderCallClaim) (*ProviderAttempt, bool, error)

	// RecordProviderOutcome resolves a child that was committed before its call:
	// ACCEPTED with the provider's own request id, or FAILED with a reason.
	//
	// It is separate from AnnotateProvider because it is the ONE write the dispatch
	// path makes, and it must not be able to touch the pricing snapshot or the
	// request key that were committed before the call — those are the evidence the
	// call was made under.
	RecordProviderOutcome(ctx context.Context, o ProviderOutcome) error

	// AnnotateProvider records the full evidence of an existing child. Used by the
	// settlement path (C2) and by the finalizer after querying the provider.
	AnnotateProvider(ctx context.Context, p *ProviderAttempt) error

	// ListProviders returns an attempt's children in sequence order. The
	// finalizer reads them to decide which provider actually served the request
	// (AT-14).
	ListProviders(ctx context.Context, executionID uuid.UUID) ([]ProviderAttempt, error)
}
