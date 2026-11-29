package organization

import (
	"context"
	"errors"
	"testing"
)

// lifecycleEvent is one emitted fact, recorded in order.
type lifecycleEvent struct {
	kind  string
	from  string // billing subject of the (only, or absorbed) org
	into  string // merge survivor, empty otherwise
	actor string
}

type fakeLifecycle struct {
	events []lifecycleEvent
	err    error
}

func (f *fakeLifecycle) OrgArchived(_ context.Context, org *Organization, actor string) error {
	return f.record("org.archived", org.PublicID, "", actor)
}

func (f *fakeLifecycle) OrgUnarchived(_ context.Context, org *Organization, actor string) error {
	return f.record("org.unarchived", org.PublicID, "", actor)
}

func (f *fakeLifecycle) OrgDeleted(_ context.Context, org *Organization, actor string) error {
	return f.record("org.deleted", org.PublicID, "", actor)
}

func (f *fakeLifecycle) OrgMerged(_ context.Context, from, into *Organization, actor string) error {
	return f.record("org.merged", from.PublicID, into.PublicID, actor)
}

func (f *fakeLifecycle) record(kind, from, into, actor string) error {
	if f.err != nil {
		return f.err
	}
	f.events = append(f.events, lifecycleEvent{kind: kind, from: from, into: into, actor: actor})
	return nil
}

func newLifecycleTestService() (*Service, *fakeStore, *fakeSync, *fakeLifecycle) {
	svc, store, sync := newTestService()
	lifecycle := &fakeLifecycle{}
	svc.SetOrgLifecycle(lifecycle)
	return svc, store, sync, lifecycle
}

// TestArchiveEmitsTheArchivedLifecycleFact is the core of Q5: archiving an org
// must produce an EXPLICIT org.archived fact, not only the org.upsert snapshot
// whose archived_at a consumer would have to diff to notice.
func TestArchiveEmitsTheArchivedLifecycleFact(t *testing.T) {
	svc, store, sync, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("ArchiveOrganization: %v", err)
	}
	if len(lifecycle.events) != 1 || lifecycle.events[0].kind != "org.archived" {
		t.Fatalf("lifecycle events = %+v, want one org.archived", lifecycle.events)
	}
	if lifecycle.events[0].from != "org_00000000000000a7" {
		t.Errorf("billing subject = %q, want the org public_id", lifecycle.events[0].from)
	}
	// The snapshot still goes out: auth's switcher reads the mirror row, and
	// dropping the upsert to "replace" it with the fact would break it.
	if sync.orgs != 1 {
		t.Errorf("org.upsert emitted %d times, want 1 alongside the fact", sync.orgs)
	}
}

func TestUnarchiveEmitsTheUnarchivedLifecycleFact(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("ArchiveOrganization: %v", err)
	}
	if _, err := svc.UnarchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("UnarchiveOrganization: %v", err)
	}
	got := []string{}
	for _, e := range lifecycle.events {
		got = append(got, e.kind)
	}
	if len(got) != 2 || got[0] != "org.archived" || got[1] != "org.unarchived" {
		t.Fatalf("lifecycle events = %v, want [org.archived org.unarchived]", got)
	}
}

// TestNoOpArchiveEmitsNothing: archiving an already-archived org changes
// nothing, so it must not emit a fresh fact.
//
// A no-op emission would carry a NEW version and a NEW occurred_at, which a
// consumer records as a second, later transition that never happened — and
// under BS-11a the higher version makes it un-ignorable.
func TestNoOpArchiveEmitsNothing(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("first archive: %v", err)
	}
	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("second archive: %v", err)
	}
	if len(lifecycle.events) != 1 {
		t.Fatalf("lifecycle events = %+v, want exactly one org.archived", lifecycle.events)
	}
}

// TestNoOpUnarchiveEmitsNothing is the same guard on the reverse direction.
func TestNoOpUnarchiveEmitsNothing(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if _, err := svc.UnarchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("unarchive of a live org: %v", err)
	}
	if len(lifecycle.events) != 0 {
		t.Fatalf("lifecycle events = %+v, want none for a no-op unarchive", lifecycle.events)
	}
}

// TestEmittedFactFollowsTheReReadStateNotTheArgument: setArchived holds no
// transaction and takes no row lock, so a concurrent request can flip the row
// between the UPDATE and the re-read. The fact must describe what is ACTUALLY
// true, not what this call intended — otherwise a lost race publishes a
// transition that did not happen.
func TestEmittedFactFollowsTheReReadStateNotTheArgument(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}
	// Simulate the interleaving: this call asks to archive, but by the time the
	// row is re-read a concurrent unarchive has already won.
	store.afterSetArchived = func() {
		store.orgs[7].ArchivedAt = nil
	}

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("ArchiveOrganization: %v", err)
	}
	// The row ended up NOT archived, and it started NOT archived, so no
	// transition occurred and nothing may be emitted.
	if len(lifecycle.events) != 0 {
		t.Fatalf("lifecycle events = %+v, want none — the row never changed state", lifecycle.events)
	}
}

