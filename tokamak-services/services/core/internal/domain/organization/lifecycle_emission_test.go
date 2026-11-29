package organization

import (
	"context"
	"errors"
	"testing"
	"time"
)

// recordedFact is one lifecycle emission.
type recordedFact struct {
	Kind     string
	PublicID string
	Actor    string
	Name     string
	Slug     string
	Personal bool
}

// factEmitter records what the service emitted, and can fail on demand.
type factEmitter struct {
	facts []recordedFact
	err   error
}

func (e *factEmitter) OrgCreated(_ context.Context, publicID string, _ time.Time, createdBy string, isPersonal bool) error {
	if e.err != nil {
		return e.err
	}
	e.facts = append(e.facts, recordedFact{
		Kind: "org.created", PublicID: publicID, Actor: createdBy, Personal: isPersonal,
	})
	return nil
}

func (e *factEmitter) OrgRenamed(_ context.Context, publicID, name, slug string) error {
	if e.err != nil {
		return e.err
	}
	e.facts = append(e.facts, recordedFact{
		Kind: "org.renamed", PublicID: publicID, Name: name, Slug: slug,
	})
	return nil
}

func (e *factEmitter) OrgArchived(_ context.Context, publicID string, _ time.Time, actor string) error {
	if e.err != nil {
		return e.err
	}
	e.facts = append(e.facts, recordedFact{Kind: "org.archived", PublicID: publicID, Actor: actor})
	return nil
}

func (e *factEmitter) OrgUnarchived(_ context.Context, publicID, actor string) error {
	if e.err != nil {
		return e.err
	}
	e.facts = append(e.facts, recordedFact{Kind: "org.unarchived", PublicID: publicID, Actor: actor})
	return nil
}

// txUnitOfWork models the real transaction boundary: it runs fn and, when fn
// returns an error, invokes the registered rollback so the test can assert that
// the store write did NOT survive.
//
// Modelling the rollback rather than just propagating the error is the point.
// "Emission failed and the call returned an error" is not the property that
// matters; "emission failed and the org change did not happen" is.
type txUnitOfWork struct {
	rollback func()
	entered  int
}

func (u *txUnitOfWork) Within(ctx context.Context, fn func(context.Context) error) error {
	u.entered++
	if err := fn(ctx); err != nil {
		if u.rollback != nil {
			u.rollback()
		}
		return err
	}
	return nil
}

// TestLifecycleEmission_AccompaniesEveryOrgWrite covers the four facts core can
// currently produce, and the actor attribution on each.
func TestLifecycleEmission_AccompaniesEveryOrgWrite(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, nil)
	emitter := &factEmitter{}
	uow := &txUnitOfWork{}
	svc.SetBillingLifecycle(emitter, uow)

	ctx := WithActor(context.Background(), "user_42")

	org, err := svc.CreateOrganization(ctx, "Acme", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if _, err := svc.UpdateOrganization(ctx, org.ID, "Acme Corp"); err != nil {
		t.Fatalf("UpdateOrganization: %v", err)
	}
	if _, err := svc.ArchiveOrganization(ctx, org.ID); err != nil {
		t.Fatalf("ArchiveOrganization: %v", err)
	}
	if _, err := svc.UnarchiveOrganization(ctx, org.ID); err != nil {
		t.Fatalf("UnarchiveOrganization: %v", err)
	}

	want := []string{"org.created", "org.renamed", "org.archived", "org.unarchived"}
	if len(emitter.facts) != len(want) {
		t.Fatalf("emitted %d facts, want %d: %+v", len(emitter.facts), len(want), emitter.facts)
	}
	for i, kind := range want {
		got := emitter.facts[i]
		if got.Kind != kind {
			t.Errorf("fact %d: kind = %q, want %q", i, got.Kind, kind)
		}
		if got.PublicID != org.PublicID {
			t.Errorf("fact %d (%s): public_id = %q, want %q", i, kind, got.PublicID, org.PublicID)
		}
	}

	// A0 BS-16 lists actor / created_by as minimum payload fields, so an
	// unattributed lifecycle change is one billing cannot audit.
	if emitter.facts[0].Actor != "user_42" {
		t.Errorf("org.created actor = %q, want user_42", emitter.facts[0].Actor)
	}
	if emitter.facts[2].Actor != "user_42" {
		t.Errorf("org.archived actor = %q, want user_42", emitter.facts[2].Actor)
	}
	if emitter.facts[1].Name != "Acme Corp" {
		t.Errorf("org.renamed carries the NEW name; got %q", emitter.facts[1].Name)
	}
	if emitter.facts[0].Personal {
		t.Error("the admin/self-serve creation path is not a personal org")
	}

	if uow.entered != 4 {
		t.Errorf("every lifecycle write must run in a transaction; entered %d times", uow.entered)
	}
}

