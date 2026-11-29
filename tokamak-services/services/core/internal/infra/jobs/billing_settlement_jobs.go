package jobs

import (
	"context"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingcharge"
	"tokamak/core/internal/domain/billingsettle"
)

// ── The three settlement jobs ───────────────────────────────────────────────
//
// They are three loops rather than one because they answer three different
// questions on three different cadences, and merging them would tie the fastest
// to the slowest:
//
//	the CHARGE DISPATCHER   how quickly a committed resolution reaches billing.
//	                        Seconds: until it lands, the customer's hold is
//	                        standing and the charge is untaken.
//	the FINALIZER           how long an abandoned attempt holds a customer's
//	                        credit. Tens of seconds: every pass is a batch of
//	                        provider queries and fence claims.
//	the RECONCILER          how quickly a broken settlement is noticed. A minute
//	                        is fine, and it is behind a FLAG because it is the one
//	                        of the three that only reads.
//
// Each follows the shape the existing billing jobs set: nil dependencies are a
// silent no-op (they must be constructible in a DISABLED deployment), the first
// pass fires IMMEDIATELY rather than after one interval (the work most in need of
// it is what the restart just stranded), Stop is idempotent under sync.Once, and
// every pass gets its own bounded context DERIVED FROM newJobContext() so that
// Stop() actually cancels it.

// ── Panic recovery, which these three lacked ────────────────────────────────

// Loop names for the panic counter. A CLOSED SET OF BUILD-TIME CONSTANTS: the
// label's cardinality is the number of lines below and can never be anything
// else, which is the only kind of label a metrics backend can be trusted with.
const (
	chargeDispatcherLoop = "billing_charge_dispatcher"
	finalizerLoop        = "billing_settlement_finalizer"
	breakerWorkLoop      = "billing_breaker_work_drain"
	reconcilerLoop       = "billing_settlement_reconciler"
)

// recoverSettlementCycle keeps one poisoned row from taking down all of core.
//
// AN UNRECOVERED PANIC IN A GOROUTINE KILLS THE PROCESS, and these three loops
// run inside the process that is serving gateway traffic. So a single malformed
// attempt, a nil envelope field, or a decimal that overflows on one row would
// take every in-flight request down with it — while the sibling loops in this
// same package (BillingAdmissionReaperJob, BillingLifecycleDispatcherJob,
// OrgProvisioningDriverJob) have been wrapped against exactly that for releases.
// The three that touch money were the three without it.
//
// Skipping one pass is strictly better: the work is durable, the claim expires,
// and the next tick tries again. What is NOT acceptable is skipping it silently —
// a loop that panics every pass is a total outage of settlement delivery wearing
// the costume of a healthy process — so the panic is COUNTED on a metric and
// LOGGED with its value and stack.
//
// It is one function rather than a method copied onto each of the three jobs
// (which is what billing_jobs.go does) because the three copies would differ the
// first time one of them was edited, and the only per-job input is the loop name.
// `debug.Stack()` still reaches the panic site: a deferred function runs on top of
// the panicking frames, so the recorded stack names the row-level call that failed
// and not just this file.
func recoverSettlementCycle(log zerolog.Logger, panics *atomic.Uint64, m SettlementMetrics, loop string) {
	r := recover()
	if r == nil {
		return
	}
	settlementMetricsOr(m).CyclePanic(loop)
	total := uint64(0)
	if panics != nil {
		total = panics.Add(1)
	}
	log.Error().
		Interface("panic", r).
		Str("loop", loop).
		Uint64("panics_total", total).
		Str("stack", string(debug.Stack())).
		Msg("PAGE: a billing settlement cycle panicked; the cycle was abandoned and the loop " +
			"continues. Money work is durable so nothing is lost, but a SUSTAINED rate on " +
			"tokamak_billing_job_panics_total means this loop is doing no work at all")
}

// ── Charge dispatcher ───────────────────────────────────────────────────────

