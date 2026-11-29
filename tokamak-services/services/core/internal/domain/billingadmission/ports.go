// Package billingadmission is the core-side admission coordinator of ADR-0002
// §7: the saga that turns a request into a durable attempt with a durable
// credit hold, and the compensation lattice that cleans up when any step of it
// dies.
//
// Everything in this package is inert while the org's activation mode is
// DISABLED (plan §4.8). That is deliberate and it is what lets the whole of C0
// merge before the billing service is deployed: with mode DISABLED the
// coordinator writes no attempt row, contacts no peer, and returns a decision
// that tells the caller to proceed exactly as it did before billing existed.
//
// This package defines the ports and implements the saga. Infrastructure
// implements the ports (R1); nothing here imports HTTP or a database.
package billingadmission

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingattempt"
)

// ── Billing peer ────────────────────────────────────────────────────────────

// AuthorizeRequest is the ADR-0001 §2 Authorize payload. Its semantic core is
// (billing_subject_id, max_amount, currency, pricing_version) keyed on
// charge_event_id (AZ-6 table); the epoch and op id travel with it but are
// excluded from equality (AZ-20d), because a retry is a new op id of the same
// operation and comparing it would make every retry look divergent.
type AuthorizeRequest struct {
	// ChargeEventID is minted by CORE, once, in the attempt's opening
	// transaction (AZ-6). Billing must never mint it: a lost Authorize response
	// has to leave core holding the key it needs to compensate.
	ChargeEventID uuid.UUID

	BillingSubjectID string

	// MaxAmount MUST be bounded (AZ-27). A request whose cost cannot be bounded
	// and cannot be clamped is refused 422 not_safely_billable at admission —
	// before any hold, before any provider contact.
	MaxAmount decimal.Decimal

	Currency       string
	PricingVersion string

	// OperationEpoch is the operation's immutable creation instant, evaluated by
	// the replay-horizon guard (AZ-18) before any payload comparison.
	OperationEpoch time.Time

	// OpID is per-attempt transport identity, deliberately outside the semantic
	// core.
	OpID uuid.UUID
}

// AuthorizeResult is what billing durably decided.
type AuthorizeResult struct {
	// Granted is true only for a live ACTIVE hold. A refusal is not an error: it
	// is a decision, and it carries the differentiated code the client sees.
	Granted bool

	// AuthorizedAmount is the ceiling billing actually reserved, and every
	// settlement is validated against it (AT-20).
	//
	// It MUST equal what was asked for. ADR-0001 defines no partial
	// authorization: AZ-27 says Authorize is GIVEN a bounded max_amount and the
	// protocol answers with a hold for it or a refusal. Both directions of a
	// mismatch cost money — a lower ceiling silently books the excess as platform
	// loss on every request (AT-28d), a higher one reserves credit the request
	// could never consume and inflates the AT-36 exposure bound — so the
	// coordinator treats any difference as a protocol violation and fails closed.
	AuthorizedAmount decimal.Decimal

	// Currency is the currency billing says it reserved in.
	//
	// It is carried so it can be CHECKED. An amount without its currency is not a
	// money value, and a hold denominated in something other than the attempt's
	// currency is a ceiling that does not bound this request at all — every
	// comparison against it afterwards (AT-20's settlement validation, AT-28d's
	// cap) would be arithmetic between two different units.
	Currency string

	// Refusal carries the reason when Granted is false.
	Refusal *Refusal
}

// CanonicalMoneyScale is the FIXED number of fraction digits every amount on the
// billing wire carries. It matches the numeric(24,12) storage on both sides
// (ADR-0003 preamble).
//
// It lives here, next to the wire types, rather than in the transport: the scale
// is part of the PROTOCOL, not of the HTTP client. ADR-0001 §6 compares a retry
// against the stored operation field by field AS STRINGS, so a value rendered at
// a different scale is a different string and a legitimate retry would be
// classified DIVERGENT and answered 409 with an alert (AZ-13) — a paged incident
// manufactured by formatting. That makes the scale a rule the domain enforces on
// what it accepts, not merely a formatting choice on what it sends.
//
// It is deliberately NOT billingcontract's Amount scale: that type is micro-USD
// integers, chosen so the contract's invariant checks are exact integer
// arithmetic, and production storage is finer.
const CanonicalMoneyScale = 12

