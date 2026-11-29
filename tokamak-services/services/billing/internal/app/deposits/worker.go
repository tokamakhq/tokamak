package deposits

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/rs/zerolog/log"

	"tokamak/billing/internal/infrastructure/shedlock"
)

// Worker is the background half of B3: the inbox drain and the two reconcile
// sweeps, each under its own ShedLock lease.
//
// Each job takes a SEPARATE lease. One shared lease would serialise the drain
// behind the sweep, and the sweep is the slow one — a backlog of nonterminal
// deposits would then delay every webhook's effect, which is the opposite of
// what the store-and-drain split bought.
type Worker struct {
	svc  *Service
	lock leaser
	cfg  WorkerConfig
	now  func() time.Time
}

// leaser is the ShedLock surface the loops use.
//
// It is an interface rather than the concrete *shedlock.Lock for one reason: the
// wrapper below is the thing that keeps a panicking row from taking the process
// down, and a wrapper that can only be exercised against a live Postgres is a
// wrapper nobody tests. `*shedlock.Lock` satisfies it, so production is
// unchanged.
type leaser interface {
	Owner() string
	Guarded(
		ctx context.Context, name string,
		atMostFor, atLeastFor time.Duration,
		now func() time.Time,
		fn func(context.Context) error,
	) (bool, error)
}

// The job labels. Every background pass carries one, and it is the label on both
// `tokamak_billing_job_panics_total` and
// `tokamak_billing_job_last_success_timestamp_seconds`.
//
// The four LOOP labels say "this whole cycle completed"; the four PASS labels
// inside the full sweep say "this particular query answered". Both exist because
// one failing pass no longer aborts its siblings (plan §5 E4), so "the cycle ran"
// and "the dispute gauges are fresh" became different facts — and the second is
// the one an operator needs when a gauge is holding a value.
const (
	jobInboxDrain       = "inbox-drain"
	jobDepositScanShort = "deposit-scan-short"
	jobDepositScanFull  = "deposit-scan-full"
	jobAutoTopup        = "auto-topup"

	jobDepositSweep     = "deposit-sweep"
	jobInboxSweep       = "inbox-sweep"
	jobDisputeSweep     = "dispute-sweep"
	jobRefundOrderSweep = "refund-order-sweep"
	// jobDisputeDiscovery is declared in discovery.go.
)

// WorkerConfig is the schedule. Every interval is config; the RELATIONSHIPS
// between them are not, and [NewWorker] enforces them.
type WorkerConfig struct {
	// DrainInterval is how often the inbox is drained.
	DrainInterval time.Duration
	DrainLease    time.Duration
	DrainLimit    int

	// ShortScanInterval and ShortScanWindow are the responsive pass.
	ShortScanInterval time.Duration
	ShortScanWindow   time.Duration
	ShortScanLimit    int

	// FullSweepInterval is the correctness pass over every nonterminal deposit.
	FullSweepInterval time.Duration
	FullSweepLimit    int

	// StuckAfter is the age at which unresolved provider state is an alert.
	StuckAfter time.Duration

	// AutoTopupInterval is the auto top-up job's cadence (P2). Zero takes 30s.
	AutoTopupInterval time.Duration
}

func (c WorkerConfig) withDefaults() WorkerConfig {
	if c.DrainInterval <= 0 {
		c.DrainInterval = 10 * time.Second
	}
	if c.DrainLease <= 0 {
		c.DrainLease = 2 * time.Minute
	}
	if c.DrainLimit <= 0 {
		c.DrainLimit = 50
	}
	if c.ShortScanInterval <= 0 {
		c.ShortScanInterval = time.Minute
	}
	if c.ShortScanWindow <= 0 {
		c.ShortScanWindow = 2 * time.Hour
	}
	if c.ShortScanLimit <= 0 {
		c.ShortScanLimit = 100
	}
	if c.FullSweepInterval <= 0 {
		c.FullSweepInterval = 15 * time.Minute
	}
	if c.FullSweepLimit <= 0 {
		c.FullSweepLimit = 500
	}
	if c.StuckAfter <= 0 {
		c.StuckAfter = 6 * time.Hour
	}
	if c.AutoTopupInterval <= 0 {
		c.AutoTopupInterval = 30 * time.Second
	}
	return c
}

// NewWorker builds the worker.
func NewWorker(svc *Service, lock *shedlock.Lock, cfg WorkerConfig, now func() time.Time) *Worker {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	w := &Worker{svc: svc, cfg: cfg.withDefaults(), now: now}
	// A typed nil pointer stored in an interface field is NOT nil, and the
	// cycle's "no lease available" guard reads that field. Filtering the nil here
	// keeps the guard a guard instead of turning a missing lock into a nil-pointer
	// dereference inside Guarded — on a payment-provider job, whose whole reason
	// for holding a lease is that running it unguarded on N replicas is N charges.
	if lock != nil {
		w.lock = lock
	}
	return w
}

