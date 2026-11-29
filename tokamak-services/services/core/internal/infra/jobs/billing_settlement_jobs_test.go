package jobs

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/shopspring/decimal"

	"tokamak/core/internal/domain/billingattempt"
	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/billingsettle"
)

// ── E3: the three settlement loops run inside the process serving traffic ───
//
// An unrecovered panic in a goroutine kills the PROCESS, and core is answering
// gateway requests in the same one. So one malformed attempt row, one nil
// envelope field, one decimal that overflows, and every in-flight customer
// request dies — because a settlement loop touched a bad row. The sibling loops
// in this package (BillingAdmissionReaperJob, BillingLifecycleDispatcherJob,
// OrgProvisioningDriverJob) have been wrapped against exactly that for releases.
// The three that move money were the three without it.
//
// Skipping one pass is strictly better: the work is durable, the claim expires,
// and the next tick retries. What is NOT acceptable is skipping it silently, so
// each test below asserts three things — it survived, it was COUNTED on a metric,
// and it was logged at error level with the panic value and a stack.

// panicSink is a SettlementMetrics that records which loops reported a panic.
type panicSink struct {
	mu     sync.Mutex
	panics []string
}

func (p *panicSink) ChargeOutboxLag(int64, time.Duration, int64) {}
func (p *panicSink) UncertainBacklog(int64)                      {}
func (p *panicSink) ReconcileState(int64, int64)                 {}
func (p *panicSink) BreakerWorkPending(int64)                    {}

func (p *panicSink) CyclePanic(loop string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.panics = append(p.panics, loop)
}

func (p *panicSink) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.panics...)
}

// ── Stubs that panic on first touch ─────────────────────────────────────────
//
// Each embeds its port as a NIL interface, so the one method the pass reaches is
// the only one that needs writing and any other call would fail loudly rather
// than quietly returning a zero value.

// panickingGate is the charge dispatcher's first call.
type panickingGate struct{ calls atomic.Int64 }

func (g *panickingGate) DeliveryEnabled() bool {
	g.calls.Add(1)
	panic("malformed outbox row: index out of range [3] with length 0")
}

type stubChargeRepo struct{ billingcharge.Repository }

type stubChargeClock struct{}

func (stubChargeClock) Now() time.Time { return time.Unix(0, 0) }

// panickingAttempts is the finalizer's first data access.
type panickingAttempts struct {
	billingattempt.Repository
	calls atomic.Int64
}

func (p *panickingAttempts) ListFinalizable(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	p.calls.Add(1)
	panic("malformed attempt row: nil AuthorizedAmount on a CREDIT_AUTHORIZED attempt")
}

// panickingReconcileRepo is the reconciler's first data access.
type panickingReconcileRepo struct {
	billingsettle.ReconcileRepository
	calls atomic.Int64
}

func (p *panickingReconcileRepo) Watermark(context.Context) (time.Time, *uuid.UUID, error) {
	p.calls.Add(1)
	panic("reconciliation watermark: unexpected null in cursor id")
}

// erroringReconcileRepo fails the reconciler's first read, the way a database
// outage does.
type erroringReconcileRepo struct {
	billingsettle.ReconcileRepository
}

func (erroringReconcileRepo) Watermark(context.Context) (time.Time, *uuid.UUID, error) {
	return time.Time{}, nil, errors.New("connection reset by peer")
}

// reconcileSink records the reconciler's two gauges.
type reconcileSink struct {
	panicSink
	inconsistent, undelivered int64
	writes                    int
}

func (r *reconcileSink) ReconcileState(inconsistent, undelivered int64) {
	r.inconsistent = inconsistent
	r.undelivered = undelivered
	r.writes++
}

type settleClock struct{}

func (settleClock) Now() time.Time { return time.Unix(0, 0) }

