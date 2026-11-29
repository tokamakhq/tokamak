package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/organization"
)

// memOutbox is an in-memory authsync.Outbox + MemberFactOutbox. The
// dispatch "lock" is a mutex, like the advisory lock it stands for.
type memOutbox struct {
	mu     sync.Mutex
	lock   sync.Mutex
	events []authsync.Event
	// teamIDs is what OrgTeamIDs answers for any organization.
	teamIDs []uint
}

func (o *memOutbox) EnqueueID(_ context.Context, kind authsync.EventKind, payload any) (uint, error) {
	raw, _ := json.Marshal(payload)
	o.mu.Lock()
	defer o.mu.Unlock()
	id := uint(len(o.events) + 1)
	o.events = append(o.events, authsync.Event{ID: id, Kind: kind, Payload: raw, NextAttemptAt: time.Now(), CreatedAt: time.Now()})
	return id, nil
}
func (o *memOutbox) Enqueue(ctx context.Context, kind authsync.EventKind, payload any) error {
	_, err := o.EnqueueID(ctx, kind, payload)
	return err
}
func (o *memOutbox) ListPending(context.Context, int) ([]authsync.Event, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []authsync.Event
	for _, e := range o.events {
		if e.DispatchedAt == nil {
			out = append(out, e)
		}
	}
	return out, nil
}
func (o *memOutbox) MarkDispatched(_ context.Context, id uint, lastError string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	o.events[id-1].DispatchedAt, o.events[id-1].LastError = &now, lastError
	return nil
}
func (o *memOutbox) MarkRetry(_ context.Context, id uint, lastError string, next time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events[id-1].Attempts++
	o.events[id-1].NextAttemptAt, o.events[id-1].LastError = next, lastError
	return nil
}
func (o *memOutbox) WithDispatchLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	if !o.lock.TryLock() {
		return false, nil
	}
	defer o.lock.Unlock()
	return true, fn(ctx)
}
func (o *memOutbox) FactState(_ context.Context, id uint) (bool, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	e := o.events[id-1]
	return e.DispatchedAt != nil, e.LastError, nil
}
func (o *memOutbox) MemberFactStates(context.Context, uint, []uint) (map[uint]string, error) {
	return nil, nil
}
func (o *memOutbox) OrgTeamIDs(context.Context, uint) ([]uint, error) { return o.teamIDs, nil }
func (o *memOutbox) LatestMemberStateFact(context.Context, uint, uint, bool) (uint, error) {
	return 0, nil
}

// recordingSender records what it delivered; respond decides the answer.
type recordingSender struct {
	mu      sync.Mutex
	seen    []uint
	respond func(authsync.Event) error
}

func (s *recordingSender) Send(_ context.Context, e authsync.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, e.ID)
	if s.respond != nil {
		return s.respond(e)
	}
	return nil
}
func (s *recordingSender) sawFact(id uint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.seen {
		if x == id {
			return true
		}
	}
	return false
}

func newFactSync(sender authsync.Sender, bound time.Duration) (*MemberFactSync, *memOutbox) {
	ob := &memOutbox{}
	return NewMemberFactSync(ob, authsync.NewDispatcher(ob, sender), bound), ob
}

// Applied only after the sender delivered THIS fact (and the ones before it).
func TestAwaitAppliedReturnsAppliedOnlyAfterTheSenderSawTheFact(t *testing.T) {
	sender := &recordingSender{}
	ms, _ := newFactSync(sender, 30*time.Second)
	ctx := context.Background()
	if _, err := ms.RecordMemberRole(ctx, 1, 4, "member"); err != nil {
		t.Fatal(err)
	}
	id, err := ms.RecordMemberState(ctx, 1, 5, true)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ms.AwaitApplied(ctx, id)
	if err != nil || out.State != organization.FactApplied {
		t.Fatalf("outcome = %+v, %v; want applied", out, err)
	}
	if !sender.sawFact(id) || !sender.sawFact(id-1) {
		t.Fatalf("applied reported but the sender saw %v", sender.seen)
	}
}

// A state fact carries no role on the wire (D2).
func TestStateFactHasNoRoleOnTheWire(t *testing.T) {
	ms, ob := newFactSync(&recordingSender{}, time.Second)
	if _, err := ms.RecordMemberState(context.Background(), 1, 5, true); err != nil {
		t.Fatal(err)
	}
	if got := string(ob.events[0].Payload); got != `{"org_id":1,"user_id":5,"disabled":true}` {
		t.Fatalf("state fact payload = %s", got)
	}
}

// An auth that never acknowledges -> pending at the bound, fact still queued.
func TestAwaitAppliedIsPendingWhenAuthNeverAcknowledges(t *testing.T) {
	sender := &recordingSender{respond: func(authsync.Event) error { return errors.New("connection refused") }}
	ms, ob := newFactSync(sender, 300*time.Millisecond)
	id, _ := ms.RecordMemberRemoval(context.Background(), 1, 5)
	start := time.Now()
	out, err := ms.AwaitApplied(context.Background(), id)
	if err != nil || out.State != organization.FactPending {
		t.Fatalf("outcome = %+v, %v; want pending", out, err)
	}
	if took := time.Since(start); took > 300*time.Millisecond+time.Second {
		t.Fatalf("pending after %s, past the bound", took)
	}
	if d, _, _ := ob.FactState(context.Background(), id); d {
		t.Fatal("the pending fact left the queue; the dispatcher must still deliver it")
	}
}

// A backed-off UNRELATED head event cannot hold the request past the bound.
func TestAwaitAppliedBackedOffHeadDoesNotDelayPastTheBound(t *testing.T) {
	sender := &recordingSender{}
	ms, ob := newFactSync(sender, 300*time.Millisecond)
	ctx := context.Background()
	head, _ := ob.EnqueueID(ctx, authsync.KindOrgUpsert, authsync.OrgUpsertPayload{ID: 9})
	_ = ob.MarkRetry(ctx, head, "auth 503", time.Now().Add(10*time.Minute))
	id, _ := ms.RecordMemberState(ctx, 1, 5, true)
	start := time.Now()
	out, err := ms.AwaitApplied(ctx, id)
	if err != nil || out.State != organization.FactPending {
		t.Fatalf("outcome = %+v, %v; want pending (head-of-line order is kept)", out, err)
	}
	if took := time.Since(start); took > 300*time.Millisecond+time.Second {
		t.Fatalf("returned after %s, past the bound", took)
	}
	if sender.sawFact(id) {
		t.Fatal("the fact overtook the backed-off head event")
	}
}

// A refusal -> rejected with auth's code.
func TestAwaitAppliedReportsAuthsRefusalCode(t *testing.T) {
	sender := &recordingSender{respond: func(authsync.Event) error {
		return fmt.Errorf("%w: auth returned 409: %s", authsync.ErrPermanent,
			`{"code":"last_team_owner","error":"disabling this membership would leave a team without a healthy owner"}`)
	}}
	ms, _ := newFactSync(sender, 30*time.Second)
	id, _ := ms.RecordMemberState(context.Background(), 1, 5, true)
	out, err := ms.AwaitApplied(context.Background(), id)
	if err != nil || out.State != organization.FactRejected || out.Code != "last_team_owner" {
		t.Fatalf("outcome = %+v, %v; want rejected last_team_owner", out, err)
	}
}