// BillingChargeDispatcherJob drains the AT-19 resolution outbox.
//
// The interval is a bound on how long a committed settlement can be unknown to
// billing — which is a bound on how long a customer's hold stands after their
// request finished — so it is the shortest of the three.
type BillingChargeDispatcherJob struct {
	// panics counts recovered cycle panics — see recoverSettlementCycle.
	panics     atomic.Uint64
	dispatcher *billingcharge.Dispatcher
	metrics    SettlementMetrics
	interval   time.Duration
	log        zerolog.Logger
	stop       chan struct{}
	stopOnce   sync.Once

	// ctx is cancelled by Stop, and every pass derives its timeout from it so a
	// pass cannot outlive shutdown. See newJobContext.
	ctx       context.Context
	cancelCtx context.CancelFunc

	// lastDLQ is the previous pass's dead-letter depth, so the loop reports a
	// CHANGE rather than re-announcing a standing total every interval. The depth
	// itself is a gauge; a new arrival is an event.
	lastDLQ int64
}

// NewBillingChargeDispatcherJob constructs the job. interval <= 0 falls back to
// 5s, matching the lifecycle dispatcher: a resolution should reach billing within
// seconds of the settlement that committed it.
func NewBillingChargeDispatcherJob(d *billingcharge.Dispatcher, m SettlementMetrics, interval time.Duration, log zerolog.Logger) *BillingChargeDispatcherJob {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ctx, cancel := newJobContext()
	return &BillingChargeDispatcherJob{
		dispatcher: d,
		metrics:    settlementMetricsOr(m),
		interval:   interval,
		ctx:        ctx,
		cancelCtx:  cancel,
		log:        log.With().Str("component", "billing-charge-dispatcher-job").Logger(),
		stop:       make(chan struct{}),
	}
}

// jobContext returns the cancelled-on-Stop parent, tolerating a zero-valued job
// so a test that builds one by hand does not panic.
func (j *BillingChargeDispatcherJob) jobContext() context.Context {
	if j.ctx == nil {
		return context.Background()
	}
	return j.ctx
}

// PanicCount is the in-process half of recoverSettlementCycle, for tests and for
// a deployment with no metrics sink.
func (j *BillingChargeDispatcherJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

// Start begins the drain loop.
func (j *BillingChargeDispatcherJob) Start() {
	go j.run()
	j.log.Info().Dur("interval", j.interval).Msg("billing charge dispatcher started")
}

// Stop signals the loop to exit.
func (j *BillingChargeDispatcherJob) Stop() {
	j.stopOnce.Do(func() {
		// Cancel BEFORE closing the channel. run() performs its first pass before it
		// ever selects on the stop channel, so a pass that wins the race to start
		// would otherwise run out its whole 60s timeout and hold up shutdown; a
		// stop-channel check can only narrow that window, not close it.
		if j.cancelCtx != nil {
			j.cancelCtx()
		}
		close(j.stop)
		j.log.Info().Msg("billing charge dispatcher stopped")
	})
}

func (j *BillingChargeDispatcherJob) run() {
	// Immediately: the resolutions most in need of delivery are the ones the
	// restart interrupted mid-send.
	j.dispatch()
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.dispatch()
		case <-j.stop:
			return
		}
	}
}

// reportOutboxLag publishes the three backlog figures, and it publishes them on
// a FAILED cycle too — as the UNKNOWN sentinel, which is the whole point of the
// sentinel. It returns false when the cycle failed, so the caller stops there.
//
// The gauges used to be left alone when DispatchPending errored, so a sustained
// database outage froze them at their last healthy reading: a deployment that
// could not read its outbox reported nothing pending, nothing old and nothing
// dead-lettered, indistinguishable from one that had finished its work. That is
// the exact failure billing-settlement-observability.md §1.1 documents the
// sentinel as closing, reachable from the one branch that did not use it.
// Extracted from dispatch() so it can be driven by a test: the loop reads from a
// concrete *billingcharge.Dispatcher whose failure cannot be staged in isolation.
func (j *BillingChargeDispatcherJob) reportOutboxLag(res billingcharge.DispatchResult, err error) bool {
	if err != nil {
		j.log.Warn().Err(err).Msg("billing charge dispatch cycle failed; the outbox backlog is unmeasured")
		j.markOutboxLagUnknown()
		return false
	}
	j.metrics.ChargeOutboxLag(res.Pending, res.OldestPending, res.DLQDepth)
	return true
}

