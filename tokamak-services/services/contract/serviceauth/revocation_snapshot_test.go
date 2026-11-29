package serviceauth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// A clock the tests move by hand, so staleness is asserted rather than waited
// for. Every test below would otherwise be a sleep.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestSnapshot(t *testing.T, clock *fakeClock, load func(context.Context) ([]string, error)) *SnapshotRevocation {
	t.Helper()
	s, err := NewSnapshotRevocation(context.Background(), SnapshotRevocationConfig{
		Load:       load,
		Refresh:    time.Second,
		StaleAfter: 10 * time.Second,
		now:        clock.now,
	})
	if err != nil {
		t.Fatalf("NewSnapshotRevocation: %v", err)
	}
	return s
}

// The whole point of the type: a jti in the store is refused, one that is not
// is admitted, and neither answer costs a round trip.
func TestSnapshotAnswersFromTheLoadedSet(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := newTestSnapshot(t, clock, func(context.Context) ([]string, error) {
		return []string{"revoked-jti"}, nil
	})

	if revoked, err := s.IsRevoked("revoked-jti"); err != nil || !revoked {
		t.Fatalf("revoked jti: got (%v, %v), want (true, nil)", revoked, err)
	}
	if revoked, err := s.IsRevoked("some-other-jti"); err != nil || revoked {
		t.Fatalf("live jti: got (%v, %v), want (false, nil)", revoked, err)
	}
}

// A process that has never read the set cannot tell an empty set from an
// unreachable one, so it must not start. This is the assertion that stops the
// type from silently degrading to the permissive behaviour it replaces.
func TestFirstLoadFailureRefusesToStart(t *testing.T) {
	_, err := NewSnapshotRevocation(context.Background(), SnapshotRevocationConfig{
		Load: func(context.Context) ([]string, error) { return nil, errors.New("database is down") },
	})
	if err == nil {
		t.Fatal("a failed initial load must refuse to construct the checker")
	}
}

// Sustained refresh failure must stop admitting tokens, and the error has to be
// the one pkgdelegation's verifier recognizes as "unavailable" so it fails
// closed rather than surfacing a 500.
func TestStaleSnapshotFailsClosed(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	var fail bool
	var mu sync.Mutex
	s := newTestSnapshot(t, clock, func(context.Context) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return nil, errors.New("database is down")
		}
		return nil, nil
	})

	if _, err := s.IsRevoked("j1"); err != nil {
		t.Fatalf("fresh snapshot: %v", err)
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	// Refreshes are now failing; move past the staleness bound without any
	// succeeding.
	clock.advance(11 * time.Second)
	_ = s.reload(context.Background())

	revoked, err := s.IsRevoked("j1")
	if err == nil {
		t.Fatal("a stale snapshot must not answer 'not revoked'")
	}
	if revoked {
		t.Fatal("the boolean must stay false; the error is what carries the refusal")
	}
	if !errors.Is(err, pkgdelegation.ErrRevocationUnavailable) {
		t.Fatalf("error must wrap ErrRevocationUnavailable so the verifier fails closed, got %v", err)
	}
}

// A revoked jti does not become un-revoked, so a positive answer stays valid
// even when the snapshot has gone stale. Returning an error here instead would
// turn a store outage into an outage that also ADMITS nothing while forgetting
// what it already knew — strictly worse than answering.
func TestStaleSnapshotStillReportsKnownRevocations(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := newTestSnapshot(t, clock, func(context.Context) ([]string, error) {
		return []string{"revoked-jti"}, nil
	})
	clock.advance(time.Hour)

	if revoked, err := s.IsRevoked("revoked-jti"); err != nil || !revoked {
		t.Fatalf("stale snapshot, known revocation: got (%v, %v), want (true, nil)", revoked, err)
	}
}

// An empty jti is not "a token that happens not to be revoked" — it is a
// credential with no kill switch, and admitting it defeats the mechanism.
func TestEmptyJTIIsRefused(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	s := newTestSnapshot(t, clock, func(context.Context) ([]string, error) { return nil, nil })
	if _, err := s.IsRevoked(""); err == nil {
		t.Fatal("an empty jti must be refused")
	}
}

// A refresh that fails and then succeeds must clear the staleness, so a blip
// does not need a restart.
func TestRecoveryClearsStaleness(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	var fail bool
	var mu sync.Mutex
	s := newTestSnapshot(t, clock, func(context.Context) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			return nil, errors.New("down")
		}
		return []string{"r1"}, nil
	})

	mu.Lock()
	fail = true
	mu.Unlock()
	clock.advance(11 * time.Second)
	_ = s.reload(context.Background())
	if _, err := s.IsRevoked("live"); err == nil {
		t.Fatal("expected the snapshot to be stale")
	}

	mu.Lock()
	fail = false
	mu.Unlock()
	if err := s.reload(context.Background()); err != nil {
		t.Fatalf("recovery reload: %v", err)
	}
	if _, err := s.IsRevoked("live"); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
	if revoked, _ := s.IsRevoked("r1"); !revoked {
		t.Fatal("the recovered snapshot must carry the reloaded set")
	}
	if !s.Healthy() {
		t.Fatal("Healthy must report true once a refresh has succeeded")
	}
}

// StaleAfter <= Refresh would declare the snapshot stale before the first
// refresh could run, which is a configuration that can only ever fail closed.
func TestRefreshMustBeShorterThanStaleness(t *testing.T) {
	_, err := NewSnapshotRevocation(context.Background(), SnapshotRevocationConfig{
		Load:       func(context.Context) ([]string, error) { return nil, nil },
		Refresh:    30 * time.Second,
		StaleAfter: 10 * time.Second,
	})
	if err == nil {
		t.Fatal("StaleAfter <= Refresh must be rejected at construction")
	}
}

// The background refresher must pick up a change without anyone calling reload.
func TestStartRefreshesInBackground(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	var mu sync.Mutex
	set := []string{}
	s, err := NewSnapshotRevocation(context.Background(), SnapshotRevocationConfig{
		Load: func(context.Context) ([]string, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), set...), nil
		},
		Refresh:    5 * time.Millisecond,
		StaleAfter: time.Hour,
		now:        clock.now,
	})
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	s.Start()
	defer s.Close()

	mu.Lock()
	set = []string{"added-later"}
	mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if revoked, _ := s.IsRevoked("added-later"); revoked {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("background refresh did not pick up the new revocation")
}