// TestTheChargeDispatcherSurvivesAPanickingPass.
//
// Every undelivered envelope is a customer's hold still standing. A dispatcher
// loop that dies takes the whole core process with it; one that dies silently
// leaves the holds standing with a healthy-looking /metrics.
func TestTheChargeDispatcherSurvivesAPanickingPass(t *testing.T) {
	out := &syncWriter{}
	gate := &panickingGate{}
	sink := &panicSink{}
	d := billingcharge.NewDispatcher(&stubChargeRepo{}, nil, gate, stubChargeClock{}, "w",
		billingcharge.DispatcherConfig{}, zerolog.New(out))
	job := NewBillingChargeDispatcherJob(d, sink, time.Hour, zerolog.New(out))

	// Called directly: if dispatch() re-panics, this test binary dies — which is
	// exactly the production failure being pinned.
	job.dispatch()

	if got := gate.calls.Load(); got != 1 {
		t.Fatalf("the gate was called %d times, want 1 — the panic must have been raised "+
			"inside the pass", got)
	}
	assertPanicObserved(t, out, sink, job.PanicCount(), chargeDispatcherLoop)
}

// TestTheFinalizerSurvivesAPanickingPass. Every UNCERTAIN attempt this loop fails
// to sweep is a customer's credit held on the billing side (AT-11).
func TestTheFinalizerSurvivesAPanickingPass(t *testing.T) {
	out := &syncWriter{}
	attempts := &panickingAttempts{}
	sink := &panicSink{}
	f := billingsettle.NewFinalizer(
		billingsettle.NewSettler(billingsettle.Deps{}, zerolog.New(out)),
		attempts, nil, nil, settleClock{}, billingsettle.FinalizerConfig{}, zerolog.New(out))
	job := NewBillingSettlementFinalizerJob(f, nil, sink, time.Hour, zerolog.New(out))

	job.sweep()

	if got := attempts.calls.Load(); got != 1 {
		t.Fatalf("the attempt store was called %d times, want 1", got)
	}
	assertPanicObserved(t, out, sink, job.PanicCount(), finalizerLoop)
}

// TestTheReconcilerSurvivesAPanickingPass. The reconciler is the only one of the
// three that writes nothing, so a panic here costs no money directly — it costs
// the process, and with it every request core was serving.
func TestTheReconcilerSurvivesAPanickingPass(t *testing.T) {
	out := &syncWriter{}
	repo := &panickingReconcileRepo{}
	sink := &panicSink{}
	r := billingsettle.NewReconciler(repo, settleClock{}, 0, zerolog.New(out))
	job := NewBillingSettlementReconcilerJob(r, sink, true, time.Hour, zerolog.New(out))

	job.check()

	if got := repo.calls.Load(); got != 1 {
		t.Fatalf("the reconcile store was called %d times, want 1", got)
	}
	assertPanicObserved(t, out, sink, job.PanicCount(), reconcilerLoop)
}

// TestTheBreakerWorkDrainHasItsOwnGuard.
//
// The drain shares the finalizer's loop and already has its OWN deadline, for a
// reason the file states: the settlements behind it are somebody else's held
// credit and must not queue behind somebody's unreachable breaker store. The same
// argument applies to a panic — a single guard on sweep() would recover it and
// still skip every abandoned authorization that pass was going to release.
func TestTheBreakerWorkDrainHasItsOwnGuard(t *testing.T) {
	out := &syncWriter{}
	sink := &panicSink{}
	settler := billingsettle.NewSettler(billingsettle.Deps{
		BreakerWork: &panickingBreakerWork{},
		Breaker:     stubTripper{},
	}, zerolog.New(out))
	job := NewBillingSettlementFinalizerJob(nil, settler, sink, time.Hour, zerolog.New(out))

	job.drainBreakerWork()

	if got := job.PanicCount(); got != 1 {
		t.Fatalf("PanicCount() = %d, want 1", got)
	}
	if seen := sink.seen(); len(seen) != 1 || seen[0] != breakerWorkLoop {
		t.Errorf("CyclePanic labels = %v, want exactly [%s]: the drain is a distinct loop "+
			"from the sweep it shares a goroutine with", seen, breakerWorkLoop)
	}
}

