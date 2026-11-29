// Package billingattempt is the core-side attempt row of ADR-0002 and the
// guarded operations over it.
//
// The attempt row is the single most important recovery artefact in the system.
// If core dies between "I authorized $2" and "I called the provider", nothing
// else can distinguish NEVER CONTACTED from CONTACTED AND WE DO NOT KNOW: the
// first is a free release, the second is a hold that must stay held. Every
// design choice here follows from making that distinction durable BEFORE the
// risky action rather than after it (AT-7), and from AT-33 — the reaper must be
// able to derive its action from this row alone.
//
// The state machine itself is not redefined here. It lives in
// services/contract/billingcontract, which is the executable projection of the
// ADR, and this package consults it. Two definitions of one machine is how the
// two drift, and the one that decides money would be whichever writer got there
// first.
package billingattempt

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"tokamak/contract/billingcontract"
	"tokamak/core/internal/domain/billingroute"
)

// Mode is the per-org activation state of the plan's §4.8 cutover machine. It
// is recorded on the attempt and immutable there (AT-2), which is what makes
// "dispatch-time state never reclassifies" enforceable rather than aspirational.
type Mode string

const (
	// ModeDisabled is the pre-enrolment state and the default everywhere. No
	// attempt row is written, no authorization is requested, and the request
	// path behaves exactly as it did before billing existed.
	ModeDisabled Mode = "DISABLED"

	// ModeShadow writes observation attempts and charges nothing, ever (AT-4).
	ModeShadow Mode = "SHADOW"

	// ModeEnforcing is the two-phase cutover window: effective_at is set beyond
	// the maximum cache lifetime plus a clock-skew allowance, so no replica can
	// still be treating stale SHADOW as authoritative when ENFORCED begins
	// (plan §4.8, r4-1).
	ModeEnforcing Mode = "ENFORCING"

	// ModeEnforced requires a durable credit authorization before the provider
	// is contacted.
	ModeEnforced Mode = "ENFORCED"

	// ModePausedClosed is the rollback state. It DRAINS: already-authorized
	// attempts settle normally and no new paid admission is granted. It
	// deliberately does not reclassify anything (plan §4.8).
	ModePausedClosed Mode = "PAUSED_CLOSED"
)

// AllModes enumerates the closed set, in cutover order.
func AllModes() []Mode {
	return []Mode{ModeDisabled, ModeShadow, ModeEnforcing, ModeEnforced, ModePausedClosed}
}

// Valid reports whether m is a known mode.
func (m Mode) Valid() bool {
	for _, k := range AllModes() {
		if k == m {
			return true
		}
	}
	return false
}

// RequiresAuthorization reports whether a paid admission in this mode needs a
// durable credit authorization.
//
// PAUSED_CLOSED returns true and is then refused upstream rather than admitted
// without a hold: the rollback state stops NEW paid admission (plan §4.7), and
// answering false here would silently convert every request in a rollback
// window into an unbilled one.
func (m Mode) RequiresAuthorization() bool {
	return m == ModeEnforcing || m == ModeEnforced || m == ModePausedClosed
}

// WritesAttempts reports whether an attempt row is written at all. DISABLED is
// the only mode that writes none — which is what makes the whole of C0 inert
// until an operator turns it on.
func (m Mode) WritesAttempts() bool { return m != ModeDisabled }