// CancelRequest is the ADR-0001 Cancel payload. Cancel over an absent row
// atomically creates a terminal CANCELLED tombstone (AZ-7), which is why the
// reaper may send it without knowing whether an Authorize ever landed.
type CancelRequest struct {
	ChargeEventID uuid.UUID
	Reason        string

	// NonContactProof records WHY non-contact is asserted. It is a structural
	// claim, never an evidential one: the only lawful values describe an attempt
	// that never reached DISPATCHING (AT-8), because a client-side connection
	// error cannot distinguish "no byte left" from "served then reset".
	NonContactProof string

	OperationEpoch time.Time
	OpID           uuid.UUID
}

// StrandRequest is the ADR-0001 Strand payload. STRANDED is ACTIVE with an
// alarm attached (AZ-1), not a different financial state, so stranding is a
// recovery step rather than a resolution.
type StrandRequest struct {
	ChargeEventID  uuid.UUID
	Reason         string
	OperationEpoch time.Time
	OpID           uuid.UUID
}

// AuthorizationClient is the call seam to the billing service. It is an
// interface in the domain and an HTTP client in infra (R1), which is what lets
// the whole coordinator be tested against reordered and failing peers without a
// server.
//
// Every method MUST be idempotent on ChargeEventID (ADR-0001 §2): a retry
// returns the stored result rather than acting twice.
type AuthorizationClient interface {
	Authorize(ctx context.Context, req AuthorizeRequest) (AuthorizeResult, error)

	// Cancel is safe to call speculatively. Over an absent row it tombstones
	// (AZ-7); over an ACTIVE row it releases the hold; over a terminal row it
	// returns the stored result. That total definition is what lets the reaper
	// compensate crash point K2 — "the Authorize was sent and we do not know
	// whether it landed" — with a single unconditional call.
	Cancel(ctx context.Context, req CancelRequest) error

	// Strand retains the hold and raises an alarm. It is the post-dispatch
	// compensation: AT-8 leaves no path to CANCELLED once the outbound call was
	// issued, so the hold stays and the finalizer resolves it against evidence.
	Strand(ctx context.Context, req StrandRequest) error
}

// ErrBillingUnavailable is what an AuthorizationClient returns when it could
// not obtain a durable answer: a timeout, a 5xx, a transport failure, or an
// unconfigured client.
//
// It is a distinct sentinel because the response differs from every other
// failure: ADR-0001 AZ-31 requires 503 with Retry-After, never 402. Telling a
// funded customer to buy credits because billing was unreachable is an accuracy
// failure, not a UX nit — and it is the failure a generic error would produce,
// since "no answer" and "refused" both end up as `err != nil`.
var ErrBillingUnavailable = errors.New("billingadmission: billing is unreachable or gave no durable answer")

// ── Usage limits ────────────────────────────────────────────────────────────

// LimitReservation is the outcome of the pre-flight usage-limit reservation
// that already exists on the request path.
type LimitReservation struct {
	// GroupID identifies the reservation group. It is recorded on the attempt
	// row because AT-33 requires the reaper's compensation to be derivable from
	// that row alone, and "cancel the reservation" is not derivable if the group
	// id only ever lived in a handler's local variable.
	GroupID *string

	// Allowed is false when a policy in block mode would be exceeded.
	Allowed bool

	// Err carries the typed limit-exceeded error so the handler can render the
	// existing 429 envelope unchanged.
	Err error

	// Headroom is what the tightest blocking USD budget has left after this
	// request's own reservation; nil when none matched. It feeds the
	// X-Tokamak-Budget-* response headers and nothing else.
	Headroom *BudgetHeadroom
}