type panickingBreakerWork struct{ billingsettle.BreakerWork }

func (p *panickingBreakerWork) ClaimPending(context.Context, time.Time, int) ([]billingsettle.PendingTrip, error) {
	panic("breaker work: invalid decimal in excess column")
}

type stubTripper struct{}

func (stubTripper) Trip(context.Context, billingroute.Producer, string, string, decimal.Decimal, string) error {
	return nil
}

// assertPanicObserved is the three-part contract every recovered panic owes:
// counted, logged at error level with its value, and located by a stack.
func assertPanicObserved(t *testing.T, out *syncWriter, sink *panicSink, count uint64, loop string) {
	t.Helper()
	if count != 1 {
		t.Errorf("PanicCount() = %d, want 1 — a recovered panic that is not counted is a "+
			"silent outage", count)
	}
	if seen := sink.seen(); len(seen) != 1 || seen[0] != loop {
		t.Errorf("CyclePanic labels = %v, want exactly [%s]. Without the metric, "+
			"\"this loop is crash-looping on one row\" is a log-reading exercise", seen, loop)
	}
	logged := out.String()
	if !strings.Contains(logged, `"level":"error"`) {
		t.Errorf("the panic was not logged at error level; log was:\n%s", logged)
	}
	if !strings.Contains(logged, `"loop":"`+loop+`"`) {
		t.Errorf("the log line does not name the loop; log was:\n%s", logged)
	}
	if !strings.Contains(logged, `"panics_total":1`) {
		t.Errorf("the running panic count was not logged; log was:\n%s", logged)
	}
	// A `"stack"` KEY proves nothing — an empty string would satisfy it. The stack
	// has to actually locate the panic, so it must name this job's file.
	if !strings.Contains(logged, "billing_settlement_jobs.go") {
		t.Errorf("the logged stack does not reach the job, so the panic cannot be located; "+
			"log was:\n%s", logged)
	}
}

// TestASettlementLoopSurvivesRepeatedPanics is the half a single pass cannot
// show: the TICKER keeps firing. A recover that contained the panic but left the
// goroutine dead would satisfy every assertion above and still leave settlement
// delivery stopped for the life of the process.
func TestASettlementLoopSurvivesRepeatedPanics(t *testing.T) {
	gate := &panickingGate{}
	d := billingcharge.NewDispatcher(&stubChargeRepo{}, nil, gate, stubChargeClock{}, "w",
		billingcharge.DispatcherConfig{}, testJobLogger())
	job := NewBillingChargeDispatcherJob(d, &panicSink{}, time.Millisecond, testJobLogger())

	job.Start()
	defer job.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for job.PanicCount() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the loop stopped after %d panics; a cycle panic must skip the cycle, "+
				"not end the loop", job.PanicCount())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestSettlementJobsStopCancelsThePassContext is the shutdown guarantee, and the
