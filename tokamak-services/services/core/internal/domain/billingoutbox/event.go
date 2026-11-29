// Package billingoutbox emits the org lifecycle facts billing consumes (A0
// §1.5, BS-16 … BS-18; plan question Q5).
//
// These are FACTS, not commands (BS-17). Billing applies them at-least-once and
// idempotently, keyed on (kind, billing_subject_id, event_id), and derives no
// money movement from them beyond the explicitly audited merge pairs. A
// replayed org.deleted re-asserts the same terminal state and produces no new
// ledger effect — which is why an at-least-once dispatcher is sufficient here
// and none of the exactly-once machinery of the settlement path is needed.
//
// WHY A SEPARATE OUTBOX FROM auth_sync_outbox. BS-16 leaves the choice to this
// PR. Four reasons, and all four are properties of the two consumers rather
// than preferences:
//
//  1. auth_sync_outbox tracks delivery with ONE dispatched_at and one
//     attempts/next_attempt_at pair. Two independent consumers on one row need
//     per-consumer cursors, which is a schema change to a live table plus a
//     rewrite of the auth dispatcher's claim query — and it puts billing's
//     retry state in the path of auth's.
//  2. The kind sets barely overlap. auth needs org.member.upsert,
//     org.member.remove and scope.purge, which a financial consumer must never
//     act on; billing needs org.created, org.renamed, org.delete_requested and
//     org.delete_cancelled, none of which exist in the auth set (BS-18).
//  3. Billing's events carry a monotone subject_version (BS-11a) and auth's
//     cannot. Adding a NOT NULL version to auth_sync_outbox would either
//     backfill a meaningless value onto member events or make the column
//     nullable, and a nullable ordering key is not an ordering key.
//  4. Retention differs by a large factor: auth-sync rows are prunable once
//     delivered, financial events must survive the ADR-0001 AZ-11 disaster
//     replay window.
//
// The cost is a second dispatcher job, which is a thin adaptation of
// auth_sync_dispatcher_job and stays gated on activation mode until an operator
// enables it.
package billingoutbox

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// EventKind is the closed set of BS-16 lifecycle facts.
type EventKind string

const (
	// KindOrgCreated provisions the wallet (state DISABLED) and sets the subject
	// ACTIVE.
	KindOrgCreated EventKind = "org.created"

	// KindOrgRenamed changes display metadata only and NEVER touches the key
	// (BS-16, BS-13). BS-11d makes it legal from every state including the
	// terminal ones — an org's name can be corrected after deletion for audit
	// legibility — and it still advances the version, because a rename that did
	// not would be indistinguishable from a replay and would be dropped.
	KindOrgRenamed EventKind = "org.renamed"

	// KindOrgArchived refuses new admissions and keeps balances readable.
	KindOrgArchived EventKind = "org.archived"

	// KindOrgUnarchived returns the subject to ACTIVE.
	KindOrgUnarchived EventKind = "org.unarchived"

	// KindOrgDeleteRequested is the reversible PENDING_DELETE state (BS-10). It
	// exists as a separate fact from org.deleted because both underlying needs
	// are real: accidental deletion must be undoable without destroying a
	// balance, and a terminal state must actually be terminal.
	KindOrgDeleteRequested EventKind = "org.delete_requested"

	// KindOrgDeleteCancelled reverses a delete request.
	KindOrgDeleteCancelled EventKind = "org.delete_cancelled"

	// KindOrgDeleted is TERMINAL on the billing side: the wallet freezes and a
	// residual-balance task opens. Any later "restore" produces a NEW subject
	// with a fresh, empty wallet (BS-6, BS-10).
	KindOrgDeleted EventKind = "org.deleted"

	// KindOrgMerged tombstones the FROM subject as MERGED_AWAY and records an
	// alias. It never rekeys a financial row (BS-9, BS-13).
	KindOrgMerged EventKind = "org.merged"
)

// AllEventKinds enumerates the closed set. It is the Go half of the pin against
// the schema's CHECK constraint: a kind declared here but refused by the
// column is an event core can never emit, and it would surface as a failed
// insert on a live org-lifecycle path rather than at review time.
func AllEventKinds() []EventKind {
	return []EventKind{
		KindOrgCreated,
		KindOrgRenamed,
		KindOrgArchived,
		KindOrgUnarchived,
		KindOrgDeleteRequested,
		KindOrgDeleteCancelled,
		KindOrgDeleted,
		KindOrgMerged,
	}
}

// Valid reports whether k is a known kind.
func (k EventKind) Valid() bool {
	for _, c := range AllEventKinds() {
		if c == k {
			return true
		}
	}
	return false
}

// subjectShape is A0 BS-2: an opaque, case-sensitive string of at most 64 bytes,
// validated at the ingress boundary and nowhere else parsed.
//
// It is enforced here as well as in the database because BS-3 forbids a numeric
// org id from ever reaching a financial row, and the translation from numeric id
// to public_id happens in core — so core is where a mistake would be made.
var subjectShape = regexp.MustCompile(`^org_[0-9a-f]{16}$`)

// ValidateSubject checks the BS-2 shape.
func ValidateSubject(id string) error {
	if !subjectShape.MatchString(id) {
		return fmt.Errorf("billingoutbox: %q is not a billing subject id; A0 BS-1 requires the "+
			"core organizations.public_id form org_<16 lowercase hex>, and BS-3 forbids a numeric "+
			"org id from appearing in a financial row", id)
	}
	return nil
}

// SubjectVersionField is the JSON key of the BS-11a ordering carrier. It is
// named rather than inlined so the column, the payload and the consumer's
// discard rule all refer to one string.
const SubjectVersionField = "subject_version"