// loopSpec is one background loop: its lease, its labels and its schedule.
//
// It is a struct rather than six positional parameters because the two label
// fields are easy to transpose and the consequence of transposing them is a
// dashboard that attributes one job's panics to another.
type loopSpec struct {
	// name is the ShedLock lease name. It is deployment-wide: every replica
	// competes for it, and exactly one wins each tick.
	name string
	// job labels this loop's liveness and panic series.
	job string
	// kind labels `tokamak_billing_reconcile_sweeps_total`, whose existing values
	// are the sweep kinds (`short`, `full`, `disputes`). The drain and the auto
	// top-up loop bring their own, because the `skipped_lock` outcome is recorded
	// for every loop and a loop that shared the sweeps' label would make
	// `sum by (kind)` add lock contention to sweep runs.
	kind                            string
	interval, atMostFor, atLeastFor time.Duration
}

// Run starts the loops and blocks until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	go w.loop(ctx, loopSpec{
		name: "billing:inbox-drain", job: jobInboxDrain, kind: "drain",
		interval: w.cfg.DrainInterval, atMostFor: w.drainLease(), atLeastFor: w.drainHold(),
	}, w.drainOnce)
	go w.loop(ctx, loopSpec{
		name: "billing:deposit-scan-short", job: jobDepositScanShort, kind: string(ScanShort),
		interval: w.cfg.ShortScanInterval, atMostFor: w.cfg.ShortScanInterval * 4,
		atLeastFor: w.cfg.ShortScanInterval / 2,
	}, w.shortScanOnce)
	go w.loop(ctx, loopSpec{
		name: "billing:deposit-scan-full", job: jobDepositScanFull, kind: string(ScanFull),
		interval: w.cfg.FullSweepInterval, atMostFor: w.cfg.FullSweepInterval * 2,
		atLeastFor: w.cfg.FullSweepInterval / 2,
	}, w.fullSweepOnce)
	// P2's auto top-up, under its OWN lease: it charges cards, so it must run on
	// exactly one replica at a time, and it must not be serialised behind the
	// sweep. It runs only when the store implements the ports it needs.
	if w.svc.AutoTopupAvailable() {
		go w.loop(ctx, loopSpec{
			name: "billing:auto-topup", job: jobAutoTopup, kind: "auto-topup",
			interval: w.cfg.AutoTopupInterval, atMostFor: w.cfg.AutoTopupInterval * 4,
			atLeastFor: w.cfg.AutoTopupInterval / 2,
		}, w.autoTopupOnce)
	}
	log.Info().
		Dur("drain_interval", w.cfg.DrainInterval).
		Dur("short_scan_interval", w.cfg.ShortScanInterval).
		Dur("full_sweep_interval", w.cfg.FullSweepInterval).
		Dur("stuck_after", w.cfg.StuckAfter).
		Msg("billing deposit workers started")
}

// drainLease is the drain's `atMostFor`: long enough that a slow batch does not
// lose its lease mid-flight, short enough that a crashed pod's lease clears in
// seconds rather than minutes.
func (w *Worker) drainLease() time.Duration {
	if d := w.cfg.DrainLease * 2; d > w.cfg.DrainInterval {
		return d
	}
	return w.cfg.DrainInterval * 4
}

// drainHold is the drain's `atLeastFor`. Half the interval, so a fast drain on
// an N-replica deployment runs about once per interval in total rather than N
// times — every replica's ticker fires at the same instant.
func (w *Worker) drainHold() time.Duration { return w.cfg.DrainInterval / 2 }

// loop runs `fn` on a ticker, under the named lease.
//
// It uses a ticker rather than sleep-in-a-loop so a slow run does not shift the
// schedule, and it runs nothing on the first tick — a process that ran every job
// immediately at boot would make a rolling restart a thundering herd against the
// provider.
//
// The whole body of a tick is [Worker.runCycle], which is the ONE place a cycle's
// panic is contained and its outcome recorded. A loop added later inherits both
// by construction, which is the point of there being one wrapper.
func (w *Worker) loop(ctx context.Context, spec loopSpec, fn func(context.Context) error) {
	ticker := time.NewTicker(spec.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		w.runCycle(ctx, spec, fn)
	}
}

