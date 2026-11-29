package billing

import (
	"testing"
)

func TestValidateSubjectID(t *testing.T) {
	good := []string{"org_0123456789abcdef", "org_ffffffffffffffff"}
	for _, id := range good {
		if err := ValidateSubjectID(id); err != nil {
			t.Errorf("ValidateSubjectID(%q) = %v", id, err)
		}
	}
	bad := []string{
		"", "org_", "org_0123456789abcde", "org_0123456789abcdef0",
		"ORG_0123456789abcdef",      // BS-2: case-sensitive, lowercase hex only
		"org_0123456789ABCDEF",      // uppercase hex is a different string
		"1", "42", "organization_1", // BS-3: a numeric org id is never a subject
		" org_0123456789abcdef",
		"org_0123456789abcdef ",
	}
	for _, id := range bad {
		if err := ValidateSubjectID(id); err == nil {
			t.Errorf("ValidateSubjectID(%q) should have failed", id)
		}
	}
}

// TestLifecycleTableIsBS11 walks the whole (from, to) matrix and asserts every
// cell against the ADR text. The table is transcribed here independently of the
// implementation's map, so a typo in either shows up as a disagreement rather
// than as two copies of the same mistake.
func TestLifecycleTableIsBS11(t *testing.T) {
	// want[from][eventKind] = should the transition be APPLIED?
	want := map[SubjectState]map[LifecycleEventKind]bool{
		SubjectAbsent: {
			EventOrgCreated:         true,
			EventOrgArchived:        false,
			EventOrgUnarchived:      false,
			EventOrgDeleteRequested: false,
			EventOrgDeleteCancelled: false,
			EventOrgDeleted:         true, // BS-11b tombstone
			EventOrgMerged:          true, // BS-11b tombstone
			EventOrgRenamed:         false,
		},
		SubjectActive: {
			EventOrgCreated:         true, // self
			EventOrgArchived:        true,
			EventOrgUnarchived:      true, // self
			EventOrgDeleteRequested: true,
			EventOrgDeleteCancelled: true,  // self
			EventOrgDeleted:         false, // must pass through PENDING_DELETE
			EventOrgMerged:          true,
			EventOrgRenamed:         true, // BS-11d
		},
		SubjectArchived: {
			EventOrgCreated:         false,
			EventOrgArchived:        false, // the "(same state)" column is the rename only
			EventOrgUnarchived:      true,  // the ONE event that restores ACTIVE from here
			EventOrgDeleteRequested: true,
			// A delete-cancellation for an ARCHIVED subject is out of order: the
			// cancel belongs to a PENDING_DELETE, and honouring it here would
			// silently UNARCHIVE the subject as a side effect of cancelling a
			// deletion nobody requested from this state.
			EventOrgDeleteCancelled: false,
			EventOrgDeleted:         false,
			EventOrgMerged:          true,
			EventOrgRenamed:         true,
		},
		SubjectPendingDelete: {
			// An org.created for a subject already requested for deletion is an
			// out-of-order create, not a re-assertion: refused, so the grace
			// window cannot be cancelled by a redelivered creation.
			EventOrgCreated:         false,
			EventOrgArchived:        false,
			EventOrgUnarchived:      true,
			EventOrgDeleteRequested: false,
			EventOrgDeleteCancelled: true,
			EventOrgDeleted:         true,
			EventOrgMerged:          false,
			EventOrgRenamed:         true,
		},
		// BS-11c: terminal. Only the state-preserving rename is legal.
		SubjectDeleted: {
			EventOrgCreated:         false,
			EventOrgArchived:        false,
			EventOrgUnarchived:      false,
			EventOrgDeleteRequested: false,
			EventOrgDeleteCancelled: false,
			EventOrgDeleted:         false,
			EventOrgMerged:          false,
			EventOrgRenamed:         true,
		},
		SubjectMergedAway: {
			EventOrgCreated:         false,
			EventOrgArchived:        false,
			EventOrgUnarchived:      false,
			EventOrgDeleteRequested: false,
			EventOrgDeleteCancelled: false,
			EventOrgDeleted:         false,
			EventOrgMerged:          false,
			EventOrgRenamed:         true,
		},
	}

	for from, row := range want {
		for kind, shouldApply := range row {
			// Version 5 against a recorded 1 always advances, so the version
			// guard never masks a table decision here.
			d := DecideLifecycle(from, 1, kind, 5, false)
			applied := d.Outcome == LifecycleApplied
			if applied != shouldApply {
				t.Errorf("%s + %s: outcome %s (reason %q), want applied=%v",
					orAbsent(from), kind, d.Outcome, d.Reason, shouldApply)
			}
		}
	}
}