// three settlement loops did not have it.
//
// run() performs its first pass BEFORE it ever selects on the stop channel, and
// each pass carried its own timeout rooted at context.Background() — up to five
// minutes for the finalizer. So a pass that won the race to start after Stop()
// held shutdown open for its whole budget, and Stop() could not cancel it at all.
// Adding another stop-channel check before run() only narrows that window;
// rooting each pass at a context Stop() cancels closes it, whichever order the
// goroutines happened to run in.
func TestSettlementJobsStopCancelsThePassContext(t *testing.T) {
	t.Run("charge dispatcher", func(t *testing.T) {
		j := NewBillingChargeDispatcherJob(nil, nil, 0, testJobLogger())
		if err := j.jobContext().Err(); err != nil {
			t.Fatalf("a fresh job's context must be live, got %v", err)
		}
		j.Stop()
		requireCanceled(t, j.jobContext())

		// A pass that begins after Stop gets an already-dead context rather than
		// running out its 60s timeout.
		ctx, cancel := context.WithTimeout(j.jobContext(), time.Minute)
		defer cancel()
		requireCanceled(t, ctx)
	})

	t.Run("finalizer", func(t *testing.T) {
		j := NewBillingSettlementFinalizerJob(nil, nil, nil, 0, testJobLogger())
		if err := j.jobContext().Err(); err != nil {
			t.Fatalf("a fresh job's context must be live, got %v", err)
		}
		j.Stop()
		requireCanceled(t, j.jobContext())
	})

	t.Run("reconciler", func(t *testing.T) {
		j := NewBillingSettlementReconcilerJob(nil, nil, true, 0, testJobLogger())
		if err := j.jobContext().Err(); err != nil {
			t.Fatalf("a fresh job's context must be live, got %v", err)
		}
		j.Stop()
		requireCanceled(t, j.jobContext())
	})

	t.Run("a disabled reconciler still releases its context", func(t *testing.T) {
		// The job is wired unconditionally so a misconfigured deployment gets a log
		// line rather than silence, which means Stop() runs for a job whose Start
		// declined. Leaking the context there leaks the cancel func with it.
		j := NewBillingSettlementReconcilerJob(nil, nil, false, 0, testJobLogger())
		j.Start()
		j.Stop()
		j.Stop() // idempotent: runJob's defer plus an explicit stop
		requireCanceled(t, j.jobContext())
	})

	t.Run("hand-built zero jobs do not panic", func(t *testing.T) {
		// Guards the nil-ctx fallback: tests elsewhere construct jobs by hand.
		var dispatcher BillingChargeDispatcherJob
		var finalizer BillingSettlementFinalizerJob
		var reconciler BillingSettlementReconcilerJob
		for _, ctx := range []context.Context{
			dispatcher.jobContext(), finalizer.jobContext(), reconciler.jobContext(),
		} {
			if err := ctx.Err(); err != nil {
				t.Fatalf("a zero-valued job's context must be usable, got %v", err)
			}
		}
	})
}

func requireCanceled(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := ctx.Err(); err != context.Canceled {
		t.Errorf("context error = %v, want context.Canceled: Stop must cancel the context "+
			"every pass derives from, or a shutdown waits out the pass's whole timeout", err)
	}
}

// TestAnUnknownDLQDepthDoesNotBecomeAFalsePage.
//
// The dead-letter depth is `billingcharge.UnknownCount` (-1) when its count
// query fails — the sentinel exists so a failed read is never published as a
// figure. The delta check that announces GROWTH in the queue must therefore
// leave both the comparison and the tracker alone: a sentinel that lands in
// `lastDLQ` makes the next healthy pass, even at a real depth of zero, satisfy
// `0 > -1` and page "undeliverable billing resolutions are accumulating" with a
// fabricated arrival that never happened. One transient query failure would
// otherwise produce an alert that outlives it, on the loop whose whole purpose
// is to tell an operator that customers' holds are stuck.
func TestAnUnknownDLQDepthDoesNotBecomeAFalsePage(t *testing.T) {
	const accumulating = "accumulating in the dead-letter queue"

	t.Run("a failed count is not compared and is not remembered", func(t *testing.T) {
		out := &syncWriter{}
		job := NewBillingChargeDispatcherJob(nil, &panicSink{}, time.Hour, zerolog.New(out))

		job.reportDLQ(billingcharge.UnknownCount)
		if strings.Contains(out.String(), accumulating) {
			t.Fatalf("a failed DLQ count paged about growth: %s", out.String())
		}
		// THE POINT: the next honest reading of zero must be silent.
		job.reportDLQ(0)
		if strings.Contains(out.String(), accumulating) {
			t.Fatalf("an empty dead-letter queue paged after one failed count — the "+
				"sentinel was remembered as a depth: %s", out.String())
		}
	})

	t.Run("the last known depth survives a failed count", func(t *testing.T) {
		out := &syncWriter{}
		job := NewBillingChargeDispatcherJob(nil, &panicSink{}, time.Hour, zerolog.New(out))

		job.lastDLQ = 4 // a depth the loop has already announced
		job.reportDLQ(billingcharge.UnknownCount)
		job.reportDLQ(4) // the SAME standing depth, re-read successfully
		if strings.Contains(out.String(), accumulating) {
			t.Fatalf("an unchanged depth of 4 paged again after a failed count in "+
				"between; re-announcing a standing total is how the alert gets "+
				"muted: %s", out.String())
		}
		// And real growth still pages, so the tracker was not simply frozen.
		job.reportDLQ(5)
		if !strings.Contains(out.String(), accumulating) {
			t.Fatalf("growth from 4 to 5 did not page: %s", out.String())
		}
		if !strings.Contains(out.String(), `"new_since_last_pass":1`) {
			t.Errorf("the arrival count was not measured from the last KNOWN depth: %s",
				out.String())
		}
	})
}

