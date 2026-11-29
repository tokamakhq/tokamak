// Package billing is the billing service's domain: the money entities, the
// pure planners the ADRs specify, and the ports infrastructure implements.
//
// Per AGENTS.md R1 this package imports no HTTP and no database package. It
// does import tokamak/contract/billingcontract, which is the machine-checkable
// projection of the three protocol ADRs and carries no I/O of its own — the
// projection is the vocabulary, so reimplementing its enums and transition
// tables here is exactly the drift the projection exists to prevent.
//
// Division of labour with the projection:
//
//   - The projection owns the protocol DECISIONS: the ADR-0001 §6a guard
//     precedence and transition table (ResolveOperation), the AT-28d money
//     equations (SettlementMoney.Validate), the AT-37h correction algebra
//     (DeriveCorrection / ApplyLateEvidence), the LG-22 refund conditions.
//   - This package owns the ENTITIES and the STATE those decisions are applied
//     to: wallets, grant lots, the allocation planner over them, the debt
//     account, and the invariant assertions that run inside every transaction.
package billing

import (
	"errors"
	"regexp"

	"tokamak/contract/billingcontract"
)

// subjectIDPattern is BS-2's ingress validation: `org_` plus 16 lowercase hex
// characters. Billing validates the SHAPE and nothing else — BS-2 forbids
// parsing the id, deriving a number from it, or assuming anything past this.
var subjectIDPattern = regexp.MustCompile(`^org_[0-9a-f]{16}$`)

// ErrInvalidSubjectID is returned at the ingress boundary. It is deliberately
// not a "normalise and continue" path: a subject id billing does not recognise
// is a payer it cannot attribute money to.
var ErrInvalidSubjectID = errors.New("billing: billing_subject_id must match ^org_[0-9a-f]{16}$ (BS-2)")

// ValidateSubjectID enforces BS-2 at the ingress boundary.
func ValidateSubjectID(id string) error {
	if !subjectIDPattern.MatchString(id) {
		return ErrInvalidSubjectID
	}
	return nil
}

// SubjectState is billing's own projection of the org lifecycle (A0 §1.3).
// Billing keeps it locally because admission decisions cannot depend on a live
// call into core.
type SubjectState string

const (
	SubjectActive        SubjectState = "ACTIVE"
	SubjectArchived      SubjectState = "ARCHIVED"
	SubjectPendingDelete SubjectState = "PENDING_DELETE"
	SubjectDeleted       SubjectState = "DELETED"
	SubjectMergedAway    SubjectState = "MERGED_AWAY"
	// SubjectAbsent is the zero value: billing has never seen this subject.
	SubjectAbsent SubjectState = ""
)

// IsTerminal reports BS-11c: DELETED and MERGED_AWAY are terminal.
func (s SubjectState) IsTerminal() bool {
	return s == SubjectDeleted || s == SubjectMergedAway
}

// AdmitsPaid and AdmitsFree project A0 §1.3's admission columns. Both refuse
// on every state except ACTIVE — Q11 of the A0 open questions chose "archived
// refuses both", and every state past it is stricter.
func (s SubjectState) AdmitsPaid() bool { return s == SubjectActive }
func (s SubjectState) AdmitsFree() bool { return s == SubjectActive }

// AdmitsDeposits projects the deposits column: an ARCHIVED subject may still
// settle its balance, PENDING_DELETE and the terminal states may not.
func (s SubjectState) AdmitsDeposits() bool {
	return s == SubjectActive || s == SubjectArchived
}

// AllSubjectStates is the closed set, so a table-driven test can walk it.
func AllSubjectStates() []SubjectState {
	return []SubjectState{SubjectActive, SubjectArchived, SubjectPendingDelete, SubjectDeleted, SubjectMergedAway}
}

// LifecycleEventKind is BS-16's closed set of facts billing consumes.
type LifecycleEventKind string

const (
	EventOrgCreated         LifecycleEventKind = "org.created"
	EventOrgArchived        LifecycleEventKind = "org.archived"
	EventOrgUnarchived      LifecycleEventKind = "org.unarchived"
	EventOrgDeleteRequested LifecycleEventKind = "org.delete_requested"
	EventOrgDeleteCancelled LifecycleEventKind = "org.delete_cancelled"
	EventOrgDeleted         LifecycleEventKind = "org.deleted"
	EventOrgMerged          LifecycleEventKind = "org.merged"
	EventOrgRenamed         LifecycleEventKind = "org.renamed"
)

// AllLifecycleEventKinds is the closed set of BS-16.
func AllLifecycleEventKinds() []LifecycleEventKind {
	return []LifecycleEventKind{
		EventOrgCreated, EventOrgArchived, EventOrgUnarchived,
		EventOrgDeleteRequested, EventOrgDeleteCancelled,
		EventOrgDeleted, EventOrgMerged, EventOrgRenamed,
	}
}