// TestLifecycleVersionOrderingStopsResurrection is BS-11a, and it is the rule
// that makes the terminal states genuinely terminal under retry.
//
// At-least-once delivery makes a redelivered old org.created a CERTAINTY, not a
// risk, and the transition table alone cannot stop it: to a consumer that pruned
// its row the event looks like a legitimate `absent -> ACTIVE`, and to one
// processing out of order it looks like a legitimate `ARCHIVED -> ACTIVE`. Only
// the monotone version can refuse it.
func TestLifecycleVersionOrderingStopsResurrection(t *testing.T) {
	// A stale org.created arriving after the subject was deleted at version 9.
	d := DecideLifecycle(SubjectDeleted, 9, EventOrgCreated, 3, false)
	if d.Outcome != LifecycleStale {
		t.Fatalf("a stale org.created over DELETED = %s (%q), want stale", d.Outcome, d.Reason)
	}
	// Equal versions are also stale: BS-11a says the version must EXCEED the
	// recorded one, not merely match it.
	d = DecideLifecycle(SubjectActive, 9, EventOrgArchived, 9, false)
	if d.Outcome != LifecycleStale {
		t.Fatalf("an equal-version event = %s, want stale", d.Outcome)
	}
	// A fresh version against a terminal state is REFUSED (by the table), which
	// is a different outcome from stale and needs a different operator response.
	d = DecideLifecycle(SubjectDeleted, 9, EventOrgCreated, 10, false)
	if d.Outcome != LifecycleRefused {
		t.Fatalf("a fresh org.created over DELETED = %s, want refused", d.Outcome)
	}
}

// TestLifecycleDuplicateIsNotStale pins that the three non-applied outcomes are
// distinguishable. BS-16/BS-17 make the events at-least-once, so a duplicate is
// expected and benign; BS-11 makes a refusal something an operator must see. A
// single "ignored" outcome would bury one in the other.
func TestLifecycleDuplicateIsNotStale(t *testing.T) {
	d := DecideLifecycle(SubjectActive, 1, EventOrgArchived, 5, true)
	if d.Outcome != LifecycleDuplicate {
		t.Fatalf("an already-seen event = %s, want duplicate", d.Outcome)
	}
	if d.NextState != SubjectActive {
		t.Fatalf("a duplicate must not move the state, got %s", d.NextState)
	}
}

// TestBS11bTombstones pins delete-before-create AND merge-before-create.
//
// Both need it, not just delete. org.merged reorders ahead of org.created by
// exactly the same mechanism, and a merged-away subject silently created as
// ACTIVE is worse than a deleted one: it would accept deposits and admissions
// for an org whose balance has already moved to the surviving subject, so the
// same money would be spendable twice.
func TestBS11bTombstones(t *testing.T) {
	for _, kind := range []LifecycleEventKind{EventOrgDeleted, EventOrgMerged} {
		d := DecideLifecycle(SubjectAbsent, 0, kind, 1, false)
		if d.Outcome != LifecycleApplied {
			t.Fatalf("%s for an unknown subject = %s, want applied", kind, d.Outcome)
		}
		if !d.CreatesTombstone {
			t.Fatalf("%s for an unknown subject must create a tombstone", kind)
		}
		if !d.NextState.IsTerminal() {
			t.Fatalf("%s tombstone state = %s, want terminal", kind, d.NextState)
		}
	}
}

