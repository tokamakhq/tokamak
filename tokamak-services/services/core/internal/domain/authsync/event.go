package authsync

import (
	"encoding/json"
	"fmt"
	"time"
)

// EventKind enumerates the membership/tenancy facts core reports to the auth
// service. Auth is the single writer of RBAC state; core business flows
// enqueue one of these instead of writing rbac tables (the retired mirror).
type EventKind string

const (
	KindOrgUpsert       EventKind = "org.upsert"
	KindOrgMemberUpsert EventKind = "org.member.upsert"
	KindOrgMemberRemove EventKind = "org.member.remove"

	// Org lifecycle facts (billing subject contract BS-16/BS-18, open
	// question Q5). These are FACTS, not commands: a consumer applies them
	// at-least-once and idempotently.
	//
	// Why they exist even though org.upsert already carries archived_at:
	// a financial consumer cannot infer a lifecycle transition from the
	// *shape* of an upsert, and it certainly cannot infer a deletion from a
	// missing upsert or from scope.purge (an RBAC-cleanup instruction with
	// no ordering guarantee relative to the org row itself — BS-18).

	// KindOrgArchived — the org became reversibly non-admissible.
	KindOrgArchived EventKind = "org.archived"
	// KindOrgUnarchived — the org became admissible again.
	KindOrgUnarchived EventKind = "org.unarchived"
	// KindOrgDeleted — terminal. The subject is tombstoned permanently
	// (BS-7); a later re-create with identical attributes is a NEW subject.
	KindOrgDeleted EventKind = "org.deleted"
	// KindOrgMerged — terminal for the absorbed ("from") subject. Never
	// rekeys a financial row (BS-9): the payload names both sides so the
	// consumer records an alias and moves residual value explicitly.
	KindOrgMerged EventKind = "org.merged"
	// Team events returned with the team RBAC scope.
	// Owner is its own kind rather than a role on the member event because
	// auth seeds it through SyncTeamOwner, which is the one write the owner
	// floor (R8) lets into an ownerless scope.
	KindTeamOwnerUpsert  EventKind = "team.owner.upsert"
	KindTeamMemberUpsert EventKind = "team.member.upsert"
	KindTeamMemberRemove EventKind = "team.member.remove"
	KindScopePurge       EventKind = "scope.purge"
)

// AllEventKinds is the single enumeration of every kind core can enqueue, in
// declaration order.
//
// It is the first half of the exhaustiveness guard for EventKind. The second
// half is the sender's route table, which is proved total against this list by
// TestRouteCoversEveryEventKind in infra/auth. Declaring a new constant
// without adding it here fails TestAllEventKindsListsEveryDeclaredKind (which
// parses this file's own AST), and adding it here without routing it fails the
// infra test — so a new kind cannot be silently unhandled in either place.
func AllEventKinds() []EventKind {
	return []EventKind{
		KindOrgUpsert,
		KindOrgMemberUpsert,
		KindOrgMemberRemove,
		// main's team dimension. Listed in declaration order with the rest so the
		// enumeration stays the single answer to "what can core enqueue" — the
		// guard that caught their absence is the reason it is worth keeping so.
		KindTeamOwnerUpsert,
		KindTeamMemberUpsert,
		KindTeamMemberRemove,
		KindScopePurge,
		KindOrgArchived,
		KindOrgUnarchived,
		KindOrgDeleted,
		KindOrgMerged,
	}
}

// IsOrgLifecycle reports whether the kind is one of the org lifecycle facts
// that carry the monotone subject_version of BS-11a.
func IsOrgLifecycle(kind EventKind) bool {
	switch kind {
	case KindOrgArchived, KindOrgUnarchived, KindOrgDeleted, KindOrgMerged:
		return true
	default:
		return false
	}
}

// Event is one durable outbox row: a fact about membership/tenancy that must
// reach the auth service at least once, in enqueue order.
type Event struct {
	ID            uint
	Kind          EventKind
	Payload       json.RawMessage
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
	DispatchedAt  *time.Time
}

// Payload shapes. Field names are the wire contract with auth's internal
// sync endpoints — change them only together with the auth handlers.