// lagSink records the last outbox-lag figures a job published.
type lagSink struct {
	panicSink
	pending, dlq int64
	oldest       time.Duration
	writes       int
}

func (l *lagSink) ChargeOutboxLag(pending int64, oldest time.Duration, dlq int64) {
	l.pending, l.oldest, l.dlq = pending, oldest, dlq
	l.writes++
}

// TestAFailedDispatchCyclePublishesTheUnknownSentinel — the gauges used to be
// left alone when the cycle failed, so an outage froze them at the last healthy
// reading and every money-is-outstanding alert stayed green for its duration. A
// failed cycle now publishes the sentinel the documentation already promises.
func TestAFailedDispatchCyclePublishesTheUnknownSentinel(t *testing.T) {
	sink := &lagSink{}
	job := NewBillingChargeDispatcherJob(nil, sink, time.Hour, zerolog.Nop())

	ok := job.reportOutboxLag(billingcharge.DispatchResult{Pending: 7}, errors.New("connection reset"))
	if ok {
		t.Fatal("a failed cycle must stop the pass")
	}
	if sink.writes != 1 {
		t.Fatalf("the gauges were written %d times on a failed cycle, want 1 (the sentinel)", sink.writes)
	}
	if sink.pending != billingcharge.UnknownCount || sink.dlq != billingcharge.UnknownCount ||
		sink.oldest != billingcharge.UnknownAge {
		t.Errorf("a failed cycle published pending=%d oldest=%s dlq=%d, want the unknown sentinel on "+
			"all three: a frozen gauge is indistinguishable from a healthy one", sink.pending, sink.oldest, sink.dlq)
	}

	// And a healthy cycle publishes what it read.
	if !job.reportOutboxLag(billingcharge.DispatchResult{Pending: 3, OldestPending: time.Minute, DLQDepth: 1}, nil) {
		t.Fatal("a healthy cycle must continue")
	}
	if sink.pending != 3 || sink.oldest != time.Minute || sink.dlq != 1 {
		t.Errorf("healthy figures = %d/%s/%d", sink.pending, sink.oldest, sink.dlq)
	}
}

