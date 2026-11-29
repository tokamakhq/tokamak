package billing

import (
	"context"
	"errors"
	"testing"
)

// stubStore implements just enough of Store for the lifecycle handler. The rest
// of the interface panics on purpose: a lifecycle test that silently exercised a
// money path would be testing the wrong thing.
type stubStore struct {
	Store
	events   []LifecycleEvent
	decision LifecycleDecision
	err      error
}

func (s *stubStore) ApplyLifecycleEvent(_ context.Context, ev LifecycleEvent) (LifecycleDecision, error) {
	s.events = append(s.events, ev)
	return s.decision, s.err
}

// TestLifecycleHandlerValidatesTheSubjectAtTheBoundary pins BS-2: a subject id
// billing does not recognise is a payer it cannot attribute money to, so the
// event is refused before it reaches the store.
func TestLifecycleHandlerValidatesTheSubjectAtTheBoundary(t *testing.T) {
	store := &stubStore{decision: LifecycleDecision{Outcome: LifecycleApplied}}
	h := StoreLifecycleHandler{Store: store}

	d, err := h.HandleEvent(context.Background(), LifecycleEvent{
		Kind: EventOrgCreated, SubjectID: "42", EventID: "e1", SubjectVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != LifecycleRefused {
		t.Fatalf("a numeric subject id = %s, want refused (BS-2/BS-3)", d.Outcome)
	}
	if len(store.events) != 0 {
		t.Fatal("a malformed subject must not reach the store")
	}
}

// TestLifecycleHandlerRefusesASelfMerge pins LG-28b's one remaining refusal. A
// merge carrying BOTH value and debt is legal — an earlier ADR draft wrongly
// forbade it, which left exactly the wallets most likely to need merging
// permanently unmergeable — but a subject cannot be merged into itself.
func TestLifecycleHandlerRefusesASelfMerge(t *testing.T) {
	store := &stubStore{decision: LifecycleDecision{Outcome: LifecycleApplied}}
	h := StoreLifecycleHandler{Store: store}
	const subject = "org_0000000000000001"

	d, err := h.HandleEvent(context.Background(), LifecycleEvent{
		Kind: EventOrgMerged, SubjectID: subject, IntoSubjectID: subject,
		EventID: "e1", SubjectVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != LifecycleRefused {
		t.Fatalf("a self-merge = %s, want refused", d.Outcome)
	}
	if len(store.events) != 0 {
		t.Fatal("a self-merge must not reach the store")
	}

	// A merge into a DIFFERENT subject passes the boundary check.
	if _, err := h.HandleEvent(context.Background(), LifecycleEvent{
		Kind: EventOrgMerged, SubjectID: subject, IntoSubjectID: "org_0000000000000002",
		EventID: "e2", SubjectVersion: 2,
	}); err != nil {
		t.Fatal(err)
	}
	if len(store.events) != 1 {
		t.Fatalf("%d events reached the store, want 1", len(store.events))
	}
}

// TestLifecycleHandlerRefusesAMergeWithNoTarget pins that org.merged without a
// well-formed destination is refused rather than applied with a blank target —
// BS-9 needs the surviving subject to record where the residual value went.
func TestLifecycleHandlerRefusesAMergeWithNoTarget(t *testing.T) {
	store := &stubStore{decision: LifecycleDecision{Outcome: LifecycleApplied}}
	h := StoreLifecycleHandler{Store: store}
	d, err := h.HandleEvent(context.Background(), LifecycleEvent{
		Kind: EventOrgMerged, SubjectID: "org_0000000000000001",
		EventID: "e1", SubjectVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.Outcome != LifecycleRefused {
		t.Fatalf("a merge with no target = %s, want refused", d.Outcome)
	}
}

// TestDrainLifecycleDoesNotSwallowAHandlerError is BS-17: the facts are
// at-least-once, so a fact billing failed to apply has to be RETRIED, not
// acknowledged. A drain that swallowed the error would silently lose it.
func TestDrainLifecycleDoesNotSwallowAHandlerError(t *testing.T) {
	boom := errors.New("store unavailable")
	src := &fakeSource{events: []LifecycleEvent{{
		Kind: EventOrgCreated, SubjectID: "org_0000000000000001", EventID: "e1", SubjectVersion: 1,
	}}}
	handler := StoreLifecycleHandler{Store: &stubStore{err: boom}}
	if _, err := DrainLifecycle(context.Background(), src, handler); !errors.Is(err, boom) {
		t.Fatalf("DrainLifecycle = %v, want the handler's error", err)
	}
}

// TestNoopSourceProducesNothing pins the stub's contract. It is the source wired
// until A0 Q5 lands, and its whole job is to produce nothing while being visible.
func TestNoopSourceProducesNothing(t *testing.T) {
	src := NoopLifecycleSource{}
	if src.Name() == "" {
		t.Fatal("the stub must name itself so an operator can tell it from a quiet outbox")
	}
	n, err := DrainLifecycle(context.Background(), src,
		StoreLifecycleHandler{Store: &stubStore{}})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("the stub delivered %d events", n)
	}
}

type fakeSource struct{ events []LifecycleEvent }

func (fakeSource) Name() string { return "fake" }

func (f *fakeSource) Drain(ctx context.Context, handle func(context.Context, LifecycleEvent) error) (int, error) {
	for i, ev := range f.events {
		if err := handle(ctx, ev); err != nil {
			return i, err
		}
	}
	return len(f.events), nil
}
