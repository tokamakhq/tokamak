package shedlock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	billingdatabase "tokamak/billing/internal/infrastructure/database"
	"tokamak/contract/dbutil"
)

const testDBEnv = "TOKAMAK_BILLING_TEST_DB_DSN"

func newTestLock(t *testing.T, owner string) (*Lock, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv(testDBEnv)
	if dsn == "" {
		t.Skip(testDBEnv + " not set; skipping the DB-backed lease test")
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	schema := "billing_lock_" + hex.EncodeToString(raw)
	ctx := context.Background()
	if err := billingdatabase.RunMigrations(ctx, billingdatabase.Config{DSN: dsn, Schema: schema}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	bound, berr := dbutil.WithSearchPath(dsn, schema)
	if berr != nil {
		t.Fatal(berr)
	}
	pool, err := pgxpool.New(ctx, bound)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		clean, cerr := pgxpool.New(context.Background(), dsn)
		if cerr != nil {
			return
		}
		defer clean.Close()
		_, _ = clean.Exec(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
	})
	l, err := New(pool, owner)
	if err != nil {
		t.Fatal(err)
	}
	return l, pool
}

var lockNow = time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)

// TestOnlyOneHolderAtATime is the property the whole file exists for.
//
// These jobs contact a payment provider, so two replicas running one sweep is
// twice the provider calls and two chances to race on a deposit row. Losing the
// lease must be a plain `false` rather than an error, because on an N-replica
// deployment N-1 replicas lose it every tick — a caller that logged that as an
// error would page on normal operation.
func TestOnlyOneHolderAtATime(t *testing.T) {
	a, pool := newTestLock(t, "replica-a")
	b, err := New(pool, "replica-b")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	got, err := a.Acquire(ctx, "job", time.Minute, lockNow)
	if err != nil || !got {
		t.Fatalf("first acquire = (%v, %v), want (true, nil)", got, err)
	}
	got, err = b.Acquire(ctx, "job", time.Minute, lockNow)
	if err != nil {
		t.Fatalf("a contended acquire must not error: %v", err)
	}
	if got {
		t.Fatal("two replicas hold the same lease")
	}
	// A different job name is a different lease.
	got, err = b.Acquire(ctx, "other-job", time.Minute, lockNow)
	if err != nil || !got {
		t.Fatalf("a different lease must be available: (%v, %v)", got, err)
	}
}