// Event is one row of billing_outbox.
type Event struct {
	// EventID is the idempotency key component billing dedupes on, together with
	// (kind, billing_subject_id) — BS-16. Minted by core in the enqueueing
	// transaction so a redelivery carries the same value.
	EventID uuid.UUID

	Kind EventKind

	// BillingSubjectID is the subject whose state this fact changes. For
	// org.merged it is the FROM subject: BS-11a scopes the version to one
	// subject, and the merge is what changes THAT subject's state.
	BillingSubjectID string

	// SubjectVersion is monotone per subject and assigned at the moment the fact
	// becomes durable (BS-11a). Billing discards any event whose version does not
	// exceed the one it has recorded (BS-16a), which is what stops at-least-once
	// redelivery of an old org.created from resurrecting a deleted subject.
	SubjectVersion uint64

	Payload json.RawMessage

	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	CreatedAt     time.Time
	DispatchedAt  *time.Time
}

// Delivered reports whether the event has been acknowledged by billing.
func (e Event) Delivered() bool { return e.DispatchedAt != nil }

// EmitRequest is what a caller asks for. Fields carries the kind's own payload
// keys; the service adds subject_version and marshals, so there is exactly one
// place where the wire shape is produced.
//
// Callers use the typed constructors below rather than building this directly,
// so a misspelled payload key is a compile error rather than a field billing
// silently never sees.
type EmitRequest struct {
	Kind             EventKind
	BillingSubjectID string
	Fields           map[string]any
}

// Validate checks the request's shape before a version is allocated. Allocating
// first and failing after would burn a version number, leaving a permanent gap
// that looks to a consumer like a lost event.
func (r EmitRequest) Validate() error {
	if !r.Kind.Valid() {
		return fmt.Errorf("billingoutbox: unknown event kind %q; the set is closed (BS-16) "+
			"because BS-18 forbids a financial consumer from inferring a lifecycle fact", r.Kind)
	}
	if err := ValidateSubject(r.BillingSubjectID); err != nil {
		return err
	}
	if _, taken := r.Fields[SubjectVersionField]; taken {
		return fmt.Errorf("billingoutbox: %s is assigned by the allocator, not by the caller "+
			"(BS-11a); a caller-supplied version is not monotone", SubjectVersionField)
	}
	return nil
}

// ── Typed constructors, one per BS-16 row ───────────────────────────────────
//
// Each takes exactly the payload BS-16's table lists as the minimum. Anything
// billing needs that is missing here is a fact it cannot act on, and anything
// extra is a fact core has committed to keep producing.

// OrgCreated: provision the wallet (DISABLED) and set the subject ACTIVE.
func OrgCreated(subject string, createdAt time.Time, createdBy string, isPersonal bool) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgCreated,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"created_at":         createdAt.UTC(),
			"created_by":         createdBy,
			// is_personal matters to billing because a personal org is the D2
			// auto-provisioned wallet for a zero-org user, and its enrolment path
			// differs from a real organisation's.
			"is_personal": isPersonal,
		},
	}
}

// OrgRenamed: display metadata only. BS-16 is explicit that it never touches the
// key, and BS-13 makes that structural — there is no code path that rewrites a
// billing_subject_id on any financial row.
func OrgRenamed(subject, name, slug string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgRenamed,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"name":               name,
			"slug":               slug,
		},
	}
}

// OrgArchived: refuse new admissions, keep balances readable.
func OrgArchived(subject string, archivedAt time.Time, actor string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgArchived,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"archived_at":        archivedAt.UTC(),
			"actor":              actor,
		},
	}
}

// OrgUnarchived: back to ACTIVE.
func OrgUnarchived(subject, actor string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgUnarchived,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"actor":              actor,
		},
	}
}

// OrgDeleteRequested: PENDING_DELETE. Admissions AND deposits are refused, and
// balances stay readable. graceUntil is what makes the state reversible rather
// than terminal (BS-10).
func OrgDeleteRequested(subject string, requestedAt time.Time, actor string, graceUntil time.Time) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgDeleteRequested,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"requested_at":       requestedAt.UTC(),
			"actor":              actor,
			"grace_until":        graceUntil.UTC(),
		},
	}
}

// OrgDeleteCancelled: back to ACTIVE inside the grace window.
func OrgDeleteCancelled(subject, actor string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgDeleteCancelled,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"actor":              actor,
		},
	}
}

// OrgDeleted is TERMINAL. It freezes the wallet and opens a residual-balance
// task; it never cascade-deletes a financial row (BS-8).
func OrgDeleted(subject string, deletedAt time.Time, actor string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgDeleted,
		BillingSubjectID: subject,
		Fields: map[string]any{
			"billing_subject_id": subject,
			"deleted_at":         deletedAt.UTC(),
			"actor":              actor,
		},
	}
}

// OrgMerged records A absorbed into B.
//
// The event is emitted against the FROM subject, because that is the subject
// whose state changes (to MERGED_AWAY) and BS-11a scopes the version to one
// subject. The INTO subject gets its own events for its own changes; residual
// value and debt move as up to four explicitly audited ledger effects linked by
// one merge id (BS-9, ADR-0003 LG-28), never as a rekey.
func OrgMerged(fromSubject, intoSubject string, mergedAt time.Time, actor string) EmitRequest {
	return EmitRequest{
		Kind:             KindOrgMerged,
		BillingSubjectID: fromSubject,
		Fields: map[string]any{
			"from_subject_id": fromSubject,
			"into_subject_id": intoSubject,
			"merged_at":       mergedAt.UTC(),
			"actor":           actor,
		},
	}
}