// markOutboxLagUnknown publishes the UNKNOWN sentinel on all three outbox figures.
//
// It is the one write shared by every way a pass can fail to measure: the error
// return above, and the PANIC path in dispatch(). A pass that panics inside
// DispatchPending never reaches reportOutboxLag at all, so the recovery alone —
// which counts and logs — would have left the gauges at their last healthy
// reading: the frozen-gauge failure the error branch was fixed for, still
// reachable through the other exit.
func (j *BillingChargeDispatcherJob) markOutboxLagUnknown() {
	j.metrics.ChargeOutboxLag(billingcharge.UnknownCount, billingcharge.UnknownAge, billingcharge.UnknownCount)
}

func (j *BillingChargeDispatcherJob) dispatch() {
	defer recoverSettlementCycle(j.log, &j.panics, j.metrics, chargeDispatcherLoop)

	if j.dispatcher == nil {
		return
	}
	// measured records that this pass got as far as publishing the backlog. The
	// deferred check runs BEFORE the recovery above (defers unwind in reverse), so
	// a pass abandoned by a panic still tells the dashboard the backlog is
	// unmeasured rather than leaving it showing the previous pass's figures. It is
	// registered after the nil check on purpose: a DISABLED deployment has no
	// outbox to be unsure about.
	measured := false
	defer func() {
		if !measured {
			j.markOutboxLagUnknown()
		}
	}()
	ctx, cancel := context.WithTimeout(j.jobContext(), 60*time.Second)
	defer cancel()

	res, err := j.dispatcher.DispatchPending(ctx)
	measured = true
	if !j.reportOutboxLag(res, err) {
		return
	}
	if res.Skipped {
		// Billing delivery is disabled. Envelopes accumulate on purpose: a DISABLED
		// deployment never obtained an authorization, so there is nothing on the other
		// side for them to resolve, and the rows exist for the reconciler and the
		// audit rather than for delivery.
		j.log.Debug().Msg("billing resolution delivery is disabled; envelopes are accumulating")
		return
	}
	if res.Delivered > 0 {
		j.log.Debug().Int("delivered", res.Delivered).Msg("billing resolutions delivered")
	}
	if res.Deferred > 0 {
		j.log.Warn().Int("deferred", res.Deferred).
			Int64("pending", res.Pending).
			Dur("oldest_pending", res.OldestPending).
			Msg("billing resolutions deferred — the customers' holds are still standing; " +
				"inspect billing_charge_outbox.last_error")
	}
	j.reportDLQ(res.DLQDepth)
}

// reportDLQ announces GROWTH in the dead-letter queue, and only growth.
//
// A METHOD OF ITS OWN so the sentinel interaction below is reachable from a
// test: `dispatch()` takes its figures from a concrete `*billingcharge.Dispatcher`
// whose DLQ count cannot be failed in isolation, which is precisely why nothing
// covered this rule when it was three lines inline.
//
// AN UNKNOWN DEPTH TOUCHES NOTHING — not the comparison, and not the tracker.
// `DLQDepth` is `UnknownCount` (-1) when the count query failed, which is the
// whole point of the sentinel: a failed read must not be published as a figure.
// But a sentinel that reaches the delta check turns one transient query failure
// into a false page that outlives it — `lastDLQ` would be left at -1, and the
// next HEALTHY pass, even at a real depth of zero, satisfies `0 > -1` and
// reports "accumulating" with a fabricated `new_since_last_pass` of 1. The trap
// the sentinel's own documentation names for the Prometheus rules ("any `< N`
// or `== 0` comparison must also carry `>= 0`") applies just as well to this
// in-process comparison.
//
// So the tracker keeps the last value it actually knew, and the next real
// reading is compared against that.
func (j *BillingChargeDispatcherJob) reportDLQ(depth int64) {
	if depth < 0 {
		return
	}
	if depth > j.lastDLQ {
		// A CHANGE in the dead-letter depth, not the standing total. Each individual
		// arrival already pages once from the dispatcher; this is the loop's own
		// account of the queue growing, and re-announcing an unchanged depth every
		// five seconds is how an alert gets muted.
		j.log.Error().
			Int64("dead_lettered", depth).
			Int64("new_since_last_pass", depth-j.lastDLQ).
			Msg("undeliverable billing resolutions are accumulating in the dead-letter queue; " +
				"each one is a hold standing on the billing side until an operator redrives it")
	}
	j.lastDLQ = depth
}

