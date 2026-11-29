package requestprompt

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type fakeOrgs struct {
	mu    sync.Mutex
	on    bool
	err   error
	reads int
}

func (f *fakeOrgs) FeatureEnabled(context.Context, uint, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.on, f.err
}

type fakeStore struct {
	got chan []Capture

	// fail is read by the staging goroutine and set by the test, so it is
	// guarded: the goroutine is still running after the test receives from got.
	mu   sync.Mutex
	fail error
}

func (f *fakeStore) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

func (f *fakeStore) StagePrompts(_ context.Context, c []Capture) error {
	f.got <- c
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail
}

// The switch is read once per TTL on the request path, and a failed read is
// OFF and not remembered, so the next request asks again.
func TestEnabledCachesTheSwitchAndFailsClosed(t *testing.T) {
	orgs := &fakeOrgs{on: true}
	s := NewService(&fakeStore{got: make(chan []Capture, 1)}, orgs, zerolog.Nop())
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	first, second := s.Enabled(context.Background(), 7), s.Enabled(context.Background(), 7)
	if !first || !second || orgs.reads != 1 {
		t.Fatalf("reads = %d, want one cached read", orgs.reads)
	}
	now = now.Add(switchTTL + time.Second)
	orgs.on = false
	if s.Enabled(context.Background(), 7) {
		t.Fatal("an expired entry must be re-read")
	}
	orgs.err = errors.New("db down")
	now = now.Add(switchTTL + time.Second)
	first, second = s.Enabled(context.Background(), 7), s.Enabled(context.Background(), 7)
	if first || second || orgs.reads != 4 {
		t.Fatalf("a failed read must be OFF and uncached (reads=%d)", orgs.reads)
	}
	if s.Enabled(context.Background(), 0) {
		t.Fatal("no organization is never enabled")
	}
	var nilSvc *Service
	if nilSvc.Enabled(context.Background(), 7) || nilSvc.Available() {
		t.Fatal("a nil service stages nothing")
	}
	nilSvc.Stage([]Capture{{EventID: "x"}})
}

func TestStageWritesInTheBackground(t *testing.T) {
	store := &fakeStore{got: make(chan []Capture, 1)}
	s := NewService(store, &fakeOrgs{on: true}, zerolog.Nop())
	s.Stage([]Capture{{EventID: EventID("row", 0, "hi"), Prompt: "hi"}})
	select {
	case got := <-store.got:
		if len(got) != 1 || got[0].Prompt != "hi" {
			t.Fatalf("staged %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing staged")
	}
}

// The replay key is stable for one turn and distinct per session, position
// and text, and fits client_prompt_captures.event_id.
func TestEventID(t *testing.T) {
	a := EventID("row", 0, "hi")
	if len(a) != 64 || a != EventID("row", 0, "hi") {
		t.Fatalf("EventID = %q", a)
	}
	for _, other := range []string{EventID("row2", 0, "hi"), EventID("row", 1, "hi"), EventID("row", 0, "hi!")} {
		if other == a {
			t.Fatal("distinct turns must not share an event id")
		}
	}
}

// A turn already handed to a write is not written again: every request of a
// conversation carries its opening turn, and only new turns need a slot. A
// failed write is forgotten so the next request carrying the turn stages it.
func TestStageSkipsTurnsAlreadyStaged(t *testing.T) {
	store := &fakeStore{got: make(chan []Capture, 4)}
	store.setFail(errors.New("db down"))
	s := NewService(store, &fakeOrgs{on: true}, zerolog.Nop())
	first := Capture{EventID: EventID("row", 0, "open"), Prompt: "open"}
	s.Stage([]Capture{first})
	<-store.got
	waitIdle(t, s)
	store.setFail(nil)
	s.Stage([]Capture{first})
	if got := <-store.got; len(got) != 1 {
		t.Fatalf("a failed write must be retried, staged %+v", got)
	}
	waitIdle(t, s)
	latest := Capture{EventID: EventID("row", 2, "next"), Prompt: "next"}
	s.Stage([]Capture{first, latest})
	got := <-store.got
	if len(got) != 1 || got[0].Prompt != "next" {
		t.Fatalf("staged %+v, want only the new turn", got)
	}
	waitIdle(t, s)
	s.Stage([]Capture{first, latest})
	select {
	case got := <-store.got:
		t.Fatalf("nothing new, yet staged %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
}

func waitIdle(t *testing.T, s *Service) {
	t.Helper()
	for i := 0; i < 200 && len(s.slots) > 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if len(s.slots) > 0 {
		t.Fatal("staging write never finished")
	}
}
