package billingcharge

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

// ── E1: a failed backlog count must not publish 0 ───────────────────────────

// TestAFailedBacklogCountIsNotZero pins the money-gauge failure mode.
//
// The three figures are published on gauges an alert reads as "money is
// outstanding". A query error used to leave them at their zero value, so ONE
// transient database failure silently RESOLVED every one of those alerts: a
// deployment holding a thousand undelivered resolutions reported nothing pending,
// nothing old and nothing dead-lettered — indistinguishable from a system that
// had finished its work. The alarm went quiet at exactly the moment nobody could
// read the queue.
//
// Each figure is broken on its own, because they are three separate statements in
// production and two succeeding while the third fails is the ordinary case.
func TestAFailedBacklogCountIsNotZero(t *testing.T) {
	boom := errors.New("connection reset by peer")

	cases := []struct {
		name   string
		inject func(*memRepo)
		field  string
		check  func(*testing.T, DispatchResult)
	}{
		{
			name:   "pending",
			inject: func(r *memRepo) { r.failPending = boom },
			field:  "pending",
			check: func(t *testing.T, out DispatchResult) {
				if out.Pending == 0 {
					t.Fatal("a failed pending count published 0, which resolves every " +
						"money-is-outstanding alert on the charge outbox")
				}
				if out.Pending != UnknownCount {
					t.Errorf("pending = %d, want the %d sentinel", out.Pending, UnknownCount)
				}
			},
		},
		{
			name:   "oldest pending age",
			inject: func(r *memRepo) { r.failOldest = boom },
			field:  "oldest_pending_age",
			check: func(t *testing.T, out DispatchResult) {
				if out.OldestPending == 0 {
					t.Fatal("a failed age query published 0s, which is exactly what an EMPTY " +
						"outbox reports — the age alert can no longer fire")
				}
				if out.OldestPending != UnknownAge {
					t.Errorf("oldest = %s, want the %s sentinel", out.OldestPending, UnknownAge)
				}
				// The gauge is denominated in seconds, and the value an operator sees has to
				// be unmistakably not a reading.
				if got := out.OldestPending.Seconds(); got != -1 {
					t.Errorf("oldest in seconds = %v, want exactly -1", got)
				}
			},
		},
		{
			name:   "dead-letter depth",
			inject: func(r *memRepo) { r.failDLQ = boom },
			field:  "dead_lettered",
			check: func(t *testing.T, out DispatchResult) {
				if out.DLQDepth == 0 {
					t.Fatal("a failed dead-letter count published 0; money nobody is trying " +
						"to deliver now looks like money nobody owes")
				}
				if out.DLQDepth != UnknownCount {
					t.Errorf("dlq = %d, want the %d sentinel", out.DLQDepth, UnknownCount)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMemRepo()
			// A REAL BACKLOG behind the broken query, so a zero reading is provably a lie
			// rather than an accurate reading of an empty queue.
			row := validRow(testNow.Add(-3 * time.Hour))
			row.NextAttemptAt = testNow.Add(time.Hour)
			if err := repo.Append(context.Background(), row); err != nil {
				t.Fatalf("append: %v", err)
			}
			tc.inject(repo)

			var logged bytes.Buffer
			d := NewDispatcher(repo, &stubResolver{}, openGate{on: true}, &stubClock{at: testNow},
				"w", DispatcherConfig{}, zerolog.New(&logged))

			out, err := d.DispatchPending(context.Background())
			if err != nil {
				t.Fatalf("a broken OBSERVABILITY query must not fail the delivery cycle: %v", err)
			}
			tc.check(t, out)

			// EVERY failed figure is logged, under a stable event name an alert rule can
			// key on. Only PendingCount was logged before, so a failure of the other two
			// published a sentinel with no explanation anywhere.
			line := logged.String()
			if !strings.Contains(line, BacklogUnreadableEvent) {
				t.Errorf("the failure was not logged under %q; log was:\n%s",
					BacklogUnreadableEvent, line)
			}
			if !strings.Contains(line, quoted("figure")+":"+quoted(tc.field)) {
				t.Errorf("the log line does not name which figure failed (want %q); log was:\n%s",
					tc.field, line)
			}
			if !strings.Contains(line, "connection reset by peer") {
				t.Errorf("the underlying error was not logged; log was:\n%s", line)
			}
		})
	}
}

// quoted renders a JSON string token, so the assertions above can look for
// `"figure":"pending"` without a wall of escapes.
func quoted(s string) string { return `"` + s + `"` }

// TestAllThreeFiguresAreReportedIndependently: one failure must not take the
// other two readings with it, and it must not be the only one reported.
func TestAllThreeFiguresAreReportedIndependently(t *testing.T) {
	repo := newMemRepo()
	repo.failPending = errors.New("pending is broken")
	repo.failOldest = errors.New("age is broken")
	repo.failDLQ = errors.New("dlq is broken")

	var logged bytes.Buffer
	d := NewDispatcher(repo, &stubResolver{}, openGate{on: true}, &stubClock{at: testNow},
		"w", DispatcherConfig{}, zerolog.New(&logged))

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Pending != UnknownCount || out.OldestPending != UnknownAge || out.DLQDepth != UnknownCount {
		t.Fatalf("want all three figures unknown, got %+v", out)
	}
	if n := strings.Count(logged.String(), BacklogUnreadableEvent); n != 3 {
		t.Errorf("%d failures logged, want 3 — one per figure. Logging only the pending "+
			"count is how a stale age gauge goes unnoticed. Log was:\n%s", n, logged.String())
	}
}

// TestAnInertDispatcherReportsUnknownRatherThanEmpty.
//
// A dispatcher with no store read nothing, so it knows nothing. A zero-valued
// result there hands the job loop an "empty outbox" reading to publish — the same
// lie by a different route.
func TestAnInertDispatcherReportsUnknownRatherThanEmpty(t *testing.T) {
	d := NewDispatcher(nil, &stubResolver{}, openGate{on: true}, &stubClock{at: testNow},
		"w", DispatcherConfig{}, zerolog.Nop())

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Pending != UnknownCount || out.OldestPending != UnknownAge || out.DLQDepth != UnknownCount {
		t.Fatalf("a dispatcher with no store must report unknown, not empty; got %+v", out)
	}
}

// TestAFailedClaimLeavesTheFiguresUnknown: the pass aborted before observe() ran,
// so nothing read the backlog — and a claim that fails is exactly when the queue
// is most likely to be growing.
func TestAFailedClaimLeavesTheFiguresUnknown(t *testing.T) {
	d := NewDispatcher(&claimFailRepo{memRepo: newMemRepo()}, &stubResolver{}, openGate{on: true},
		&stubClock{at: testNow}, "w", DispatcherConfig{}, zerolog.Nop())

	out, err := d.DispatchPending(context.Background())
	if err == nil {
		t.Fatal("a failed claim must be reported as a cycle error")
	}
	if out.Pending != UnknownCount || out.DLQDepth != UnknownCount {
		t.Errorf("a pass that never reached observe() must report unknown, got %+v", out)
	}
}

// claimFailRepo breaks only the claim.
type claimFailRepo struct{ *memRepo }

func (r *claimFailRepo) ClaimBatch(context.Context, string, time.Time, time.Time, int) ([]Row, error) {
	return nil, errors.New("claim is broken")
}

// TestAHealthyPassStillReportsRealZeroes guards the other direction: the sentinel
// must not swallow a genuine empty queue, or the alert fires forever on an idle
// deployment and gets muted.
func TestAHealthyPassStillReportsRealZeroes(t *testing.T) {
	d := NewDispatcher(newMemRepo(), &stubResolver{}, openGate{on: true},
		&stubClock{at: testNow}, "w", DispatcherConfig{}, zerolog.Nop())

	out, err := d.DispatchPending(context.Background())
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if out.Pending != 0 || out.OldestPending != 0 || out.DLQDepth != 0 {
		t.Fatalf("an empty outbox read successfully must report zeroes, got %+v", out)
	}
}