// ── Finalizer ───────────────────────────────────────────────────────────────

// BillingSettlementFinalizerJob resolves abandoned attempts (ADR-0002 §5, §8).
//
// Its interval is a bound on how long a crashed request's hold stays reserved
// past the reaper's strand — and, at the other end, on how soon after the AT-34
// evidence window closes the AT-36 audited release happens.
type BillingSettlementFinalizerJob struct {
	// panics counts recovered cycle panics — see recoverSettlementCycle.
	panics    atomic.Uint64
	finalizer *billingsettle.Finalizer
	// settler is held for its breaker-work drain, which shares this loop's cadence:
	// an owed trip is a route that may be mispriced and is still serving, so it wants
	// the same attention an abandoned hold does.
	settler  *billingsettle.Settler
	metrics  SettlementMetrics
	interval time.Duration
	log      zerolog.Logger
	stop     chan struct{}
	stopOnce sync.Once

	// ctx is cancelled by Stop, and every pass derives its timeout from it so a
	// pass cannot outlive shutdown. It matters most on this job: its sweep budget
	// is five minutes.
	ctx       context.Context
	cancelCtx context.CancelFunc
}

// NewBillingSettlementFinalizerJob constructs the job. interval <= 0 falls back
// to 30s, matching the admission reaper: the two sweep the same table for
// complementary reasons and there is no value in them running at different rates.
func NewBillingSettlementFinalizerJob(f *billingsettle.Finalizer, settler *billingsettle.Settler, m SettlementMetrics, interval time.Duration, log zerolog.Logger) *BillingSettlementFinalizerJob {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ctx, cancel := newJobContext()
	return &BillingSettlementFinalizerJob{
		finalizer: f,
		settler:   settler,
		metrics:   settlementMetricsOr(m),
		interval:  interval,
		ctx:       ctx,
		cancelCtx: cancel,
		log:       log.With().Str("component", "billing-settlement-finalizer-job").Logger(),
		stop:      make(chan struct{}),
	}
}

// jobContext returns the cancelled-on-Stop parent, tolerating a zero-valued job.
func (j *BillingSettlementFinalizerJob) jobContext() context.Context {
	if j.ctx == nil {
		return context.Background()
	}
	return j.ctx
}

// PanicCount is the in-process half of recoverSettlementCycle.
func (j *BillingSettlementFinalizerJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

// Start begins the sweep loop.
func (j *BillingSettlementFinalizerJob) Start() {
	go j.run()
	j.log.Info().Dur("interval", j.interval).Msg("billing settlement finalizer started")
}

// Stop signals the loop to exit.
func (j *BillingSettlementFinalizerJob) Stop() {
	j.stopOnce.Do(func() {
		// Cancel first — see the note on the charge dispatcher's Stop. This loop's
		// pass budget is FIVE MINUTES, so a pass that started just after Stop would
		// hold a shutdown open for that long.
		if j.cancelCtx != nil {
			j.cancelCtx()
		}
		close(j.stop)
		j.log.Info().Msg("billing settlement finalizer stopped")
	})
}

func (j *BillingSettlementFinalizerJob) run() {
	j.sweep()
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.sweep()
		case <-j.stop:
			return
		}
	}
}

// breakerWorkBatch bounds one drain. It is small because each row is one indexed
// write and the backlog is expected to be empty — a large batch would only matter in
// the case where something is broken, which is the case that most wants short passes.
const breakerWorkBatch = 50