// TestAPanickingDispatchCyclePublishesTheUnknownSentinel — the other exit.
//
// The error return was fixed to publish the sentinel; a pass that PANICS inside
// DispatchPending never reaches that code. Recovery alone counts and logs, and
// leaves the gauges at the previous pass's figures — so a dispatcher crash-looping
// on one poisoned outbox row would report the backlog it had before the row
// arrived, for as long as the row stays. The recovery has to mark the backlog
// unmeasured too.
func TestAPanickingDispatchCyclePublishesTheUnknownSentinel(t *testing.T) {
	sink := &lagSink{}
	gate := &panickingGate{}
	d := billingcharge.NewDispatcher(&stubChargeRepo{}, nil, gate, stubChargeClock{}, "w",
		billingcharge.DispatcherConfig{}, testJobLogger())
	job := NewBillingChargeDispatcherJob(d, sink, time.Hour, testJobLogger())

	job.dispatch()

	if job.PanicCount() != 1 {
		t.Fatalf("PanicCount() = %d, want 1 — the panic must have been raised and recovered", job.PanicCount())
	}
	if sink.writes != 1 {
		t.Fatalf("the gauges were written %d times on a panicking cycle, want 1 (the sentinel)", sink.writes)
	}
	if sink.pending != billingcharge.UnknownCount || sink.dlq != billingcharge.UnknownCount ||
		sink.oldest != billingcharge.UnknownAge {
		t.Errorf("a panicking cycle published pending=%d oldest=%s dlq=%d, want the unknown sentinel "+
			"on all three: a frozen gauge is indistinguishable from a healthy one", sink.pending, sink.oldest, sink.dlq)
	}

	// A disabled deployment (no dispatcher) publishes NOTHING — it has no outbox to
	// be unsure about, and a sentinel there would page on every scrape forever.
	idle := &lagSink{}
	NewBillingChargeDispatcherJob(nil, idle, time.Hour, testJobLogger()).dispatch()
	if idle.writes != 0 {
		t.Errorf("a nil dispatcher wrote the gauges %d times, want 0", idle.writes)
	}
}

// finalizerSink records the finalizer loop's two gauges.
type finalizerSink struct {
	panicSink
	uncertain, breakerWork         int64
	uncertainWrites, breakerWrites int
}

func (f *finalizerSink) UncertainBacklog(n int64) {
	f.uncertain = n
	f.uncertainWrites++
}

func (f *finalizerSink) BreakerWorkPending(n int64) {
	f.breakerWork = n
	f.breakerWrites++
}

// erroringAttempts fails the finalizer's first read, the way a database outage does.
type erroringAttempts struct{ billingattempt.Repository }

func (erroringAttempts) ListFinalizable(context.Context, time.Time, int) ([]billingattempt.Attempt, error) {
	return nil, errors.New("connection reset by peer")
}

// erroringBreakerWork is a breaker store that cannot be read; `depthOnly` keeps the
// drain healthy so only the depth query fails.
type erroringBreakerWork struct {
	billingsettle.BreakerWork
	depthOnly bool
}

func (e erroringBreakerWork) ClaimPending(context.Context, time.Time, int) ([]billingsettle.PendingTrip, error) {
	if e.depthOnly {
		return nil, nil
	}
	return nil, errors.New("connection reset by peer")
}

func (erroringBreakerWork) PendingCount(context.Context) (int64, error) {
	return 0, errors.New("connection reset by peer")
}