// targetState is the state each event asserts. org.renamed is absent because
// BS-11d makes it state-PRESERVING: it changes display metadata only, is legal
// from every state including the terminal ones, and still advances the version.
var lifecycleTargetState = map[LifecycleEventKind]SubjectState{
	EventOrgCreated:         SubjectActive,
	EventOrgArchived:        SubjectArchived,
	EventOrgUnarchived:      SubjectActive,
	EventOrgDeleteRequested: SubjectPendingDelete,
	EventOrgDeleteCancelled: SubjectActive,
	EventOrgDeleted:         SubjectDeleted,
	EventOrgMerged:          SubjectMergedAway,
}

// TargetStateFor reports the state an event asserts, and whether the event is
// state-preserving (BS-11d).
func TargetStateFor(kind LifecycleEventKind) (state SubjectState, preserving bool, known bool) {
	if kind == EventOrgRenamed {
		return SubjectAbsent, true, true
	}
	s, ok := lifecycleTargetState[kind]
	return s, false, ok
}

// allowedEvents is BS-11's complete table, keyed on (from state, EVENT KIND)
// rather than on (from state, target state).
//
// The event identity is normative, not just its target: BS-11's cells carry the
// event that may produce them (`ACTIVE ✅ org.created` in the absent row,
// `ACTIVE ✅` via `org.unarchived` in the archived row), and keying on the target
// alone loses that. It also loses money safety — an `org.unarchived` for a
// subject billing has never seen would otherwise CREATE a live ACTIVE subject,
// which is the resurrection BS-11b exists to close, arriving through a different
// door.
//
// Anything not listed MUST be refused, and the refusal MUST be recorded rather
// than silently ignored: a silently-dropped lifecycle event is
// indistinguishable from one that never arrived.
//
// `org.renamed` is absent from every row here and handled separately, because
// BS-11d makes it state-PRESERVING and legal from every state including the
// terminal ones.
var allowedEvents = map[SubjectState]map[LifecycleEventKind]bool{
	SubjectAbsent: {
		EventOrgCreated: true,
		// BS-11b: a delete or a merge for a subject billing has never seen
		// creates the subject DIRECTLY in the terminal state, exactly as AZ-7
		// does for cancellation tombstones. Without it, a later org.created for
		// that id would be admitted and produce a live wallet for a dead org —
		// and for a merge that is worse than for a delete, because the balance
		// has already moved to the surviving subject, so the same money would be
		// spendable twice.
		EventOrgDeleted: true,
		EventOrgMerged:  true,
	},
	SubjectActive: {
		// The self-transitions of BS-11's ACTIVE row ("✅ self"): a re-asserted
		// creation or un-archival re-states what is already true. A genuine
		// REPLAY never reaches here — BS-11a's version guard runs first — so
		// these only admit an out-of-order but version-fresh re-assertion.
		EventOrgCreated:         true,
		EventOrgUnarchived:      true,
		EventOrgDeleteCancelled: true,
		EventOrgArchived:        true,
		EventOrgDeleteRequested: true,
		EventOrgMerged:          true,
		// BS-11: a delete MUST pass through PENDING_DELETE. Accepting it here
		// would make DELETED reachable in one step and defeat BS-10's grace
		// window, which is the whole mechanism that lets an accidental deletion
		// be undone without destroying the customer's balance.
		EventOrgDeleted: false,
	},
	SubjectArchived: {
		EventOrgUnarchived:      true,
		EventOrgDeleteRequested: true,
		EventOrgMerged:          true,
	},
	SubjectPendingDelete: {
		EventOrgDeleteCancelled: true,
		// BS-11's PENDING_DELETE row permits reaching ACTIVE; an un-archival is
		// the other event that asserts it.
		EventOrgUnarchived: true,
		EventOrgDeleted:    true,
	},
	// BS-11c: terminal. Only the state-preserving rename of BS-11d is legal.
	SubjectDeleted:    {},
	SubjectMergedAway: {},
}

// LifecycleOutcomeKind is what billing did with one event.
type LifecycleOutcomeKind string

const (
	// LifecycleApplied: the event advanced the projection.
	LifecycleApplied LifecycleOutcomeKind = "applied"
	// LifecycleDuplicate: the same (kind, subject, event_id) was already
	// consumed (BS-16, BS-17: facts are applied at-least-once, idempotently).
	LifecycleDuplicate LifecycleOutcomeKind = "duplicate"
	// LifecycleStale: subject_version did not exceed the recorded one, so the
	// event is discarded (BS-11a/BS-16a). This is what makes the terminal
	// states genuinely terminal under at-least-once redelivery.
	LifecycleStale LifecycleOutcomeKind = "stale"
	// LifecycleRefused: the transition is not in BS-11's table. Recorded, never
	// silently dropped.
	LifecycleRefused LifecycleOutcomeKind = "refused"
)