// drainBreakerWork discharges the trips owed by failed provider interactions (AT-14).
//
// It runs on this loop's cadence because a row in billing_breaker_work is a route that
// may be mispriced and is STILL SERVING, so it wants the same attention an abandoned
// hold does — and on its OWN deadline, because the settlements behind it are somebody
// else's held credit and must not queue behind somebody's unreachable breaker store.
func (j *BillingSettlementFinalizerJob) drainBreakerWork() {
	// ITS OWN GUARD, for the same reason it has its own deadline: a panic on one
	// poisoned breaker-work row must not cost the finalizer pass behind it, which is
	// somebody else's held credit. A single guard on sweep() would recover the panic
	// and still skip every abandoned authorization this pass was going to release.
	defer recoverSettlementCycle(j.log, &j.panics, j.metrics, breakerWorkLoop)

	if j.settler == nil {
		return
	}
	// The depth is published on EVERY exit from here. A drain that failed to read
	// its work, or panicked on a row, never reaches reportBreakerWorkDepth — and a
	// gauge nobody wrote holds the previous pass's figure, so a breaker store that
	// has been unreachable for an hour would show the backlog it had when it was
	// last reachable. The sentinel says "unmeasured" instead; see
	// billing-settlement-observability.md §1.1.
	depthReported := false
	defer func() {
		if !depthReported {
			j.metrics.BreakerWorkPending(billingcharge.UnknownCount)
		}
	}()
	ctx, cancel := context.WithTimeout(j.jobContext(), breakerWorkDrainTimeout)
	defer cancel()

	drained, failedTrips, err := j.settler.DrainBreakerWork(ctx, breakerWorkBatch)
	if err != nil {
		j.log.Warn().Err(err).Msg("could not read the owed failed-interaction breaker work; " +
			"the owed depth is unmeasured")
		return
	}
	if drained > 0 || failedTrips > 0 {
		j.log.Info().Int("drained", drained).Int("failed", failedTrips).
			Msg("discharged failed-interaction breaker work (AT-14)")
	}
	j.reportBreakerWorkDepth()
	depthReported = true
}

// reportBreakerWorkDepth reads the standing depth on its OWN deadline.
//
// Not the drain's: a drain that spent its minute on hung trips would hand this an
// already-expired context, and the gauge would go stale during exactly the failure it
// exists to expose — the reading an operator needs most is the one they would not get.
// It is read on every pass including the ones that drain nothing, so the series
// answers "is the backlog falling" rather than holding its last non-zero value.
//
// A FAILED READ PUBLISHES THE UNKNOWN SENTINEL rather than nothing. Returning on
// the error used to leave the gauge at its last reading, so during a database
// outage the series claimed a depth nobody had measured — the same frozen-gauge
// defect the charge-outbox figures were fixed for, closed by the same convention:
// -1 is never a depth, so a rule on `< 0` is what says the store cannot be read.
func (j *BillingSettlementFinalizerJob) reportBreakerWorkDepth() {
	ctx, cancel := context.WithTimeout(j.jobContext(), 15*time.Second)
	defer cancel()

	pending, err := j.settler.PendingBreakerWork(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("could not read the owed breaker-work depth; it is unmeasured")
		j.metrics.BreakerWorkPending(billingcharge.UnknownCount)
		return
	}
	j.metrics.BreakerWorkPending(pending)
}

// breakerWorkDrainTimeout bounds the whole drain, INDEPENDENTLY of the finalizer pass
// that follows it.
//
// The two share a loop because they share a cadence, and they must not share a
// deadline. A breaker store that hangs would otherwise spend the pass's whole budget
// before the finalizer ran at all — and then every iteration would repeat it,
// starving other customers' abandoned authorizations behind somebody else's route
// protection. The drain gets its own, smaller budget; the sweep always starts with a
// full one.
const breakerWorkDrainTimeout = time.Minute

