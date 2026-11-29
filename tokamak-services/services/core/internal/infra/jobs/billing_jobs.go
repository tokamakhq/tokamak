package jobs

import (
	"context"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingoutbox"
)

// ── Admission reaper ────────────────────────────────────────────────────────

// BillingAdmissionReaperJob sweeps incomplete admissions on a tick.
//
// It is the process that makes ADR-0002's crash lattice actually recover: an
// attempt whose admission died mid-flight holds a customer's credit until
// something releases it, and nothing else in the system will. The interval is
// therefore a bound on how long a crashed request can keep money reserved.
type BillingAdmissionReaperJob struct {
	// panics counts recovered cycle panics — see recoverCycle.
	panics   atomic.Uint64
	reaper   *billingadmission.Reaper
	interval time.Duration
	log      zerolog.Logger
	stop     chan struct{}
	stopOnce sync.Once

	// mismatches is the billing client's off-protocol counter, and this loop is
	// what turns it into something an operator sees. See the note in sweep().
	mismatches ProtocolMismatchCounter
	// lastMismatches is the total at the previous pass, so the loop reports a
	// DELTA rather than re-announcing a monotonic total every 30 seconds forever.
	lastMismatches int64

	// enabled is the operator's request; pending is what can override it. See
	// pendingWorkDecision.
	enabled bool
	pending PendingWorkCounter

	// ctx is cancelled by Stop, and every sweep derives its timeout from it so a
	// pass cannot outlive shutdown. See newJobContext.
	ctx       context.Context
	cancelCtx context.CancelFunc
}

// ProtocolMismatchCounter reports how many billing answers a client has refused
// as off-protocol (ADR-0001 AZ-31).
//
// It is an interface here rather than the concrete client because this package
// has no business knowing how core talks to billing — and because a nil one has
// to be a working configuration, since the reaper runs in deployments where
// billing is DISABLED.
type ProtocolMismatchCounter interface {
	ProtocolMismatches() int64
}

// NewBillingAdmissionReaperJob constructs the job. interval <= 0 falls back to
// 30s — shorter than the auth-sync dispatcher's 5s would be wasteful (the queue
// is normally empty), and much longer would leave holds outstanding for no reason.
func NewBillingAdmissionReaperJob(
	reaper *billingadmission.Reaper,
	mismatches ProtocolMismatchCounter,
	interval time.Duration,
	enabled bool,
	pending PendingWorkCounter,
	log zerolog.Logger,
) *BillingAdmissionReaperJob {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ctx, cancel := newJobContext()
	return &BillingAdmissionReaperJob{
		reaper:     reaper,
		mismatches: mismatches,
		interval:   interval,
		enabled:    enabled,
		pending:    pending,
		ctx:        ctx,
		cancelCtx:  cancel,
		log:        log.With().Str("component", "billing-admission-reaper-job").Logger(),
		stop:       make(chan struct{}),
	}
}

// PendingWorkCounter reports how much durable work a loop still owes.
//
// It is what makes "disabled" safe. Disabling PRODUCTION is a legitimate
// operator choice; disabling RECOVERY is not, and the two share one flag. A
// deployment that once ran with billing enabled and is then restarted with the
// loops off would otherwise abandon every nonterminal attempt — and for the
// CREDIT_AUTHORIZED ones that means a hold with nothing left running to release
// it — along with every undrained outbox row.
//
// So the flag is a request, not a command: it is honoured only while the durable
// queue is empty, rechecked on a slow tick rather than trusted once at boot.
type PendingWorkCounter interface {
	// Pending returns the number of outstanding items, or an error.
	Pending(ctx context.Context) (int64, error)
}

// probeTimeout bounds one pending-work query. A slow or unreachable database
// must not hold up boot, or wedge the idle watcher.
const probeTimeout = 10 * time.Second

// disabledProbeInterval is how often a switched-off loop re-checks for work it
// would owe.
//
// A ONE-SHOT CHECK AT BOOT IS NOT ENOUGH, and a rolling deploy is the proof: a
// new pod starting with the flag off probes an empty queue and idles; an old pod
// still running with the flag on then commits an attempt and dies before
// draining it. Nothing probes again and the work is abandoned. The same shape
// occurs with a transaction that was uncommitted at probe time, with
// mixed-configuration replicas, and with an outbox item becoming eligible again
// after another worker's claim lapses.
//
// Five minutes because this is a safety net, not a queue drain: it exists to
// notice that the assumption "nothing to do" has stopped being true. Once it
// does find work, the real loop takes over at its own interval.
//
// The cost per tick is the probe's, and for the reaper that is three counts
// whose predicates match the partial indexes the schema installs, so the planner is
// ELIGIBLE to answer each from an index rather than scanning a mostly-SETTLED
// table. Eligible, not guaranteed: whether it is index-only also depends on
// planning and visibility-map coverage.
const disabledProbeInterval = 5 * time.Minute