// BudgetHeadroom is the remaining allowance a response reports.
type BudgetHeadroom struct {
	RemainingUSD decimal.Decimal
	ResetAt      time.Time
}

// Reserved reports whether a reservation actually exists to compensate.
func (r LimitReservation) Reserved() bool {
	return r.GroupID != nil && *r.GroupID != ""
}

// LimitReserver is the seam onto the existing usage-limit machinery. It is a
// port rather than a direct call so the coordinator can run the reservation
// INSIDE the same unit of work as the attempt insert (AT-6) without the domain
// knowing how transactions are threaded.
type LimitReserver interface {
	Reserve(ctx context.Context, req LimitReserveRequest) (LimitReservation, error)

	// Cancel releases a reservation. It MUST be idempotent: the reaper may call
	// it after a previous attempt already succeeded but crashed before recording
	// the fact.
	Cancel(ctx context.Context, groupID string) error
}

// LimitReserveRequest is the subset of the existing usage-limit inputs the
// coordinator needs to pass through. It is deliberately not the usagelimits
// types themselves: the coordinator has no business knowing how a policy
// matches, only whether a reservation was made and how to release it.
type LimitReserveRequest struct {
	UserID              uint
	OrganizationID      *uint
	TeamID              *uint
	Provider            string
	Model               string
	Source              string
	EstimatedCostUSD    *decimal.Decimal
	EstimatedInputToks  int64
	EstimatedOutputToks int64
	// OrgKey: the organization's own provider key serves the request (bring
	// your own key); budgets that exclude such traffic are not reserved.
	OrgKey bool
	// Agent, Tags and MalformedTagKeys feed an agent's per-tag budgets; the
	// gate sets them from the signed principal and the request's own tags
	// (usagelimitguard.ApplyAgentTags), never from the producer.
	Agent            bool
	Tags             []string
	MalformedTagKeys []string
}

// ── Activation ──────────────────────────────────────────────────────────────

// Activation is the per-org cutover state billing is authoritative for and core
// caches (plan §4.8).
type Activation struct {
	Mode billingattempt.Mode

	// Epoch is the activation epoch, frozen onto every attempt (AT-2). It is
	// what makes a stale replica detectable: an attempt admitted under an old
	// epoch is identifiable as such forever.
	Epoch int64

	// ValidUntil is the authority-issued expiry of this cache entry (plan r4-1).
	// Past it, a replica MUST synchronously verify or fail closed. A cache entry
	// with no expiry is what lets a partitioned replica treat stale SHADOW as
	// authoritative after the cutover.
	ValidUntil time.Time
}

// Expired reports whether the cached activation may no longer be relied on.
func (a Activation) Expired(now time.Time) bool {
	return a.ValidUntil.IsZero() || !now.Before(a.ValidUntil)
}

// ActivationSource resolves a subject's activation state.
//
// A resolver that cannot answer MUST return an error rather than a default.
// Defaulting to DISABLED would silently un-bill an ENFORCED org during a
// billing outage; defaulting to ENFORCED would 503 every request for an org
// that was never enrolled. Neither is a decision a cache is entitled to make,
// so the coordinator turns the error into the differentiated 503 of AZ-31.
type ActivationSource interface {
	Resolve(ctx context.Context, billingSubjectID string) (Activation, error)
}

// ── Ambient services ────────────────────────────────────────────────────────

// Clock is injectable so the kill-and-reorder matrix can drive deadlines
// without sleeping.
type Clock interface {
	Now() time.Time
}

// IDSource mints the two identifiers the saga depends on. Injected so tests can
// pin them: a crash-matrix test that cannot name the charge_event_id it is
// compensating cannot assert anything about idempotency.
type IDSource interface {
	NewUUID() uuid.UUID
}