func (j *BillingSettlementFinalizerJob) sweep() {
	defer recoverSettlementCycle(j.log, &j.panics, j.metrics, finalizerLoop)

	// THE DRAIN COMES FIRST, and does not depend on a finalizer being wired. It
	// used to sit behind the nil check below, so a deployment with a settler and
	// no finalizer never discharged a single owed breaker trip — the rows that
	// say "this route may be mispriced and is still serving" piled up with nothing
	// reading them. The drain guards itself on `j.settler` and runs on its own
	// deadline, so it needs nothing from this pass.
	j.drainBreakerWork()

	if j.finalizer == nil {
		return
	}

	// The UNCERTAIN backlog is AT-11's open alert as a number, so it is the one
	// gauge here that must never freeze: a sweep that cannot list its attempts is
	// a pass during which every UNCERTAIN row is still holding a customer's
	// credit, and a gauge left at the last healthy reading would report that
	// backlog as whatever it was before the outage began. Every exit that did not
	// measure it — the error return below, or a panic inside Sweep — publishes the
	// UNKNOWN sentinel instead. The drain above owns its own gauge the same way.
	backlogReported := false
	defer func() {
		if !backlogReported {
			j.metrics.UncertainBacklog(billingcharge.UnknownCount)
		}
	}()

	// LONGER THAN THE OTHER TWO, because a pass may query a provider per attempt.
	// It is still bounded: an unbounded pass on a large backlog would hold a
	// connection for as long as the slowest provider takes to answer, times the
	// batch.
	//
	// Created AFTER the drain, so it is a fresh five minutes whatever the drain cost.
	ctx, cancel := context.WithTimeout(j.jobContext(), 5*time.Minute)
	defer cancel()

	res, err := j.finalizer.Sweep(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("billing settlement finalizer sweep failed; the UNCERTAIN " +
			"backlog is unmeasured")
		return
	}
	j.metrics.UncertainBacklog(res.Backlog)
	backlogReported = true
	if res.Settled > 0 || res.Claimed > 0 {
		j.log.Info().
			Int("claimed", res.Claimed).
			Int("settled", res.Settled).
			Int("deferred", res.Deferred).
			Int("fenced_out", res.FencedOut).
			Msg("billing settlement finalizer swept")
	}
	if res.Failed > 0 {
		j.log.Error().Int("failed", res.Failed).
			Msg("settlements failed to commit — the customers' holds are still standing; " +
				"inspect billing_attempts.last_error")
	}
	if res.Backlog > 0 {
		reportUncertainBacklogAlert(j.log, res.Backlog, res.Deferred)
	}
}

// ── Reconciler ──────────────────────────────────────────────────────────────

// BillingSettlementReconcilerJob checks the row-level settlement invariants at a
// moving watermark (billing plan §4.4).
//
// It is BEHIND A FLAG, and it is the only one of the three that is: it writes
// nothing but its own cursor, so a deployment can leave it off without changing
// any money behaviour — and turning it on is the cheapest way to find out whether
// the other two are correct. The other two are not optional in the same sense:
// without the dispatcher, settlements never reach billing; without the finalizer,
// abandoned holds never release.
type BillingSettlementReconcilerJob struct {
	// panics counts recovered cycle panics — see recoverSettlementCycle.
	panics     atomic.Uint64
	reconciler *billingsettle.Reconciler
	metrics    SettlementMetrics
	enabled    bool
	interval   time.Duration
	log        zerolog.Logger
	stop       chan struct{}
	stopOnce   sync.Once

	// ctx is cancelled by Stop, and every pass derives its timeout from it so a
	// pass cannot outlive shutdown. See newJobContext.
	ctx       context.Context
	cancelCtx context.CancelFunc
}

// NewBillingSettlementReconcilerJob constructs the job. interval <= 0 falls back
// to 60s: a broken settlement should be noticed within a minute, and the pass is
// proportional to what has settled since the last one rather than to the table.
func NewBillingSettlementReconcilerJob(r *billingsettle.Reconciler, m SettlementMetrics, enabled bool, interval time.Duration, log zerolog.Logger) *BillingSettlementReconcilerJob {
	if interval <= 0 {
		interval = time.Minute
	}
	ctx, cancel := newJobContext()
	return &BillingSettlementReconcilerJob{
		reconciler: r,
		metrics:    settlementMetricsOr(m),
		enabled:    enabled,
		interval:   interval,
		ctx:        ctx,
		cancelCtx:  cancel,
		log:        log.With().Str("component", "billing-settlement-reconciler-job").Logger(),
		stop:       make(chan struct{}),
	}
}

// jobContext returns the cancelled-on-Stop parent, tolerating a zero-valued job.
func (j *BillingSettlementReconcilerJob) jobContext() context.Context {
	if j.ctx == nil {
		return context.Background()
	}
	return j.ctx
}