// TestTheFinalizerGaugesDoNotFreezeDuringAnOutage extends the outbox fix to the
// finalizer's two gauges. Both used to be written only on a HEALTHY pass, so a
// database outage froze `tokamak_billing_attempts_uncertain` — AT-11's open alert
// as a number — and `tokamak_billing_breaker_work_pending` at whatever the last
// good pass read, for the whole outage. Every exit that did not measure must
// publish the sentinel: the error return, and the panic the recovery absorbs.
func TestTheFinalizerGaugesDoNotFreezeDuringAnOutage(t *testing.T) {
	newFinalizer := func(attempts billingattempt.Repository) *billingsettle.Finalizer {
		return billingsettle.NewFinalizer(
			billingsettle.NewSettler(billingsettle.Deps{}, testJobLogger()),
			attempts, nil, nil, settleClock{}, billingsettle.FinalizerConfig{}, testJobLogger())
	}

	t.Run("a failed sweep publishes the sentinel on the UNCERTAIN backlog", func(t *testing.T) {
		sink := &finalizerSink{}
		job := NewBillingSettlementFinalizerJob(newFinalizer(erroringAttempts{}), nil, sink, time.Hour, testJobLogger())

		job.sweep()

		if sink.uncertainWrites != 1 || sink.uncertain != billingcharge.UnknownCount {
			t.Errorf("UncertainBacklog writes=%d value=%d, want one write of the -1 sentinel",
				sink.uncertainWrites, sink.uncertain)
		}
	})

	t.Run("a panicking sweep publishes the sentinel on the UNCERTAIN backlog", func(t *testing.T) {
		sink := &finalizerSink{}
		job := NewBillingSettlementFinalizerJob(newFinalizer(&panickingAttempts{}), nil, sink, time.Hour, testJobLogger())

		job.sweep()

		if job.PanicCount() != 1 {
			t.Fatalf("PanicCount() = %d, want 1", job.PanicCount())
		}
		if sink.uncertainWrites != 1 || sink.uncertain != billingcharge.UnknownCount {
			t.Errorf("UncertainBacklog writes=%d value=%d after a panic, want one write of the -1 "+
				"sentinel: recovery that only counts leaves the gauge frozen", sink.uncertainWrites, sink.uncertain)
		}
	})

	t.Run("a failed drain publishes the sentinel on the breaker-work depth", func(t *testing.T) {
		sink := &finalizerSink{}
		settler := billingsettle.NewSettler(billingsettle.Deps{
			BreakerWork: erroringBreakerWork{},
			Breaker:     stubTripper{},
		}, testJobLogger())
		job := NewBillingSettlementFinalizerJob(nil, settler, sink, time.Hour, testJobLogger())

		job.drainBreakerWork()

		if sink.breakerWrites != 1 || sink.breakerWork != billingcharge.UnknownCount {
			t.Errorf("BreakerWorkPending writes=%d value=%d, want one write of the -1 sentinel",
				sink.breakerWrites, sink.breakerWork)
		}
	})

	t.Run("a failed depth read publishes the sentinel", func(t *testing.T) {
		sink := &finalizerSink{}
		settler := billingsettle.NewSettler(billingsettle.Deps{
			BreakerWork: erroringBreakerWork{depthOnly: true},
			Breaker:     stubTripper{},
		}, testJobLogger())
		job := NewBillingSettlementFinalizerJob(nil, settler, sink, time.Hour, testJobLogger())

		job.drainBreakerWork()

		if sink.breakerWrites != 1 || sink.breakerWork != billingcharge.UnknownCount {
			t.Errorf("BreakerWorkPending writes=%d value=%d, want one write of the -1 sentinel",
				sink.breakerWrites, sink.breakerWork)
		}
	})

	t.Run("a panicking drain publishes the sentinel", func(t *testing.T) {
		sink := &finalizerSink{}
		settler := billingsettle.NewSettler(billingsettle.Deps{
			BreakerWork: &panickingBreakerWork{},
			Breaker:     stubTripper{},
		}, testJobLogger())
		job := NewBillingSettlementFinalizerJob(nil, settler, sink, time.Hour, testJobLogger())

		job.drainBreakerWork()

		if job.PanicCount() != 1 {
			t.Fatalf("PanicCount() = %d, want 1", job.PanicCount())
		}
		if sink.breakerWrites != 1 || sink.breakerWork != billingcharge.UnknownCount {
			t.Errorf("BreakerWorkPending writes=%d value=%d after a panic, want one write of the -1 sentinel",
				sink.breakerWrites, sink.breakerWork)
		}
	})

	t.Run("a disabled deployment publishes nothing", func(t *testing.T) {
		// No finalizer and no settler: there is nothing to be unsure about, and a
		// standing sentinel would page on every scrape.
		sink := &finalizerSink{}
		job := NewBillingSettlementFinalizerJob(nil, nil, sink, time.Hour, testJobLogger())
		job.sweep()
		job.drainBreakerWork()
		if sink.uncertainWrites != 0 || sink.breakerWrites != 0 {
			t.Errorf("a disabled finalizer wrote uncertain=%d breaker=%d times, want 0/0",
				sink.uncertainWrites, sink.breakerWrites)
		}
	})
}