// pendingWorkDecision reports whether a switched-off loop must run after all.
//
// FAIL-SAFE DIRECTION: if the probe cannot answer, the loop RUNS. An unreadable
// queue is not evidence of an empty one, and the cost of running needlessly is a
// query per tick, while the cost of wrongly staying idle is durable work — for
// CREDIT_AUTHORIZED attempts, a customer's credit — that nothing will resolve.
func pendingWorkDecision(pending PendingWorkCounter, log zerolog.Logger, what string) bool {
	if pending == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	n, err := pending.Pending(ctx)
	switch {
	case err != nil:
		log.Warn().Err(err).
			Msgf("%s is disabled but its pending-work probe failed; running anyway "+
				"because an unreadable queue is not an empty one", what)
		return true
	case n > 0:
		log.Error().Int64("pending", n).
			Msgf("%s is disabled by configuration but %d item(s) of durable work remain; "+
				"running anyway — recovery cannot be disabled while it is still owed. "+
				"Set TOKAMAK_BILLING_JOBS_ENABLED=true until the queue drains", what, n)
		return true
	case n < 0:
		// A negative count is a broken probe, not an empty queue.
		log.Warn().Int64("pending", n).
			Msgf("%s got a negative pending count from its probe; running anyway", what)
		return true
	default:
		return false
	}
}

// awaitWork blocks until a disabled loop discovers work it owes, returning false
// if the process is shutting down first.
//
// This is what closes the rolling-deploy race: the check repeats for the life of
// the process instead of happening once at boot.
//
// The stop checks here are an OPTIMISATION, not the shutdown guarantee. Any
// check-then-act has a window — Stop() can land between the check and run()
// entering its first pass — so the guarantee comes from the pass context being
// derived from a context Stop() cancels (see newJobContext). These checks just
// avoid starting a pass that would immediately abort.
func awaitWork(stop <-chan struct{}, pending PendingWorkCounter, log zerolog.Logger, what string) bool {
	if stopped(stop) {
		return false
	}
	if pendingWorkDecision(pending, log, what) {
		return !stopped(stop)
	}
	if pending == nil {
		log.Info().Msgf("%s not started (disabled, and it has no way to detect outstanding work)", what)
		return false
	}

	log.Info().Dur("recheck", disabledProbeInterval).
		Msgf("%s is idle (disabled, nothing outstanding); it will keep watching for work "+
			"it would owe, because another pod may still be producing", what)

	ticker := time.NewTicker(disabledProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return false
		case <-ticker.C:
			if pendingWorkDecision(pending, log, what) {
				return !stopped(stop)
			}
		}
	}
}

// stopped reports whether the shutdown channel has been closed, without blocking.
func stopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// newJobContext returns the context every pass of a billing loop derives from,
// and the cancel its Stop must call.
//
// THIS IS THE SHUTDOWN GUARANTEE, and a stop-channel check cannot be. run()
// performs its first sweep or drain BEFORE it ever selects on the stop channel,
// so a watcher that observed the channel open, lost the race to Stop(), and then
// entered run() would begin a pass the process is trying to end — and hold the
// exit open for that pass's whole timeout. Adding another check before run()
// only narrows the window; it cannot close it.
//
// Deriving each pass from a cancelled-on-Stop parent closes it instead of
// narrowing it: a pass that starts after Stop() gets an already-cancelled
// context and returns at once, whichever order the goroutines happened to run in.
func newJobContext() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

// Start begins the sweep loop, or — when disabled — a watcher that starts it if
// outstanding work ever appears.
func (j *BillingAdmissionReaperJob) Start() {
	if j.enabled {
		go j.run()
		j.log.Info().Dur("interval", j.interval).Msg("billing admission reaper started")
		return
	}
	go func() {
		if !awaitWork(j.stop, j.pending, j.log, "billing admission reaper") {
			return
		}
		j.log.Info().Dur("interval", j.interval).
			Msg("billing admission reaper started (forced by outstanding work)")
		j.run()
	}()
}

// Stop signals the loop to exit.
//
// sync.Once, unlike the auth-sync job's bare close(): a double Stop there panics,
// and a panic during shutdown can mask the error that caused the shutdown.
func (j *BillingAdmissionReaperJob) Stop() {
	j.stopOnce.Do(func() {
		// Cancel BEFORE closing the channel. A pass already running, or one that
		// wins the race to start, aborts on the context rather than running to its
		// 60s timeout and holding up shutdown.
		if j.cancelCtx != nil {
			j.cancelCtx()
		}
		close(j.stop)
		j.log.Info().Msg("billing admission reaper stopped")
	})
}