// PanicCount is the in-process half of recoverSettlementCycle.
func (j *BillingSettlementReconcilerJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

// Start begins the check loop, or logs that it is off.
func (j *BillingSettlementReconcilerJob) Start() {
	if !j.enabled {
		// SAID OUT LOUD, once. A reconciler nobody knows is switched off is
		// indistinguishable from one that keeps finding nothing, and the second is
		// what an operator will assume.
		j.log.Warn().Msg("billing settlement reconciliation is DISABLED " +
			"(TOKAMAK_BILLING_RECONCILE_ENABLED); nothing is checking that every settled " +
			"attempt has exactly one delivered resolution")
		return
	}
	go j.run()
	j.log.Info().Dur("interval", j.interval).Msg("billing settlement reconciler started")
}

// Stop signals the loop to exit.
func (j *BillingSettlementReconcilerJob) Stop() {
	j.stopOnce.Do(func() {
		// Cancel first — see the note on the charge dispatcher's Stop. Cancelled
		// unconditionally, including when the loop never started: a disabled job is
		// still Stop()ped by runJob's defer, and leaking the context would leak the
		// cancel func with it.
		if j.cancelCtx != nil {
			j.cancelCtx()
		}
		if j.enabled {
			j.log.Info().Msg("billing settlement reconciler stopped")
		}
		close(j.stop)
	})
}

func (j *BillingSettlementReconcilerJob) run() {
	j.check()
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			j.check()
		case <-j.stop:
			return
		}
	}
}

// markReconcileStateUnknown publishes the UNKNOWN sentinel on both reconciler
// figures. One write shared by every way a pass can fail to measure — the error
// return and the panic exit — so neither can leave a gauge frozen at a reading
// the pass never took.
func (j *BillingSettlementReconcilerJob) markReconcileStateUnknown() {
	j.metrics.ReconcileState(billingcharge.UnknownCount, billingcharge.UnknownCount)
}

func (j *BillingSettlementReconcilerJob) check() {
	defer recoverSettlementCycle(j.log, &j.panics, j.metrics, reconcilerLoop)

	if j.reconciler == nil {
		return
	}
	// reported records that this pass got as far as publishing its two figures.
	// The same shape as the dispatcher's `measured`: the deferred check runs
	// BEFORE the recovery above (defers unwind in reverse), so a pass that
	// errors out of Check — a pool exhausted, a watermark that cannot be read —
	// or PANICS on a row publishes the UNKNOWN sentinel instead of leaving
	// `tokamak_billing_reconcile_inconsistent` and `_undelivered` at the last
	// clean reading while a real backlog grows. Registered after the nil check
	// on purpose: a deployment with no reconciler has nothing to be unsure about.
	reported := false
	defer func() {
		if !reported {
			j.markReconcileStateUnknown()
		}
	}()
	ctx, cancel := context.WithTimeout(j.jobContext(), 2*time.Minute)
	defer cancel()

	rep, err := j.reconciler.Check(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("billing settlement reconciliation pass failed; " +
			"the settlement consistency figures are unmeasured")
		return
	}
	// TWO FIGURES, not three. The dead-letter depth used to be published from here
	// as well as from the dispatcher, which gave one gauge two writers on different
	// cadences — so its value was whichever loop ran last, and a reconciler pass
	// that read a stale or failed count could overwrite the dispatcher's reading of
	// a real backlog. The dispatcher owns that series now; the reconciler's own view
	// of it is a cross-check and rides on the log line below.
	// Set BEFORE the write, as the dispatcher's `measured` is: the figures are
	// in hand, so a panic inside the gauge write itself must not also publish
	// the sentinel over them from the defer.
	history, err := j.reconciler.CheckHistorical(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("historical reconciliation failed")
		return
	}
	rep.Inconsistent += history.Inconsistent
	rep.Checked += history.Checked
	reported = true
	j.metrics.ReconcileState(rep.Inconsistent, rep.UndeliveredEnvelopes)
	if rep.Clean() {
		j.log.Debug().Int64("checked", rep.Checked).
			Int64("dead_lettered", rep.DeadLettered).
			Msg("billing settlement reconciliation clean")
		return
	}
	// The per-finding pages come from the reconciler itself, which names the ADR
	// clause each one violates. This is the pass-level summary, and it exists
	// because a systemic break produces one finding per row and the COUNT is what
	// says "systemic" rather than "one bad row".
	j.log.Error().
		Int64("checked", rep.Checked).
		Int64("inconsistent", rep.Inconsistent).
		Int64("undelivered", rep.UndeliveredEnvelopes).
		Int64("dead_lettered", rep.DeadLettered).
		Int("reported", len(rep.Findings)).
		Msg("billing settlement reconciliation found inconsistencies; the watermark has NOT " +
			"advanced past them, so they will be re-reported until repaired")
}