// TestLifecycleEmission_UnattributedIsVisibleNotBlank. An untagged context is a
// real state — a migration, a background repair, a system bootstrap — and
// recording it as "" would make it indistinguishable from a field nobody
// populated.
func TestLifecycleEmission_UnattributedIsVisibleNotBlank(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, nil)
	emitter := &factEmitter{}
	svc.SetBillingLifecycle(emitter, &txUnitOfWork{})

	if _, err := svc.CreateOrganization(context.Background(), "No Actor", "", ""); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if got := emitter.facts[0].Actor; got != ActorUnknown {
		t.Errorf("actor = %q, want %q — a change nobody can be held to is not the same as a "+
			"field nobody set", got, ActorUnknown)
	}
}

// TestLifecycleEmission_FailureRollsBackTheOrgWrite is the reason the emission
// is inside the transaction at all.
//
// Best-effort emission would leave core holding an org state billing will never
// learn, with no journal to recover it from — a permanent, silent divergence. A
// failed rename is visible, retryable, and costs one error message.
func TestLifecycleEmission_FailureRollsBackTheOrgWrite(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, nil)

	// A first org, created while emission works, so there is something to rename.
	working := &factEmitter{}
	svc.SetBillingLifecycle(working, &txUnitOfWork{})
	org, err := svc.CreateOrganization(context.Background(), "Acme", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}

	// Now emission fails. The unit of work restores the pre-call name, modelling
	// the rollback a real transaction performs.
	before := store.orgs[org.ID].Name
	failing := &factEmitter{err: errors.New("outbox insert failed")}
	uow := &txUnitOfWork{rollback: func() { store.orgs[org.ID].Name = before }}
	svc.SetBillingLifecycle(failing, uow)

	if _, err := svc.UpdateOrganization(context.Background(), org.ID, "Renamed"); err == nil {
		t.Fatal("a failed lifecycle emission must fail the org write, not be swallowed")
	}
	if got := store.orgs[org.ID].Name; got != before {
		t.Errorf("the org write must not survive a failed emission; name = %q, want %q", got, before)
	}
}

// TestSetBillingLifecycle_RefusesAnEmitterWithoutATransaction. An emitter with no
// transaction boundary would append lifecycle facts that can commit
// independently of their cause — the exact failure the outbox pattern exists to
// prevent — so installing half the pair installs neither.
func TestSetBillingLifecycle_RefusesAnEmitterWithoutATransaction(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, nil)
	emitter := &factEmitter{}

	svc.SetBillingLifecycle(emitter, nil)
	if _, err := svc.CreateOrganization(context.Background(), "Acme", "", ""); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	if len(emitter.facts) != 0 {
		t.Error("an emitter installed without a unit of work must not emit")
	}

	svc2 := NewService(newFakeStore(), nil)
	svc2.SetBillingLifecycle(nil, &txUnitOfWork{})
	if _, err := svc2.CreateOrganization(context.Background(), "Acme", "", ""); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
}

// TestLifecycleEmission_IsOptional keeps every environment that has not
// installed the billing outbox working unchanged.
func TestLifecycleEmission_IsOptional(t *testing.T) {
	store := newFakeStore()
	svc := NewService(store, nil)

	org, err := svc.CreateOrganization(context.Background(), "Acme", "", "")
	if err != nil {
		t.Fatalf("CreateOrganization with no emitter installed: %v", err)
	}
	if _, err := svc.UpdateOrganization(context.Background(), org.ID, "Acme Corp"); err != nil {
		t.Fatalf("UpdateOrganization with no emitter installed: %v", err)
	}
	if _, err := svc.ArchiveOrganization(context.Background(), org.ID); err != nil {
		t.Fatalf("ArchiveOrganization with no emitter installed: %v", err)
	}
}