// TestTheReconcilerGaugesDoNotFreezeDuringAnOutage extends the outbox and
// finalizer fix to the reconciler's two gauges. check() returned on a failed
// Check without writing them, and the panic recovery only counted, so during a
// reconciler outage `tokamak_billing_reconcile_inconsistent` and `_undelivered`
// held the last clean reading — "no backlog" — for as long as the outage lasted.
// Every exit that did not measure publishes the sentinel.
func TestTheReconcilerGaugesDoNotFreezeDuringAnOutage(t *testing.T) {
	t.Run("a failed pass publishes the sentinel on both figures", func(t *testing.T) {
		sink := &reconcileSink{}
		r := billingsettle.NewReconciler(erroringReconcileRepo{}, settleClock{}, 0, testJobLogger())
		job := NewBillingSettlementReconcilerJob(r, sink, true, time.Hour, testJobLogger())

		job.check()

		if sink.writes != 1 || sink.inconsistent != billingcharge.UnknownCount || sink.undelivered != billingcharge.UnknownCount {
			t.Errorf("ReconcileState writes=%d inconsistent=%d undelivered=%d, want one write of the -1 sentinel on both",
				sink.writes, sink.inconsistent, sink.undelivered)
		}
	})

	t.Run("a panicking pass publishes the sentinel on both figures", func(t *testing.T) {
		sink := &reconcileSink{}
		r := billingsettle.NewReconciler(&panickingReconcileRepo{}, settleClock{}, 0, testJobLogger())
		job := NewBillingSettlementReconcilerJob(r, sink, true, time.Hour, testJobLogger())

		job.check()

		if job.PanicCount() != 1 {
			t.Fatalf("PanicCount() = %d, want 1", job.PanicCount())
		}
		if sink.writes != 1 || sink.inconsistent != billingcharge.UnknownCount || sink.undelivered != billingcharge.UnknownCount {
			t.Errorf("ReconcileState writes=%d inconsistent=%d undelivered=%d after a panic, want one write of the -1 "+
				"sentinel: recovery that only counts leaves the gauges frozen", sink.writes, sink.inconsistent, sink.undelivered)
		}
	})

	t.Run("a disabled deployment publishes nothing", func(t *testing.T) {
		sink := &reconcileSink{}
		NewBillingSettlementReconcilerJob(nil, sink, true, time.Hour, testJobLogger()).check()
		if sink.writes != 0 {
			t.Errorf("a nil reconciler wrote the gauges %d times, want 0", sink.writes)
		}
	})
}

// recordingBreakerWork counts the drain's claims and owes nothing, so a pass can
// prove the drain RAN without a panic standing in for the evidence.
type recordingBreakerWork struct {
	billingsettle.BreakerWork
	claims atomic.Int32
}

func (r *recordingBreakerWork) ClaimPending(context.Context, time.Time, int) ([]billingsettle.PendingTrip, error) {
	r.claims.Add(1)
	return nil, nil
}

func (r *recordingBreakerWork) PendingCount(context.Context) (int64, error) { return 0, nil }

// TestASettlerWithoutAFinalizerStillDrainsBreakerWork: sweep() returned on `j.finalizer == nil` BEFORE calling
// drainBreakerWork(), so a deployment wired with a settler and no finalizer never
// discharged an owed trip: every failed provider interaction's breaker work sat in
// the table forever, and nothing said so.
func TestASettlerWithoutAFinalizerStillDrainsBreakerWork(t *testing.T) {
	out := &syncWriter{}
	work := &recordingBreakerWork{}
	settler := billingsettle.NewSettler(billingsettle.Deps{
		BreakerWork: work,
		Breaker:     stubTripper{},
		Clock:       settleClock{},
	}, zerolog.New(out))
	job := NewBillingSettlementFinalizerJob(nil, settler, &panicSink{}, time.Hour, zerolog.New(out))

	job.sweep()

	if got := work.claims.Load(); got != 1 {
		t.Fatalf("the breaker-work drain claimed %d times during a finalizer-less sweep, want 1: "+
			"owed trips are never discharged in a settler-only deployment", got)
	}
	if got := job.PanicCount(); got != 0 {
		t.Errorf("PanicCount() = %d, want 0", got)
	}
}