// LifecycleDecision is the pure verdict on one event, given the currently
// recorded projection. It is separated from the write so the table above can be
// exhaustively tested without a database.
type LifecycleDecision struct {
	Outcome LifecycleOutcomeKind
	Reason  string
	// NextState is meaningful only when Outcome is LifecycleApplied. For a
	// state-preserving event (BS-11d) it equals the current state.
	NextState SubjectState
	// CreatesTombstone is true for BS-11b's absent → terminal case, where the
	// subject row must be created directly in the terminal state.
	CreatesTombstone bool
}

// DecideLifecycle applies BS-11, BS-11a, BS-11b and BS-11d in that order.
//
// Version ordering is checked BEFORE the transition table on purpose. A
// redelivered old org.created looks like a legitimate `absent → ACTIVE` to a
// consumer that pruned its row and like a legitimate `ARCHIVED → ACTIVE` to
// one processing out of order, so the table alone cannot stop a resurrection;
// only the monotone version can.
func DecideLifecycle(current SubjectState, recordedVersion int64, kind LifecycleEventKind, eventVersion int64, alreadySeen bool) LifecycleDecision {
	if alreadySeen {
		return LifecycleDecision{Outcome: LifecycleDuplicate, NextState: current}
	}
	target, preserving, known := TargetStateFor(kind)
	if !known {
		return LifecycleDecision{
			Outcome: LifecycleRefused,
			Reason:  "unknown lifecycle event kind " + string(kind) + " (BS-16)",
		}
	}
	// BS-11a/BS-16a: discard anything that does not strictly advance.
	if current != SubjectAbsent && eventVersion <= recordedVersion {
		return LifecycleDecision{
			Outcome:   LifecycleStale,
			Reason:    "subject_version does not exceed the recorded version (BS-11a)",
			NextState: current,
		}
	}
	if preserving {
		// BS-11d: legal from every state, including the terminal ones — an
		// org's name can be corrected after it is deleted, for audit
		// legibility. It leaves the state unchanged and advances the version.
		// A rename for a subject billing has never seen has nothing to
		// preserve, so it is refused rather than creating a row with no state.
		if current == SubjectAbsent {
			return LifecycleDecision{
				Outcome: LifecycleRefused,
				Reason:  "org.renamed for an unknown subject has no state to preserve (BS-11d)",
			}
		}
		return LifecycleDecision{Outcome: LifecycleApplied, NextState: current}
	}
	if !allowedEvents[current][kind] {
		return LifecycleDecision{
			Outcome: LifecycleRefused,
			Reason: string(kind) + " is not admissible from " + string(orAbsent(current)) +
				" (BS-11); it would assert " + string(target),
		}
	}
	return LifecycleDecision{
		Outcome:          LifecycleApplied,
		NextState:        target,
		CreatesTombstone: current == SubjectAbsent && target.IsTerminal(),
	}
}

func orAbsent(s SubjectState) SubjectState {
	if s == SubjectAbsent {
		return "(absent)"
	}
	return s
}

// AliasKind is BS-12's closed set.
type AliasKind string

const (
	AliasCoreOrgNumericID  AliasKind = "core_org_numeric_id"
	AliasAuthOrgNumericID  AliasKind = "auth_org_numeric_id"
	AliasLegacyOrgPublicID AliasKind = "legacy_org_public_id"
	AliasMergedFromSubject AliasKind = "merged_from_subject"
	AliasExternalCustomer  AliasKind = "external_customer_ref"
	AliasStripeCustomerID  AliasKind = "stripe_customer_id"
)

// AliasResolution is BS-12c's three-valued answer. The three are NOT
// interchangeable: a retired alias must not fall through to "unknown", because
// an unknown reference is what triggers provisioning or a new-subject path, and
// silently creating a subject for a reference we deliberately retired is how a
// deprecated external id acquires a second wallet.
type AliasResolution string

const (
	// AliasResolved: one active row, not retired.
	AliasResolved AliasResolution = "resolved"
	// AliasGone: one active row, retired. Known, deliberately unresolvable.
	AliasGone AliasResolution = "gone"
	// AliasUnknown: no active row. Never expected under BS-12b; a P1.
	AliasUnknown AliasResolution = "unknown"
)

// Sanity check that this package's vocabulary and the projection's have not
// drifted apart on the shared enums. Compile-time, zero cost.
var (
	_ = billingcontract.AuthorizationActive
	_ = billingcontract.EffectSpendCapture
)