type OrgUpsertPayload struct {
	ID         uint       `json:"id"`
	PublicID   string     `json:"public_id"`
	Slug       string     `json:"slug"`
	Name       string     `json:"name"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
	// IsPersonal mirrors organizations.is_personal so
	// auth's switcher can flag the personal org without pattern-matching the
	// slug (PP-8). Always sent, never omitempty: an older auth ignores the
	// field, and a newer auth receiving a payload WITHOUT it falls back to the
	// slug shape — so the absence must mean "older core", not "false".
	IsPersonal bool `json:"is_personal"`
}

type OrgMemberUpsertPayload struct {
	OrgID  uint `json:"org_id"`
	UserID uint `json:"user_id"`
	// Role is set on a ROLE fact and omitted on a STATE fact.
	Role string `json:"role,omitempty"`
	// Disabled makes the fact a STATE fact: auth sets
	// the per-organization disabled state and never touches the role, so a disable decided on an older read cannot write an
	// older role back. A POINTER, omitted when nil: a role fact says nothing
	// about the state and auth leaves it as it is, so a role change of a
	// disabled member never re-enables them.
	Disabled *bool `json:"disabled,omitempty"`
	// TeamIDs, on a STATE fact, are the ids of every team of the
	// organization. Auth has no team table: it writes this organization onto
	// those teams' grants that lack it, before its owner floor and
	// disabled-membership filter read the column.
	TeamIDs []uint `json:"team_ids,omitempty"`
}

type OrgMemberRemovePayload struct {
	OrgID  uint `json:"org_id"`
	UserID uint `json:"user_id"`
}

// Team payloads. OrgID is carried so auth can denormalize organization_id
// onto the team-scope assignment, the same way it does for org membership.

type TeamOwnerUpsertPayload struct {
	TeamID uint `json:"team_id"`
	UserID uint `json:"user_id"`
	OrgID  uint `json:"organization_id"`
}

type TeamMemberUpsertPayload struct {
	TeamID uint   `json:"team_id"`
	UserID uint   `json:"user_id"`
	OrgID  uint   `json:"organization_id"`
	Role   string `json:"role"`
}

type TeamMemberRemovePayload struct {
	TeamID uint `json:"team_id"`
	UserID uint `json:"user_id"`
}

type ScopePurgePayload struct {
	ScopeKind string `json:"scope_kind"`
	ScopeID   uint   `json:"scope_id"`
}

// SubjectVersionField is the JSON key the monotone order-carrier of BS-11a
// travels under. It is stamped by the sender, not by the enqueuing business
// flow — see StampSubjectVersion for why.
const SubjectVersionField = "subject_version"

// OrgLifecyclePayload is the wire shape of org.archived / org.unarchived /
// org.deleted.
//
// BillingSubjectID is the core organizations.public_id (BS-1) — the only org
// identifier a financial row may carry. OrgID travels alongside it because
// auth's mirror is keyed on the numeric core id, and auth is the receiver of
// this event; a consumer that stores money MUST key on BillingSubjectID and
// ignore OrgID (BS-3).
//
// SubjectVersion is zero on the enqueued row and stamped at dispatch — see
// StampSubjectVersion.
type OrgLifecyclePayload struct {
	OrgID            uint   `json:"org_id"`
	BillingSubjectID string `json:"billing_subject_id"`
	// SubjectVersion carries `omitempty` deliberately. It is stamped at
	// dispatch, so at enqueue it is genuinely UNASSIGNED — and a stored
	// payload reading `"subject_version": 0` would be a false statement to
	// every later reader of the table (an operator, a manual replay, a CDC
	// consumer). Absent is the truth; zero is a lie. A stamped value is never
	// zero, because BIGSERIAL starts at 1.
	SubjectVersion uint64    `json:"subject_version,omitempty"`
	OccurredAt     time.Time `json:"occurred_at"`
	// Actor is the principal that caused the fact. NOT `omitempty`: BS-16
	// lists it as a required payload field, and a silently absent key is
	// indistinguishable from a producer that forgot it. An explicit empty
	// string says "core could not attribute this", which is currently the
	// truth on the archival path — ArchiveOrganization and the admin handler
	// behind it do not thread the acting principal into the domain service,
	// and core has no actor-from-context helper the domain layer may read.
	// Threading it is a signature change across the org admin surfaces and is
	// deliberately NOT done here; until it is, a consumer that requires a
	// non-empty actor will reject these facts.
	Actor string `json:"actor"`
}

// OrgMergedPayload is the wire shape of org.merged. Two subjects, named
// explicitly so the direction can never be inferred wrongly: `from` is the
// LOSER (absorbed, becomes terminal MERGED_AWAY) and `into` is the WINNER
// (survives).
type OrgMergedPayload struct {
	FromOrgID            uint      `json:"from_org_id"`
	FromBillingSubjectID string    `json:"from_billing_subject_id"`
	IntoOrgID            uint      `json:"into_org_id"`
	IntoBillingSubjectID string    `json:"into_billing_subject_id"`
	SubjectVersion       uint64    `json:"subject_version,omitempty"`
	OccurredAt           time.Time `json:"occurred_at"`
	Actor                string    `json:"actor"`
}

// StampSubjectVersion returns event.Payload with the BS-11a subject_version
// stamped from the outbox row's own BIGSERIAL id. Non-lifecycle kinds are
// returned unchanged.
//
// # WHY THE OUTBOX SERIAL, AND EXACTLY WHAT IT DOES AND DOES NOT GUARANTEE
//
// Read the last paragraph before relying on this: it is a PARTIAL
// satisfaction of BS-11a, not a complete one.
//
// BS-11a wants a version "monotonically increasing per subject and assigned by
// core at the moment the fact becomes durable". Core has no per-org counter to
// derive one from: organizations.permission_version and .policy_version exist
// but are RBAC/limits cache-busters bumped by unrelated writes, so they are
// neither monotone with respect to lifecycle facts nor advanced by them — and
// adding a column is a migration this change may not make.
//
// auth_sync_outbox.id (BIGSERIAL) is used instead. It is a
// GLOBAL order-carrier rather than a per-subject counter. Sparseness is fine:
// a strictly increasing global sequence is strictly increasing on every
// subsequence, and BS-11a requires only "greater than the recorded one", never
// density.
//
// WHAT HOLDS:
//
//   - STABLE UNDER REDELIVERY. The version is the row id, so the Nth
//     redelivery of a row carries the same version as the first. A consumer
//     applying BS-11a's "ignore anything not greater" treats a redelivery as
//     a no-op, which is right: the row asserts one fact once. (This is safe
//     only for a consumer that records the version in the SAME transaction as
//     the state change it describes. One that records the version first and
//     then crashes has lost the fact, and no producer-side scheme can fix
//     that for it.)
//   - DELIVERY ORDER MATCHES ID ORDER. ListPending orders by id ascending and
//     stops at the first row that is not yet due (see the head-of-line rule
//     in Dispatcher.drainLocked), the dispatcher is single-writer under an
//     advisory lock, and sends are sequential. So a lower id is never
//     delivered after a higher one.
//
// WHAT DOES NOT HOLD — the id is NOT "assigned at the moment the fact becomes
// durable":
//
//	Sequence values are drawn at INSERT, not at COMMIT. A transaction can
//	allocate id 10, stay open, and commit after another transaction has
//	allocated AND committed id 11. The dispatcher only ever sees committed
//	rows, so it delivers 11 first and 10 later — an inversion that the
//	ordering rule above cannot see, because by the time 10 is visible, 11 is
//	already gone. The advisory lock serializes DISPATCHERS, not PRODUCERS.
//
//	For a single subject this needs two concurrent lifecycle mutations of the
//	same org, at least one of them inside a long transaction. Service.setArchived
//	narrows it (it emits from the re-read state and skips no-ops) but does not
//	close it: it takes no row lock.
//
//	THE FIX IS A MIGRATION AND IS NOT IN THIS CHANGE: a per-org lifecycle
//	counter column, incremented under a row lock in the same transaction as
//	the lifecycle write, with the resulting value written into the payload
//	before commit. Until then a consumer MUST treat
//	subject_version as a strong-but-not-total order and MUST NOT rely on it
//	as the sole guard for an irreversible effect.
//
// The version is stamped at dispatch rather than at enqueue because the row id
// does not exist until the INSERT returns, and the enqueue joins the caller's
// business transaction (a second UPDATE to backfill it would widen that
// transaction). The consequence is that the STORED payload has no
// subject_version at all — see the field comment on OrgLifecyclePayload for
// why it is absent rather than zero.
func StampSubjectVersion(event Event) (json.RawMessage, error) {
	if !IsOrgLifecycle(event.Kind) {
		return event.Payload, nil
	}
	fields := map[string]json.RawMessage{}
	if len(event.Payload) > 0 {
		if err := json.Unmarshal(event.Payload, &fields); err != nil {
			return nil, fmt.Errorf("authsync: decode %s payload for version stamping: %w", event.Kind, err)
		}
	}
	version, err := json.Marshal(uint64(event.ID))
	if err != nil {
		return nil, fmt.Errorf("authsync: encode subject_version: %w", err)
	}
	fields[SubjectVersionField] = version
	stamped, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("authsync: encode %s payload: %w", event.Kind, err)
	}
	return stamped, nil
}