// jobContext returns the cancelled-on-Stop parent, tolerating a zero-valued job
// so a test that builds one by hand does not panic.
func (j *BillingAdmissionReaperJob) jobContext() context.Context {
	if j.ctx == nil {
		return context.Background()
	}
	return j.ctx
}

func (j *BillingAdmissionReaperJob) run() {
	// Sweep immediately: the attempts most in need of compensation are the ones
	// stranded by the restart that just happened.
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

// recoverCycle keeps one poisoned record from taking down all of core.
//
// An unrecovered panic in a goroutine kills the PROCESS, and core is serving
// gateway traffic in the same one. These loops read externally-sourced provider
// and attempt data, which is exactly the case the sibling jobs
// (org_provisioning_driver_job, usage_partition_job) already wrap for. The
// panic is COUNTED as well as logged, so "this loop is crash-looping on one bad
// row" is a number rather than an exercise in log archaeology.
func (j *BillingAdmissionReaperJob) recoverCycle() {
	r := recover()
	if r == nil {
		return
	}
	j.log.Error().
		Interface("panic", r).
		Uint64("panics_total", j.panics.Add(1)).
		Str("stack", string(debug.Stack())).
		Msg("PAGE: billing cycle panicked; the cycle was abandoned and the loop continues")
}

// PanicCount is the observable half of recoverCycle.
func (j *BillingAdmissionReaperJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

func (j *BillingAdmissionReaperJob) sweep() {
	defer j.recoverCycle()

	if j.reaper == nil {
		return
	}
	ctx, cancel := context.WithTimeout(j.jobContext(), 60*time.Second)
	defer cancel()

	res, err := j.reaper.Sweep(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("billing admission reaper sweep failed")
		return
	}
	if res.Cancelled > 0 || res.Stranded > 0 || res.StrandsRetried > 0 {
		j.log.Info().
			Int("cancelled", res.Cancelled).
			Int("stranded", res.Stranded).
			Int("strands_retried", res.StrandsRetried).
			Int("skipped", res.Skipped).
			Msg("billing admission reaper swept")
	}
	if res.Failed > 0 {
		// A compensation that keeps failing is a customer's credit staying
		// reserved, so it is an error-level fact rather than a counter.
		j.log.Error().Int("failed", res.Failed).
			Msg("billing compensations failed — holds may still be outstanding; " +
				"inspect billing_attempts.last_error")
	}
	if res.Uncertain > 0 {
		reportUncertainBacklogSeen(j.log, res.Uncertain)
	}
	j.reportProtocolMismatches()
}

// reportProtocolMismatches surfaces the billing client's off-protocol counter on
// the sweep tick.
//
// The client already alerts at the MOMENT of a mismatch, which is what pages. This
// is the standing count, and it exists because the two answer different questions:
// the per-mismatch line says "this one answer was wrong" and can be lost in a log
// rotation, while a rising total says "the peer is still wrong" — and a peer whose
// codes have drifted does not heal itself, so somebody has to keep being told.
//
// It reports the DELTA since the previous pass rather than the total, so a single
// transient mismatch does not re-announce itself every interval for the life of
// the process. The total travels with it, because the delta alone cannot say
// whether this is the first or the thousandth.
func (j *BillingAdmissionReaperJob) reportProtocolMismatches() {
	if j.mismatches == nil {
		return
	}
	total := j.mismatches.ProtocolMismatches()
	if total <= j.lastMismatches {
		return
	}
	since := total - j.lastMismatches
	j.lastMismatches = total
	j.log.Error().
		Int64("since_last_sweep", since).
		Int64("total", total).
		Msg("billing answered outside the ADR-0001 protocol — every one of these was failed " +
			"closed with 503 and left its obligation owed, so a rising count means holds are " +
			"not being released and alarms are not being raised (AZ-31)")
}

// ── Lifecycle outbox dispatcher ─────────────────────────────────────────────

// BillingLifecycleDispatcherJob drains the org-lifecycle outbox.
//
// It is a thin adaptation of AuthSyncDispatcherJob, and the differences are all
// in the dispatcher rather than here: the gate that keeps it inert while billing
// is DISABLED, and the absence of a permanent-rejection path (BS-17 makes these
// facts, which billing has no lawful reason to refuse forever).
type BillingLifecycleDispatcherJob struct {
	// panics counts recovered cycle panics — see recoverCycle.
	panics     atomic.Uint64
	dispatcher *billingoutbox.Dispatcher
	interval   time.Duration
	log        zerolog.Logger
	stop       chan struct{}
	stopOnce   sync.Once

	enabled bool
	pending PendingWorkCounter

	// ctx is cancelled by Stop; every drain derives its timeout from it.
	ctx       context.Context
	cancelCtx context.CancelFunc
}

// NewBillingLifecycleDispatcherJob constructs the job. interval <= 0 falls back
// to 5s, matching the auth-sync dispatcher: a lifecycle fact should reach billing
// within seconds of the org write, so a subject's state is never stale for long.
func NewBillingLifecycleDispatcherJob(
	dispatcher *billingoutbox.Dispatcher,
	interval time.Duration,
	enabled bool,
	pending PendingWorkCounter,
	log zerolog.Logger,
) *BillingLifecycleDispatcherJob {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ctx, cancel := newJobContext()
	return &BillingLifecycleDispatcherJob{
		dispatcher: dispatcher,
		interval:   interval,
		enabled:    enabled,
		pending:    pending,
		ctx:        ctx,
		cancelCtx:  cancel,
		log:        log.With().Str("component", "billing-lifecycle-dispatcher-job").Logger(),
		stop:       make(chan struct{}),
	}
}

// Start begins the drain loop, or — when disabled — a watcher that starts it if
// the outbox is ever non-empty.
//
// The watcher matters more here than for the reaper: emission is gated by the
// same flag, so turning it off stops production in THIS process, but a pod that
// still has it on keeps appending, and rows already in the outbox have to be
// delivered by somebody.
func (j *BillingLifecycleDispatcherJob) Start() {
	if j.enabled {
		go j.run()
		j.log.Info().Dur("interval", j.interval).Msg("billing lifecycle dispatcher started")
		return
	}
	go func() {
		if !awaitWork(j.stop, j.pending, j.log, "billing lifecycle dispatcher") {
			return
		}
		j.log.Info().Dur("interval", j.interval).
			Msg("billing lifecycle dispatcher started (forced by outstanding work)")
		j.run()
	}()
}

// Stop signals the loop to exit.
func (j *BillingLifecycleDispatcherJob) Stop() {
	j.stopOnce.Do(func() {
		// Cancel before closing, for the same reason as the reaper: a drain that
		// wins the race to start must abort rather than run out its timeout.
		if j.cancelCtx != nil {
			j.cancelCtx()
		}
		close(j.stop)
		j.log.Info().Msg("billing lifecycle dispatcher stopped")
	})
}

// jobContext returns the cancelled-on-Stop parent.
func (j *BillingLifecycleDispatcherJob) jobContext() context.Context {
	if j.ctx == nil {
		return context.Background()
	}
	return j.ctx
}

func (j *BillingLifecycleDispatcherJob) run() {
	// Drain immediately so events stranded across a restart are delivered without
	// waiting a full interval.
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

// recoverCycle keeps one poisoned record from taking down all of core.
//
// An unrecovered panic in a goroutine kills the PROCESS, and core is serving
// gateway traffic in the same one. These loops read externally-sourced provider
// and attempt data, which is exactly the case the sibling jobs
// (org_provisioning_driver_job, usage_partition_job) already wrap for. The
// panic is COUNTED as well as logged, so "this loop is crash-looping on one bad
// row" is a number rather than an exercise in log archaeology.
func (j *BillingLifecycleDispatcherJob) recoverCycle() {
	r := recover()
	if r == nil {
		return
	}
	j.log.Error().
		Interface("panic", r).
		Uint64("panics_total", j.panics.Add(1)).
		Str("stack", string(debug.Stack())).
		Msg("PAGE: billing cycle panicked; the cycle was abandoned and the loop continues")
}

// PanicCount is the observable half of recoverCycle.
func (j *BillingLifecycleDispatcherJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

func (j *BillingLifecycleDispatcherJob) dispatch() {
	defer j.recoverCycle()

	if j.dispatcher == nil {
		return
	}
	ctx, cancel := context.WithTimeout(j.jobContext(), 60*time.Second)
	defer cancel()

	res, err := j.dispatcher.DispatchPending(ctx)
	if err != nil {
		j.log.Warn().Err(err).Msg("billing lifecycle dispatch cycle failed")
		return
	}
	if res.Skipped {
		// Billing is DISABLED. Events accumulate on purpose: the backlog IS the org
		// lifecycle billing will need when an operator enables it, and BS-16a's
		// version check makes replaying it from the beginning safe.
		j.log.Debug().Msg("billing lifecycle delivery is disabled; events are accumulating")
		return
	}
	if res.Delivered > 0 {
		j.log.Debug().Int("delivered", res.Delivered).Msg("billing lifecycle events delivered")
	}
	if res.Deferred > 0 {
		j.log.Warn().Int("deferred", res.Deferred).Int64("pending", res.Pending).
			Msg("billing lifecycle events deferred — inspect billing_outbox.last_error")
	}
}