// TestArchiveRefusalEmitsNothing: the default org cannot be archived, and a
// refused transition must not emit a fact. BS-11 wants refusals recorded, not
// converted into events.
func TestArchiveRefusalEmitsNothing(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[1] = &Organization{ID: 1, PublicID: "org_0000000000000001", Name: "Tokamak", IsDefault: true}

	if _, err := svc.ArchiveOrganization(context.Background(), 1); err == nil {
		t.Fatal("expected the default org to be unarchivable")
	}
	if len(lifecycle.events) != 0 {
		t.Fatalf("refused archive emitted %+v", lifecycle.events)
	}
}

// TestLifecycleEmissionFailureFailsTheOperation: the fact and the state change
// must not diverge. In production both are outbox rows in the caller's
// transaction, so an enqueue error has to surface rather than leave the row
// archived with no fact emitted.
func TestLifecycleEmissionFailureFailsTheOperation(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}
	lifecycle.err = errors.New("outbox unavailable")

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err == nil {
		t.Fatal("expected the archive to fail when the lifecycle fact cannot be enqueued")
	}
}

// TestArchiveWithoutLifecycleWiringStillWorks: the port is optional (tests,
// single-store setups), and an unwired emitter must not break archival.
func TestArchiveWithoutLifecycleWiringStillWorks(t *testing.T) {
	svc, store, _ := newTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if _, err := svc.ArchiveOrganization(context.Background(), 7); err != nil {
		t.Fatalf("ArchiveOrganization with no lifecycle emitter: %v", err)
	}
	if store.orgs[7].ArchivedAt == nil {
		t.Fatal("org should still be archived")
	}
}

// TestRecordOrganizationDeletedEmitsTheTerminalFact exercises the seam a
// future org-deletion flow must call. It emits and does not delete — core has
// no org-deletion path, and the seam exists so that when one lands the fact
// cannot be forgotten.
func TestRecordOrganizationDeletedEmitsTheTerminalFact(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if err := svc.RecordOrganizationDeleted(context.Background(), 7, "usr_42"); err != nil {
		t.Fatalf("RecordOrganizationDeleted: %v", err)
	}
	if len(lifecycle.events) != 1 || lifecycle.events[0].kind != "org.deleted" {
		t.Fatalf("lifecycle events = %+v, want one org.deleted", lifecycle.events)
	}
	if lifecycle.events[0].actor != "usr_42" {
		t.Errorf("actor = %q, want usr_42", lifecycle.events[0].actor)
	}
	if store.orgs[7] == nil {
		t.Error("the seam must not delete the row — core has no deletion path for it to be atomic with")
	}
}

func TestRecordOrganizationDeletedRejectsAnUnknownOrg(t *testing.T) {
	svc, _, _, lifecycle := newLifecycleTestService()
	if err := svc.RecordOrganizationDeleted(context.Background(), 999, "usr_1"); err == nil {
		t.Fatal("expected a not-found error")
	}
	if len(lifecycle.events) != 0 {
		t.Fatalf("emitted a fact for a nonexistent org: %+v", lifecycle.events)
	}
}

// TestRecordOrganizationMergedNamesBothSides: the direction is not inferable,
// so both subjects travel and the loser is `from` (BS-9).
func TestRecordOrganizationMergedNamesBothSides(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Absorbed"}
	store.orgs[8] = &Organization{ID: 8, PublicID: "org_00000000000000a8", Name: "Survivor"}

	if err := svc.RecordOrganizationMerged(context.Background(), 7, 8, "usr_42"); err != nil {
		t.Fatalf("RecordOrganizationMerged: %v", err)
	}
	if len(lifecycle.events) != 1 {
		t.Fatalf("lifecycle events = %+v, want one", lifecycle.events)
	}
	got := lifecycle.events[0]
	if got.kind != "org.merged" || got.from != "org_00000000000000a7" || got.into != "org_00000000000000a8" {
		t.Errorf("merge fact = %+v, want from=…a7 into=…a8", got)
	}
}

func TestRecordOrganizationMergedRefusesASelfMerge(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if err := svc.RecordOrganizationMerged(context.Background(), 7, 7, "usr_1"); err == nil {
		t.Fatal("expected a self-merge to be refused")
	}
	if len(lifecycle.events) != 0 {
		t.Fatalf("emitted a self-merge: %+v", lifecycle.events)
	}
}

func TestRecordOrganizationMergedRejectsAnUnknownSurvivor(t *testing.T) {
	svc, store, _, lifecycle := newLifecycleTestService()
	store.orgs[7] = &Organization{ID: 7, PublicID: "org_00000000000000a7", Name: "Acme"}

	if err := svc.RecordOrganizationMerged(context.Background(), 7, 999, "usr_1"); err == nil {
		t.Fatal("expected a not-found error for the survivor")
	}
	if len(lifecycle.events) != 0 {
		t.Fatalf("emitted a merge into a nonexistent org: %+v", lifecycle.events)
	}
}