// TestRenameIsStatePreservingAndAdvancesVersion is BS-11d. Without it the
// table's "anything unlisted is refused" rule would reject org.renamed, which
// BS-16 requires billing to consume — the two rules would contradict each other.
//
// Version advancement matters as much as the permission: a rename that did not
// advance the version would be indistinguishable from a replay under BS-11a and
// would be dropped, leaving billing's display metadata permanently stale.
func TestRenameIsStatePreservingAndAdvancesVersion(t *testing.T) {
	for _, state := range AllSubjectStates() {
		d := DecideLifecycle(state, 1, EventOrgRenamed, 2, false)
		if d.Outcome != LifecycleApplied {
			t.Errorf("org.renamed from %s = %s, want applied", state, d.Outcome)
		}
		if d.NextState != state {
			t.Errorf("org.renamed from %s changed the state to %s", state, d.NextState)
		}
	}
	// A rename for a subject billing has never seen has nothing to preserve.
	if d := DecideLifecycle(SubjectAbsent, 0, EventOrgRenamed, 1, false); d.Outcome != LifecycleRefused {
		t.Fatalf("org.renamed for an unknown subject = %s, want refused", d.Outcome)
	}
	// A stale rename is still dropped.
	if d := DecideLifecycle(SubjectActive, 5, EventOrgRenamed, 5, false); d.Outcome != LifecycleStale {
		t.Fatalf("a stale rename = %s, want stale", d.Outcome)
	}
}

func TestUnknownEventKindIsRefused(t *testing.T) {
	d := DecideLifecycle(SubjectActive, 1, LifecycleEventKind("org.exploded"), 2, false)
	if d.Outcome != LifecycleRefused {
		t.Fatalf("an unknown kind = %s, want refused", d.Outcome)
	}
	if d.Reason == "" {
		t.Fatal("a refusal must carry a reason; BS-11 requires it to be recorded")
	}
}

// TestSubjectAdmissionProjection pins A0 §1.3's columns, including Q11's
// ratified answer that ARCHIVED refuses BOTH paid and free admission while still
// allowing deposits so the balance can be settled.
func TestSubjectAdmissionProjection(t *testing.T) {
	cases := []struct {
		state                          SubjectState
		paid, free, deposits, terminal bool
	}{
		{SubjectActive, true, true, true, false},
		{SubjectArchived, false, false, true, false},
		{SubjectPendingDelete, false, false, false, false},
		{SubjectDeleted, false, false, false, true},
		{SubjectMergedAway, false, false, false, true},
	}
	for _, tc := range cases {
		if got := tc.state.AdmitsPaid(); got != tc.paid {
			t.Errorf("%s AdmitsPaid = %v, want %v", tc.state, got, tc.paid)
		}
		if got := tc.state.AdmitsFree(); got != tc.free {
			t.Errorf("%s AdmitsFree = %v, want %v", tc.state, got, tc.free)
		}
		if got := tc.state.AdmitsDeposits(); got != tc.deposits {
			t.Errorf("%s AdmitsDeposits = %v, want %v", tc.state, got, tc.deposits)
		}
		if got := tc.state.IsTerminal(); got != tc.terminal {
			t.Errorf("%s IsTerminal = %v, want %v", tc.state, got, tc.terminal)
		}
	}
}

// TestAllLifecycleKindsHaveATarget pins that the event set and the target map
// cannot drift: a new BS-16 event with no target state would be refused by
// DecideLifecycle for the wrong reason ("unknown kind") and the omission would
// look like a policy decision.
func TestAllLifecycleKindsHaveATarget(t *testing.T) {
	for _, kind := range AllLifecycleEventKinds() {
		if _, _, known := TargetStateFor(kind); !known {
			t.Errorf("%s has no target state", kind)
		}
	}
}