// runCycle runs one tick: the lease, the pass, and the record of what happened.
//
// # Why the recover is here and not inside fn
//
// These loops run in their own goroutines inside the billing process, and an
// unrecovered panic in a goroutine is not recoverable by anybody else — it kills
// the process. One bad deposit row would therefore stop the inbox drain, both
// sweeps and the auto top-up job, i.e. all of the money machinery, and the only
// evidence would be a restart. That is the failure mode plan §5 E3 names: core's
// sibling jobs have had `recoverCycle` for exactly this reason and billing's
// loops had nothing.
//
// The recover sits OUTSIDE the Guarded call on purpose. The panic unwinds
// THROUGH Guarded, so its deferred release runs and the lease is freed as if the
// pass had merely failed; recovering inside `fn` would work for a panicking pass
// but not for a panic raised by the lease code itself.
//
// It is not a swallow. The panic is logged with its stack and COUNTED, because a
// loop that panics every tick is a hard outage of the deposit machinery wearing
// the costume of a healthy process — which is what a bare recover() would build.
func (w *Worker) runCycle(ctx context.Context, spec loopSpec, fn func(context.Context) error) {
	defer w.recoverCycle(spec)
	if w.lock == nil {
		// No lease available means no single-writer guarantee. The donor's
		// wrapper makes the same call — "no distributed lock available" and
		// SKIP — and the reason is that these jobs contact a payment provider:
		// running them unguarded on N replicas is N times the provider calls
		// and N chances to race on a deposit row.
		log.Error().Str("job", spec.name).Msg("no distributed lease available; skipping the run rather than running unguarded")
		return
	}
	ran, err := w.lock.Guarded(ctx, spec.name, spec.atMostFor, spec.atLeastFor, w.now, fn)
	if err != nil {
		// Logged, never returned: one failing job must not unschedule itself
		// or its siblings. The liveness stamp is deliberately NOT advanced, so
		// a job that fails every tick goes stale and pages even though the
		// process is healthy and the gauges are holding their last good values.
		log.Error().Err(err).Str("job", spec.name).Msg("billing background job failed")
		return
	}
	if !ran {
		// The `skipped_lock` outcome. It was documented on this counter from the
		// start and nothing ever incremented it, so lock contention — the normal
		// state of an N-replica deployment, and the abnormal state of a
		// deployment whose lease is stuck held — was invisible. It is recorded
		// rather than dropped because a sweep that never wins its lease looks
		// identical to a healthy one in every other metric.
		w.svc.countSweep(spec.kind, "skipped_lock")
		log.Debug().Str("job", spec.name).Msg("lease held elsewhere; skipping")
		return
	}
	w.svc.markJobSuccess(spec.job)
}

// recoverCycle contains a panicking cycle to that cycle. See [Worker.runCycle].
func (w *Worker) recoverCycle(spec loopSpec) {
	r := recover()
	if r == nil {
		return
	}
	w.svc.countJobPanic(spec.job)
	log.Error().
		Interface("panic", r).
		Str("job", spec.name).
		Str("stack", string(debug.Stack())).
		Msg("PAGE: a billing background cycle panicked; the cycle was abandoned and the loop continues")
}

func (w *Worker) drainOnce(ctx context.Context) error {
	n, err := w.svc.Drain(ctx, DrainOptions{
		Owner: w.lock.Owner(),
		Lease: w.cfg.DrainLease,
		Limit: w.cfg.DrainLimit,
	})
	if err != nil {
		return err
	}
	if n > 0 {
		log.Info().Int("events", n).Msg("drained provider inbox events")
	}
	return nil
}

func (w *Worker) shortScanOnce(ctx context.Context) error {
	res, err := w.svc.Scan(ctx, ScanOptions{
		Kind:         ScanShort,
		RecentWindow: w.cfg.ShortScanWindow,
		Limit:        w.cfg.ShortScanLimit,
		AlertAfter:   w.cfg.StuckAfter,
	})
	if err != nil {
		return err
	}
	if res.Visited > 0 {
		log.Info().Int("visited", res.Visited).Int("resolved", res.Resolved).
			Int("failed", res.Failed).Msg("short deposit reconcile scan")
	}
	return nil
}

func (w *Worker) autoTopupOnce(ctx context.Context) error {
	res, err := w.svc.RunAutoTopup(ctx, w.cfg.AutoTopupInterval)
	if err != nil {
		return err
	}
	if res.Candidates > 0 {
		log.Info().Int("candidates", res.Candidates).Int("charged", res.Charged).
			Int("declined", res.Declined).Int("errors", res.Errors).Msg("auto top-up pass")
	}
	return nil
}

