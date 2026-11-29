package jobs

import (
	"context"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/orgprovisioning"
)

// OrgProvisioningDriverJob polls auth's provisioning-intent API and drives each
// intent forward as the facts become durable (billing subject contract §2.3).
//
// GATED OFF BY DEFAULT. ORG_PROVISIONING_ENABLED must be true, matching the
// same flag on the auth side. With it false the job starts, logs why it is not
// running, and does nothing — rather than being absent from the wiring, so a
// misconfigured deployment produces a log line instead of silence.
//
// The endpoints it calls ship on the A2b branch. Enabling this before A2b is
// deployed makes every cycle fail its List call with a 404-shaped transient
// error; the job logs and retries, and nothing else is affected.
type OrgProvisioningDriverJob struct {
	driver   *orgprovisioning.Driver
	enabled  bool
	interval time.Duration
	log      zerolog.Logger
	stop     chan struct{}
	stopOnce sync.Once
	// panics counts recovered cycle panics for the lifetime of the process.
	// See drive/recoverCycle: a recovered panic must be COUNTED as well as
	// logged, so "this loop is crash-looping on one poisoned intent" is a
	// number and not an exercise in log archaeology.
	panics atomic.Uint64
}

// NewOrgProvisioningDriverJob constructs the job. interval <= 0 falls back to
// 15s: the intents it drives gate a credential the user is waiting on, and
// PP-5's deadline is 15 minutes, so a slow tick would spend the whole budget
// on polling latency.
func NewOrgProvisioningDriverJob(driver *orgprovisioning.Driver, enabled bool, interval time.Duration, log zerolog.Logger) *OrgProvisioningDriverJob {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	return &OrgProvisioningDriverJob{
		driver:   driver,
		enabled:  enabled,
		interval: interval,
		log:      log.With().Str("component", "org-provisioning-driver-job").Logger(),
		stop:     make(chan struct{}),
	}
}

// Start kicks off the drive loop, unless the feature is off or the driver is
// unwired.
func (j *OrgProvisioningDriverJob) Start() {
	if j == nil {
		return
	}
	if !j.enabled {
		j.log.Info().Msg("org provisioning driver disabled (ORG_PROVISIONING_ENABLED=false)")
		return
	}
	if !j.driver.Configured() {
		// Enabled but unwired is a misconfiguration, not a quiet no-op: the
		// operator asked for personal-org provisioning and would otherwise
		// see keys stuck at 503 with nothing explaining it.
		j.log.Error().Msg("org provisioning driver enabled but not configured; check AUTH_SERVICE_URL and TOKAMAK_AUTH_SERVICE_TOKEN")
		return
	}
	go j.run()
	j.log.Info().Dur("interval", j.interval).Msg("org provisioning driver job started")
}

// Stop signals the loop to exit. Safe to call when Start declined to run, and
// safe to call twice — runJob's deferred Stop fires for a job whose Start was
// a no-op.
func (j *OrgProvisioningDriverJob) Stop() {
	if j == nil {
		return
	}
	j.stopOnce.Do(func() {
		close(j.stop)
		if j.enabled {
			j.log.Info().Msg("org provisioning driver job stopped")
		}
	})
}

func (j *OrgProvisioningDriverJob) run() {
	// Drive immediately so intents stranded across a restart are picked up
	// without waiting a full interval — they are inside a 15-minute deadline.
	j.drive()

	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			j.drive()
		case <-j.stop:
			return
		}
	}
}

// PanicCount reports how many cycles have panicked and been recovered. It is
// the observable half of recoverCycle — jobs has no metrics registry to reach
// (core's is private to bootstrap/runtime), so this accessor plus the error log
// is the whole surface.
func (j *OrgProvisioningDriverJob) PanicCount() uint64 {
	if j == nil {
		return 0
	}
	return j.panics.Load()
}

// recoverCycle contains a panicking cycle to that cycle.
//
// Without it a single malformed intent takes the WHOLE CORE PROCESS down: the
// loop runs in its own goroutine, and an unrecovered panic in a goroutine is
// not recoverable by anyone else — it kills the program, including the gateway
// traffic core is serving. Skipping one 15-second cycle is strictly better than
// that, and the intent that caused it is still there next tick, so nothing is
// silently dropped.
//
// It is NOT a swallow. The panic is logged at error level with its stack and
// counted, because a loop that panics every cycle is a hard outage of
// provisioning wearing the costume of a healthy process — the one failure mode
// a bare recover() would create.
func (j *OrgProvisioningDriverJob) recoverCycle() {
	r := recover()
	if r == nil {
		return
	}
	j.log.Error().
		Interface("panic", r).
		Uint64("panics_total", j.panics.Add(1)).
		Str("stack", string(debug.Stack())).
		Msg("PAGE: org provisioning cycle panicked; the cycle was abandoned and the loop continues")
}

func (j *OrgProvisioningDriverJob) drive() {
	defer j.recoverCycle()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stats, err := j.driver.RunOnce(ctx)
	// The stats are logged even on error: RunOnce stops the cycle at the first
	// transient failure, so what it managed BEFORE the failure is the useful
	// half of the report.
	if err != nil {
		j.log.Warn().Err(err).
			Int("examined", stats.Examined).
			Int("advanced", stats.Advanced).
			Msg("org provisioning cycle ended early")
		return
	}
	if stats.Examined == 0 {
		return
	}
	// No metric is emitted here: core's Prometheus registry is private to
	// bootstrap/runtime (metrics.go) and infra/jobs may not import bootstrap,
	// so there is no jobs-level metrics pattern to follow. These fields are
	// the observability surface, and the two error-level ones below are the
	// alertable signals.
	j.log.Info().
		Int("examined", stats.Examined).
		Int("orgs_created", stats.OrgsCreated).
		Int("advanced", stats.Advanced).
		Int("failed", stats.Failed).
		Int("blocked", stats.Blocked).
		Int("conflicts", stats.Conflicts).
		Int("skipped", stats.Skipped).
		Int("permanent_drops", stats.PermanentDrops).
		Msg("org provisioning cycle complete")

	if stats.PermanentDrops > 0 {
		// A permanent drop is a command auth refused as illegal, an intent
		// that vanished, or PP-3's subject divergence. All three are bugs or
		// corruption, never load.
		j.log.Error().Int("permanent_drops", stats.PermanentDrops).
			Msg("org provisioning intents permanently dropped — inspect the per-intent error logs")
	}
	if stats.Blocked > 0 {
		// BLOCKED revokes the user's key (PP-7a). Worth an operator's
		// attention even though it is the correct outcome.
		j.log.Error().Int("blocked", stats.Blocked).
			Msg("org provisioning intents blocked; their keys are revoked")
	}
}