// TestExpiredLeaseIsReclaimable is the crash-recovery half of `atMostFor`.
//
// A pod that dies holding a lease releases it when the lease expires rather than
// when someone notices. Without this, one crash takes a background job out of
// service until a human intervenes.
func TestExpiredLeaseIsReclaimable(t *testing.T) {
	a, pool := newTestLock(t, "doomed")
	b, _ := New(pool, "survivor")
	ctx := context.Background()

	if got, _ := a.Acquire(ctx, "job", 30*time.Second, lockNow); !got {
		t.Fatal("first acquire failed")
	}
	// Still held one second before expiry.
	if got, _ := b.Acquire(ctx, "job", time.Minute, lockNow.Add(29*time.Second)); got {
		t.Fatal("a live lease was stolen")
	}
	// Reclaimable at expiry. The predicate is `lock_until <= now`, so the exact
	// boundary belongs to the reclaimer — a strict `<` would leave a
	// one-clock-tick window where nobody can hold the lease.
	if got, err := b.Acquire(ctx, "job", time.Minute, lockNow.Add(30*time.Second)); err != nil || !got {
		t.Fatalf("an expired lease must be reclaimable: (%v, %v)", got, err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `SELECT locked_by FROM shedlock WHERE name = 'job'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "survivor" {
		t.Errorf("locked_by = %q, want survivor", owner)
	}
}

// TestReleaseHoldsForAtLeastFor pins the second window.
//
// Every replica's scheduler fires at the same instant, so without `atLeastFor` a
// job that completes in 200ms is immediately re-runnable and the next replica to
// wake up runs it again. The release therefore does NOT delete the row and does
// not set the expiry into the past.
func TestReleaseHoldsForAtLeastFor(t *testing.T) {
	a, pool := newTestLock(t, "replica-a")
	b, _ := New(pool, "replica-b")
	ctx := context.Background()

	if got, _ := a.Acquire(ctx, "job", time.Minute, lockNow); !got {
		t.Fatal("acquire failed")
	}
	// The job finished in 200ms; the hold is 30s from ACQUISITION.
	finished := lockNow.Add(200 * time.Millisecond)
	if err := a.Release(ctx, "job", 30*time.Second, lockNow, finished); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.Acquire(ctx, "job", time.Minute, finished); got {
		t.Fatal("a released lease became immediately re-runnable; atLeastFor did nothing")
	}
	if got, err := b.Acquire(ctx, "job", time.Minute, lockNow.Add(30*time.Second)); err != nil || !got {
		t.Fatalf("the hold must lapse after atLeastFor: (%v, %v)", got, err)
	}
}

// TestReleaseOfALongRunningJobIsImmediate pins the other side of the same
// formula: a job that ran LONGER than `atLeastFor` is releasable at once.
//
// `max(acquiredAt + atLeastFor, now)` is what makes both true; a bare
// `acquiredAt + atLeastFor` would put the expiry in the PAST for a long job,
// which is harmless, while a bare `now + atLeastFor` would punish a slow job by
// delaying its next run by the full window on top of its own duration.
func TestReleaseOfALongRunningJobIsImmediate(t *testing.T) {
	a, pool := newTestLock(t, "replica-a")
	b, _ := New(pool, "replica-b")
	ctx := context.Background()

	if got, _ := a.Acquire(ctx, "job", 10*time.Minute, lockNow); !got {
		t.Fatal("acquire failed")
	}
	finished := lockNow.Add(5 * time.Minute) // far longer than atLeastFor
	if err := a.Release(ctx, "job", 30*time.Second, lockNow, finished); err != nil {
		t.Fatal(err)
	}
	if got, err := b.Acquire(ctx, "job", time.Minute, finished); err != nil || !got {
		t.Fatalf("a long job's lease must be immediately available on release: (%v, %v)", got, err)
	}
}

// TestReleaseIsOwnershipChecked pins that a replica whose lease already expired
// cannot shorten the new holder's lease on its way out.
func TestReleaseIsOwnershipChecked(t *testing.T) {
	a, pool := newTestLock(t, "stale")
	b, _ := New(pool, "current")
	ctx := context.Background()

	if got, _ := a.Acquire(ctx, "job", time.Second, lockNow); !got {
		t.Fatal("acquire failed")
	}
	// `b` takes over after expiry.
	takeover := lockNow.Add(time.Second)
	if got, _ := b.Acquire(ctx, "job", 10*time.Minute, takeover); !got {
		t.Fatal("takeover failed")
	}
	// The stale holder tries to release. It must not affect `b`'s lease.
	if err := a.Release(ctx, "job", time.Second, lockNow, takeover); err != nil {
		t.Fatal(err)
	}
	var third *Lock
	third, _ = New(pool, "opportunist")
	if got, _ := third.Acquire(ctx, "job", time.Minute, takeover.Add(time.Second)); got {
		t.Fatal("a stale release shortened the current holder's lease")
	}
}

// TestReleaseIsFencedToItsOwnAcquisition is the gap the owner check alone leaves.
//
// `locked_by` is a hostname, and a hostname is reused: across a pod restart, and
// by a single replica overlapping ITSELF when a run exceeds `atMostFor`, loses
// the lease, and only then reaches its deferred release. In both cases the stale
// releaser's `locked_by` still matches, so an owner-only predicate lets it
// shorten a lease it no longer holds — and the job then runs twice against a
// payment provider.
//
// `locked_at` is the acquisition token that closes it: Acquire already writes
// it, and a second acquisition carries a different one even from the same host.
func TestReleaseIsFencedToItsOwnAcquisition(t *testing.T) {
	a, pool := newTestLock(t, "same-host")
	ctx := context.Background()

	// The slow run takes the lease...
	if got, _ := a.Acquire(ctx, "job", time.Second, lockNow); !got {
		t.Fatal("acquire failed")
	}
	// ...it expires, and the SAME host takes it again for a long window (a
	// restart, or the next tick of a replica whose previous run is still in
	// flight).
	retake := lockNow.Add(time.Second)
	if got, _ := a.Acquire(ctx, "job", 10*time.Minute, retake); !got {
		t.Fatal("re-acquire failed")
	}
	// Now the slow run finishes and releases, carrying its OWN acquisition time.
	if err := a.Release(ctx, "job", time.Second, lockNow, retake); err != nil {
		t.Fatal(err)
	}

	other, err := New(pool, "another-host")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := other.Acquire(ctx, "job", time.Minute, retake.Add(time.Second)); got {
		t.Fatal("a stale release from the same host shortened the live lease")
	}
	// And the CURRENT acquisition can still release normally, so the fence has
	// not made the lease unreleasable.
	if err := a.Release(ctx, "job", time.Second, retake, retake.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, err := other.Acquire(ctx, "job", time.Minute, retake.Add(2*time.Minute)); err != nil || !got {
		t.Fatalf("the current holder's release must free the lease: (%v, %v)", got, err)
	}
}

// TestGuardedRunsExactlyOneOfManyRacers is the API the workers actually use.
func TestGuardedRunsExactlyOneOfManyRacers(t *testing.T) {
	_, pool := newTestLock(t, "unused")
	ctx := context.Background()
	now := func() time.Time { return lockNow }

	const racers = 6
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ran     int
		errsOut []error
	)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		l, err := New(pool, fmt.Sprintf("replica-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(l *Lock) {
			defer wg.Done()
			<-start
			did, err := l.Guarded(ctx, "job", time.Minute, time.Minute, now, func(context.Context) error {
				mu.Lock()
				ran++
				mu.Unlock()
				return nil
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errsOut = append(errsOut, err)
			}
			_ = did
		}(l)
	}
	close(start)
	wg.Wait()

	for _, err := range errsOut {
		t.Errorf("a racer errored: %v", err)
	}
	if ran != 1 {
		t.Errorf("%d of %d racers ran the job, want exactly 1", ran, racers)
	}
}

// TestGuardedReturnsTheJobsError pins that a job failure reaches the caller
// while the lease is still released — the deferred release must not swallow it.
func TestGuardedReturnsTheJobsError(t *testing.T) {
	l, pool := newTestLock(t, "replica")
	ctx := context.Background()
	now := func() time.Time { return lockNow }
	sentinel := errors.New("the job failed")

	ran, err := l.Guarded(ctx, "job", time.Minute, time.Second, now, func(context.Context) error {
		return sentinel
	})
	if !ran {
		t.Fatal("the job should have run")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("Guarded swallowed the job's error: %v", err)
	}
	// The lease was still released, so the next tick can run.
	var until time.Time
	if err := pool.QueryRow(ctx, `SELECT lock_until FROM shedlock WHERE name = 'job'`).Scan(&until); err != nil {
		t.Fatal(err)
	}
	if !until.Equal(lockNow.Add(time.Second)) {
		t.Errorf("lock_until = %s, want the atLeastFor hold from acquisition", until)
	}
}

// TestGuardedReleasesEvenWhenTheContextIsCancelled pins the reason the release
// uses a FRESH context.
//
// SIGTERM during a sweep cancels the job's context. A release on that context
// would be a no-op, leaving the lease held for its full `atMostFor` — which
// turns every rolling restart into a window where the job does not run at all.
func TestGuardedReleasesEvenWhenTheContextIsCancelled(t *testing.T) {
	l, pool := newTestLock(t, "replica")
	now := func() time.Time { return lockNow }
	ctx, cancel := context.WithCancel(context.Background())

	ran, err := l.Guarded(ctx, "job", 10*time.Minute, time.Second, now, func(context.Context) error {
		cancel() // the job is interrupted mid-flight
		return context.Canceled
	})
	if !ran {
		t.Fatal("the job should have run")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var until time.Time
	if qerr := pool.QueryRow(context.Background(),
		`SELECT lock_until FROM shedlock WHERE name = 'job'`).Scan(&until); qerr != nil {
		t.Fatal(qerr)
	}
	// If the release had used the cancelled context, lock_until would still be
	// the full 10-minute atMostFor.
	if until.After(lockNow.Add(time.Minute)) {
		t.Errorf("lock_until = %s: the release used the cancelled context and the lease is still held", until)
	}
}

// TestNewRejectsAMissingPool and the owner fallback: an unnamed owner takes the
// hostname, which is what a container gives you for free and is what makes
// `locked_by` useful in an incident.
func TestNewRejectsAMissingPool(t *testing.T) {
	if _, err := New(nil, "x"); err == nil {
		t.Fatal("a nil pool must be refused")
	}
	l, _ := newTestLock(t, "")
	if l.Owner() == "" {
		t.Error("an empty owner must fall back to something identifiable")
	}
}

// TestAcquireValidatesItsArguments pins that a nonsense lease is refused rather
// than producing a lock that expires in the past.
func TestAcquireValidatesItsArguments(t *testing.T) {
	l, _ := newTestLock(t, "replica")
	ctx := context.Background()
	if _, err := l.Acquire(ctx, "", time.Minute, lockNow); err == nil {
		t.Error("an empty lock name must be refused")
	}
	for _, d := range []time.Duration{0, -time.Minute} {
		if _, err := l.Acquire(ctx, "job", d, lockNow); err == nil {
			t.Errorf("a %s lease must be refused", d)
		}
	}
}