// Attempt is one row of billing_attempts.
//
// The pointer fields are the ones that are genuinely absent for part of the
// row's life or for a whole class of attempts, and each absence means something
// specific:
//
//   - ChargeEventID is nil exactly when the admission kind is not
//     CREDIT_AUTHORIZED (AT-3, a table CHECK).
//   - AuthorizedAmount is nil before admission freezes it (AT-12) and forever
//     on a non-credit attempt.
//   - UsageLimitReservationGroupID is nil when the route had no limit policy in
//     force, which is the CREATED-versus-LIMIT_RESERVED distinction of AT-6.
type Attempt struct {
	// ExecutionID is the A0 EX-1 canonical generation id: server-minted, one per
	// attempt, never caller-suppliable (EX-2), and the join key between the
	// metering half and the money half (EX-3).
	ExecutionID uuid.UUID

	// ChargeEventID is the ADR-0001 idempotency key. Minted in the opening
	// transaction (AZ-6) so a lost Authorize response still leaves core holding
	// the key it needs to compensate.
	ChargeEventID *uuid.UUID

	// BillingSubjectID is the A0 BS-1 string subject. Never a numeric org id:
	// those are ambiguous between two independently-sequenced tables (BS-3).
	BillingSubjectID string

	// CredentialID identifies the inference-capable principal (A0 PB-7).
	CredentialID string

	// ClientRequestID is caller-supplied, optional and NON-unique (A0 EX-5). It
	// must never be used for idempotency, deduplication, or any money decision.
	ClientRequestID *string

	AdmissionKind   billingcontract.AdmissionKind
	BillingMode     Mode
	ActivationEpoch int64

	// AuthorizedAmount is the risk CEILING, never an invoice and never a default
	// charge (AT-27).
	AuthorizedAmount *decimal.Decimal
	Currency         string

	RouteProducer           billingroute.Producer
	PricingVersion          string
	SettlementPolicyVersion string

	UsageLimitReservationGroupID *string

	// UsageUserID, UsageOrganizationID, UsageModel and UsageProvider are the
	// ANALYTICS ATTRIBUTION for the token_usage row the settle transaction writes
	// (AT-17), and they are on the attempt because the FINALIZER has to write that
	// row when the request handler is long gone.
	//
	// Without them a finalizer settlement does not write a missing row, it writes a
	// WRONG one: token_usage.user_id, model and provider are NOT NULL with no
	// foreign key, so it would insert user "0" with an empty model — into a table
	// whose three rollups are maintained by INSERT triggers and cannot be
	// recomputed. Reconciliation would not catch it either, because it counts usage
	// rows and a wrong row counts.
	//
	// NO MONEY DECISION READS THEM. The subject is BillingSubjectID, the credential
	// is CredentialID, the route is RouteProducer. They are stamped from the
	// usage-limit reservation request admission already receives, so no producer
	// had to be taught anything new.
	UsageUserID         uint
	UsageOrganizationID *uint
	UsageModel          string
	UsageProvider       string

	State          billingcontract.AttemptState
	StateChangedAt time.Time

	// StaleAfter is derived from the enforced maximum request duration plus a
	// clock-skew allowance, and MUST NOT be shorter (AT-9): a short sweep timer
	// turns slow generations into UNCERTAIN rows and floods the operator queue.
	StaleAfter *time.Time

	// EvidenceWindowUntil bounds the single-resolution window of AT-34, measured
	// from the transition into DISPATCHING.
	EvidenceWindowUntil *time.Time

	SettlementFenceToken int64
	SettlementOwner      *string
	SettlementLeaseUntil *time.Time

	CompensationAttempts int
	CompensationNextAt   *time.Time
	LastError            string

	// CompensationClaimedAt and CompensationOwner are the durable claim the
	// reaper takes BEFORE it issues any external cancel.
	//
	// The claim is the serialisation point the reaper and the dispatcher were
	// missing. Compensation releases the credit hold and the usage-limit
	// reservation — both irreversible — and only then writes CANCELLED with a
	// conditional update. Without a claim a dispatcher can win
	// ADMITTED -> DISPATCHING in between and call the provider with nothing
	// reserved behind it, which no ordering of the reaper's own steps can fix:
	// releasing last would instead write CANCELLED while the hold was live, and
	// AT-8 makes that a false terminal statement.
	//
	// It is WRITE-ONCE. It may be re-owned when the lease (CompensationNextAt)
	// expires, so a crashed compensator is recoverable, but it is never cleared:
	// clearing it would re-open an attempt for dispatch after core had already
	// asked billing to release its hold.
	CompensationClaimedAt *time.Time
	CompensationOwner     *string

	// StrandPending is true when the local transition to UNCERTAIN committed but
	// billing has not acknowledged the Strand.
	//
	// Without it a failed Strand is invisible: the hold stays ACTIVE on the
	// billing side with none of the alarm AZ-1 requires, while core believes the
	// attempt is safely stranded — and the reaper's recovery for an UNCERTAIN row
	// is "finalize", never "strand again", so nothing would ever retry it.
	StrandPending bool

	ProviderFirstContactAt *time.Time

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Errors the domain raises. They are values because the caller's response
// differs per case: a conflict is a real concurrency event to be reported, a
// stale fence means abort without retrying (AT-24), and an illegal transition
// is a programming error.
var (
	// ErrNotFound means no attempt row exists for the execution id. It is a real,
	// reachable state of the recovery problem (billingcontract.AttemptAbsent,
	// crash point K0), not necessarily an error.
	ErrNotFound = errors.New("billingattempt: no attempt row")

	// ErrIllegalTransition means the requested edge is not in
	// billingcontract.AttemptTransitions(). It is a bug, not a race.
	ErrIllegalTransition = errors.New("billingattempt: illegal lifecycle transition")

	// ErrStateConflict means the row was in neither an accepted source state nor
	// the target state, so the caller's view of the world is wrong.
	ErrStateConflict = errors.New("billingattempt: attempt is in an unexpected state")

	// ErrFenceLost means the conditional fence predicate matched zero rows. The
	// holder MUST abort rather than retry under its old token (AT-24).
	ErrFenceLost = errors.New("billingattempt: settlement fence was taken by a higher token")

	// ErrCompensationClaimed means the transition was refused because a
	// compensator holds a claim on the attempt.
	//
	// It is distinct from the general ErrStateConflict (which it accompanies rather
	// than replaces) because the CALLER's next move is different. An ordinary state
	// conflict means "your view is stale, work out what is owed"; a claim conflict
	// means "another worker owns this attempt's compensation and may already have
	// released its hold". A dispatcher that answered the second by compensating
	// would be performing irreversible money operations on an attempt it does not
	// own, duplicating work the claim-holder is in the middle of.
	ErrCompensationClaimed = errors.New(
		"billingattempt: the attempt is claimed for compensation, so its hold may already have " +
			"been released and it must not be dispatched")

	// ErrImmutable means a caller tried to change a field AT-I8 freezes.
	ErrImmutable = errors.New("billingattempt: field is immutable after the transaction that wrote it")
)

// Validate checks the invariants that must hold for any attempt the domain
// hands to a repository. They are also table CHECKs (AT-3 says so explicitly),
// and both layers are wanted: the CHECK is what a repair command cannot route
// around, and this is what gives a caller an error it can read.
func (a *Attempt) Validate() error {
	if a.ExecutionID == uuid.Nil {
		return fmt.Errorf("execution_id is required (A0 EX-1)")
	}
	if a.BillingSubjectID == "" {
		return fmt.Errorf("billing_subject_id is required (A0 BS-1)")
	}
	if a.CredentialID == "" {
		return fmt.Errorf("credential_id is required (A0 PB-7)")
	}
	if !a.BillingMode.Valid() {
		return fmt.Errorf("unknown billing_mode %q", a.BillingMode)
	}
	if a.RouteProducer == "" {
		return fmt.Errorf("route_producer is required: an attempt with no classification is " +
			"unmetered spend (AT-41)")
	}
	if a.PricingVersion == "" || a.SettlementPolicyVersion == "" {
		return fmt.Errorf("pricing_version and settlement_policy_version are required (AT-12, AT-40)")
	}
	if a.Currency == "" {
		return fmt.Errorf("currency is required")
	}

	// AT-3 / AT-I2, both directions. The reverse direction — a shadow attempt
	// carrying a charge event — is the half that gets forgotten when the rule is
	// written as two one-way checks, and it is the more dangerous half: it is a
	// money key attached to something that must never be debited (AT-I10).
	hasCharge := a.ChargeEventID != nil && *a.ChargeEventID != uuid.Nil
	if a.AdmissionKind.RequiresChargeEventID() != hasCharge {
		return fmt.Errorf("charge_event_id must be present if and only if admission_kind is "+
			"CREDIT_AUTHORIZED (AT-3); kind=%q present=%v", a.AdmissionKind, hasCharge)
	}

	if a.AuthorizedAmount != nil {
		if !a.AdmissionKind.RequiresChargeEventID() {
			return fmt.Errorf("only a CREDIT_AUTHORIZED attempt has a ceiling to record (AT-12)")
		}
		if a.AuthorizedAmount.IsNegative() {
			return fmt.Errorf("authorized_amount must be non-negative (AT-28c)")
		}
	}
	return nil
}

// CompensationClaimed reports whether a compensation claim exists.
//
// A claimed attempt MUST NOT be dispatched: core may already have told billing to
// release the hold, so the provider would serve a request with nothing reserved
// behind it.
func (a *Attempt) CompensationClaimed() bool {
	return a != nil && a.CompensationClaimedAt != nil
}

// IsBornState reports whether s is a state an attempt may be created in (AT-6).
func IsBornState(s billingcontract.AttemptState) bool {
	return s == billingcontract.AttemptCreated || s == billingcontract.AttemptLimitReserved
}

// BornState returns the state the opening transaction commits: LIMIT_RESERVED
// when the route had a usage-limit policy in force, CREATED otherwise (AT-6).
// Both are pre-admission resting states and both compensate identically.
func BornState(reservedLimit bool) billingcontract.AttemptState {
	if reservedLimit {
		return billingcontract.AttemptLimitReserved
	}
	return billingcontract.AttemptCreated
}

// ProviderContactPossible reports whether the provider may already have been
// contacted. It is the pivot of the whole machine (AT-7/AT-8) and it is
// delegated to the contract so there is exactly one answer.
func (a *Attempt) ProviderContactPossible() bool {
	return a.State.ProviderContactPossible()
}

// HoldsAuthorization reports whether a live credit authorization is expected to
// exist for this attempt AND is still this package's business to compensate.
//
// It is true from CREATED onwards for a CREDIT_AUTHORIZED attempt, not from
// ADMITTED: crash point K2 is precisely "the Authorize was sent and the outcome
// is unknown", so a recovering process must assume a hold MAY exist as soon as
// the charge event id was minted. Assuming otherwise is how a hold is orphaned.
//
// Both TERMINAL states return false, and that is the safe default for the thing
// this predicate gates — a remote Cancel or Strand. CANCELLED has already been
// compensated. SETTLED is the subtler one: a hold may genuinely still be live
// there, between the settle transaction and the dispatcher delivering the
// envelope (crash point K8), but the operation owed at that point is the RECORDED
// resolution, not a compensation. AT-33a is explicit that post-settlement
// recovery "redelivers the resolution the attempt recorded, not 'capture or
// release, whichever'", so the dispatcher branches on that stored resolution and
// has no reason to consult this predicate. Returning true here would only ever
// serve a caller that was about to do the wrong thing.
func (a *Attempt) HoldsAuthorization() bool {
	if a.AdmissionKind != billingcontract.AdmissionCreditAuthorized {
		return false
	}
	return !a.State.IsTerminal()
}