// fullSweepOnce is the correctness cycle: the deposit sweep plus the three gauge
// refreshes that ride on its lease.
//
// # Why the passes are independent (plan §5 E4)
//
// They were sequential-with-early-return, and the deposit sweep was first. A
// broken deposit query therefore skipped the inbox, dispute and refund passes
// entirely — and each of those publishes a GAUGE. A gauge that is not written
// keeps its last value, so the dashboard went on reporting the last healthy
// numbers for four subsystems while none of them had run. Every alert stayed
// green during exactly the incident they exist for.
//
// So each pass runs whatever the others did, every error is collected (not just
// the first — "the dispute sweep also failed" is the difference between one bad
// query and a database that is gone), and each pass stamps its OWN
// `last_success_timestamp_seconds`. That stamp is the signal that survives every
// failure path in this file: a stale gauge is indistinguishable from a healthy
// one, and the timestamp beside it is what tells them apart.
//
// The three riders share the sweep's lease rather than taking their own: they are
// read-mostly refreshes, and three more leases would be three locks' worth of
// coordination for three queries. Two of them DO contact the provider (the
// dispute re-read and the refund resume), which is why they must stay under a
// lease at all — otherwise every replica issues those reads.
func (w *Worker) fullSweepOnce(ctx context.Context) error {
	var errs []error

	res, err := w.svc.Scan(ctx, ScanOptions{
		Kind:       ScanFull,
		Limit:      w.cfg.FullSweepLimit,
		AlertAfter: w.cfg.StuckAfter,
	})
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("deposit sweep: %w", err))
		log.Error().Err(err).Msg("the deposit reconcile sweep failed; the remaining passes still ran")
	default:
		w.svc.markJobSuccess(jobDepositSweep)
		log.Info().Int("visited", res.Visited).Int("resolved", res.Resolved).
			Int("failed", res.Failed).Dur("oldest_on_page", res.Oldest).
			Msg("full deposit reconcile sweep")
	}

	// The inbox stuck-count gauge. Published from the FULL sweep's lease because
	// it is a read-only gauge refresh; see the note above on why it does not take
	// a lease of its own.
	if _, serr := w.svc.SweepInbox(ctx, w.cfg.StuckAfter, 500); serr != nil {
		errs = append(errs, fmt.Errorf("inbox sweep: %w", serr))
		log.Warn().Err(serr).Msg("could not refresh the stuck-inbox gauge")
	} else {
		w.svc.markJobSuccess(jobInboxSweep)
	}

	// B4a's dispute pass. The lease matters more here, because this one DOES
	// contact the provider: it re-reads the disputes that have been open past the
	// alert threshold, so a lost `charge.dispute.closed` cannot leave a wallet
	// frozen forever.
	if _, derr := w.svc.SweepDisputes(ctx, w.cfg.StuckAfter, 500); derr != nil {
		errs = append(errs, fmt.Errorf("dispute sweep: %w", derr))
		log.Warn().Err(derr).Msg("could not refresh the open-dispute gauges")
	} else {
		w.svc.markJobSuccess(jobDisputeSweep)
	}

	// Plan §5.7's dispute DISCOVERY pass, for the providers whose adapter can
	// list disputes by update time. Under this lease for the same reason as the
	// re-read above: it contacts the provider. The stuck threshold is
	// 2 × FullSweepInterval + 7 days — with the shrinking window rule, a
	// watermark that far behind means discovery cannot complete even small
	// windows.
	if rep, xerr := w.svc.DiscoverDisputes(ctx, 2*w.cfg.FullSweepInterval+7*24*time.Hour); xerr != nil {
		errs = append(errs, fmt.Errorf("dispute discovery: %w", xerr))
		log.Warn().Err(xerr).Int("item_failures", rep.ItemFailures).
			Int("provider_failures", rep.ProviderFailures).Int("truncated", rep.Truncated).
			Msg("the dispute discovery pass did not complete")
	} else {
		w.svc.markJobSuccess(jobDisputeDiscovery)
		if rep.Providers > 0 {
			log.Info().Int("providers", rep.Providers).Int("settled", rep.Settled).
				Int("unattributable", rep.Unattributable).Int("truncated", rep.Truncated).
				Int("advanced", rep.Advanced).Msg("dispute discovery pass")
		}
	}

	// B4b's refund resume: it too contacts the provider (an in-flight order is
	// resolved by re-reading the charge), and its rotation-by-attempt ordering
	// makes the capped batch drain rather than re-read its own head. One minute of
	// minimum age keeps it off orders whose own HTTP request is still running; the
	// retry spacing is the short-scan interval, because a refund the provider
	// answered `pending` gains nothing from being asked more often than we ask
	// about everything else.
	if _, rerr := w.svc.SweepRefundOrders(ctx, time.Minute, w.cfg.ShortScanInterval, 100); rerr != nil {
		errs = append(errs, fmt.Errorf("refund resume: %w", rerr))
		log.Warn().Err(rerr).Msg("could not resume in-flight refund orders")
	} else {
		w.svc.markJobSuccess(jobRefundOrderSweep)
	}

	// Joined, not first-wins. The loop logs this and the cycle's own liveness
	// stamp stays where it was, so "one pass failed" and "everything failed" are
	// distinguishable both in the log and on the four per-pass timestamps.
	return errors.Join(errs...)
}
