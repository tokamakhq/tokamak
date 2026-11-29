package runtime

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"tokamak/core/internal/domain/billingsettle"
	"tokamak/core/internal/infra/jobs"
)

// ── The billing settlement lag SLO (billing plan §4.4) ──────────────────────
//
// These are the FIRST tokamak_billing_* series in the tree, and they exist
// because the three facts they carry are the only ones an operator cannot get
// from a log line at the moment they need them: a log says what one pass saw, and
// these say what is true NOW.
//
// Each one is money that has not finished moving:
//
//	outbox_pending          settlements committed on this side and unknown on the
//	                        other. Every one is a hold standing after the
//	                        customer's request finished.
//	outbox_oldest_seconds   how long the OLDEST of those has been waiting. It is a
//	                        separate series from the count because they fail
//	                        differently: ten thousand young rows is a throughput
//	                        problem and one three-hour-old row is a stuck
//	                        resolution, and an alert on the count misses the
//	                        second.
//	outbox_dead_lettered    resolutions nobody is trying to deliver at all. Above
//	                        zero means a human has to redrive something.
//	attempts_uncertain      AT-11's open alert as a number.
//	reconcile_inconsistent  the plan §4.4 invariant check. Above zero means the
//	                        two sides disagree about a settled charge.
//
// They are GAUGES rather than counters because every one answers "how much is
// outstanding", which is a level. The events — a delivery, a dead-letter, a
// discretionary release — are logged with stable event names instead, because an
// event is what an alert should fire on once rather than integrate over.

var (
	billingChargeOutboxPendingGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_charge_outbox_pending",
		Help: "Settlement resolutions committed in core and not yet delivered to billing. Each one is a customer hold still standing. -1 means the count could not be read — alert on < 0 for 5m, and NEVER read a negative value as an empty queue.",
	})

	billingChargeOutboxOldestGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_charge_outbox_oldest_seconds",
		Help: "Age of the oldest undelivered settlement resolution, in seconds. 0 when the outbox is empty; -1 means the age could not be read — alert on < 0 for 5m.",
	})

	billingChargeOutboxDLQGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_charge_outbox_dead_lettered",
		Help: "Settlement resolutions parked as undeliverable. Above zero requires an audited operator redrive; -1 means the count could not be read — alert on < 0 for 5m.",
	})

	billingAttemptsUncertainGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_attempts_uncertain",
		Help: "Billing attempts in UNCERTAIN, each holding customer credit until the finalizer resolves it (ADR-0002 AT-11). -1 means the finalizer has not run or could not read the table — alert on < 0 for 5m, and never read a negative value as an empty backlog.",
	})

	billingReconcileInconsistentGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_reconcile_inconsistent",
		Help: "Settlement inconsistencies found by the last reconciliation pass. -1 when reconciliation has never run.",
	})

	billingReconcileUndeliveredGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_reconcile_undelivered",
		Help: "Undelivered settlement resolutions as seen by the reconciler. -1 when reconciliation has never run.",
	})

	billingBreakerWorkPendingGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_billing_breaker_work_pending",
		Help: "AZ-29 breaker trips owed by failed provider interactions (AT-14) and not yet discharged. Each row is a route that may be mispriced and is still serving. -1 means the depth could not be read — alert on < 0 for 5m.",
	})

	// billingJobPanicsCounter is the observable half of the settlement loops'
	// panic recovery.
	//
	// A COUNTER RATHER THAN A GAUGE, because the recovery makes the panic
	// survivable and turns the question into a rate: one panic is a poisoned row,
	// a steady rate is a loop that is doing no work at all while the process it
	// runs in — the one serving gateway traffic — looks perfectly healthy. `loop`
	// is a build-time constant, so the cardinality is the number of loops.
	billingJobPanicsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_billing_settlement_job_panics_total",
		Help: "Core settlement-loop passes that panicked and were recovered, by loop. Any non-zero rate means a loop is skipping work; a sustained one means it is doing none. Distinct from the billing service's own tokamak_billing_job_panics_total, which is a different label set on a different registry.",
	}, []string{"loop"})
)

func init() {
	promRegistry.MustRegister(
		billingChargeOutboxPendingGauge,
		billingChargeOutboxOldestGauge,
		billingChargeOutboxDLQGauge,
		billingAttemptsUncertainGauge,
		billingReconcileInconsistentGauge,
		billingReconcileUndeliveredGauge,
		billingBreakerWorkPendingGauge,
		billingJobPanicsCounter,
	)
	// The settlement-outcome counters live in the domain package that decides them
	// (the same arrangement authsync and usagetracking use, and for the same
	// reason: the settler must be able to observe without importing bootstrap),
	// and they are registered explicitly here because this repo deliberately does
	// not use the global prometheus registerer.
	promRegistry.MustRegister(billingsettle.PrometheusCollectors()...)
	markBillingGaugesUnknown()
}

// markBillingGaugesUnknown puts every "how much money is outstanding" gauge into
// the unknown state, and init() is its only production caller.
//
// -1 UNTIL THE FIRST PASS, for the reason jwksLastRefreshGauge is: a scrape
// before reconciliation has ever run would otherwise report 0 inconsistencies,
// which falsely satisfies an alert on "inconsistent > 0" — and a reconciler that
// is switched off looks exactly like one that keeps finding nothing.
//
// THE SAME CONVENTION ON THE THREE OUTBOX FIGURES, where it carries a second job.
// A scrape landing between process start and the dispatcher's first pass would
// otherwise report an empty outbox — and so would every scrape during a database
// outage, because the dispatcher's count queries are the first thing to fail.
// Both cases are "nobody knows", and the one value that must never stand in for
// it is 0: 0 RESOLVES the alert that says a customer's hold is still standing.
//
// See billingcharge.UnknownCount / UnknownAge for the producing end. The
// operator-facing contract is `< 0 for 5m` per series, written down in
// docs/reference/billing-settlement-observability.md §1.1.
//
// EVERY "how much is outstanding" GAUGE IS HERE, not just the four that were
// first fixed. The reconciler writes `reconcile_undelivered` in the same call as
// `reconcile_inconsistent`, so a scrape before its first pass reported 0
// undelivered envelopes next to -1 inconsistencies — one of the pair claiming to
// know. The finalizer's `attempts_uncertain` and `breaker_work_pending` were
// written only on a HEALTHY pass, so both held 0 from process start until the
// first successful read, and 0 on AT-11's open alert is a positive claim that no
// customer credit is held. The loops publish -1 on a failed pass too, so the
// boot state and the outage state are the same value.
//
// It is a named function rather than seven lines inside init() so the boot
// state is assertable: init() runs once per process, so a test that read the
// live gauge would be pinning whatever ran before it rather than this code.
func markBillingGaugesUnknown() {
	billingReconcileInconsistentGauge.Set(-1)
	billingReconcileUndeliveredGauge.Set(-1)
	billingChargeOutboxPendingGauge.Set(-1)
	billingChargeOutboxOldestGauge.Set(-1)
	billingChargeOutboxDLQGauge.Set(-1)
	billingAttemptsUncertainGauge.Set(-1)
	billingBreakerWorkPendingGauge.Set(-1)
}

// billingSettlementMetrics implements jobs.SettlementMetrics over the registry.
//
// It is in this package because the registry is, and the interface is in `jobs`
// because runtime already imports jobs to construct them — the dependency can
// only point this way without a cycle.
type billingSettlementMetrics struct{}

var _ jobs.SettlementMetrics = billingSettlementMetrics{}

// ChargeOutboxLag records the three delivery figures.
func (billingSettlementMetrics) ChargeOutboxLag(pending int64, oldest time.Duration, deadLettered int64) {
	billingChargeOutboxPendingGauge.Set(float64(pending))
	billingChargeOutboxOldestGauge.Set(oldest.Seconds())
	billingChargeOutboxDLQGauge.Set(float64(deadLettered))
}

// UncertainBacklog records AT-11's backlog.
func (billingSettlementMetrics) UncertainBacklog(n int64) {
	billingAttemptsUncertainGauge.Set(float64(n))
}

// BreakerWorkPending records the depth of owed AT-14 trips.
func (billingSettlementMetrics) BreakerWorkPending(n int64) {
	billingBreakerWorkPendingGauge.Set(float64(n))
}

// ReconcileState records the invariant check.
//
// IT NO LONGER WRITES THE DEAD-LETTER GAUGE. Two loops writing one series means
// the published value is whichever loop ran last, and the two do NOT agree the
// way an earlier note here claimed: the dispatcher runs every 5s and the
// reconciler every 60s behind a flag, so the reconciler's minute-old figure
// routinely overwrote a fresh one — and, worse, a reconciler pass whose own count
// failed would have overwritten the dispatcher's reading of a real backlog. The
// dispatcher owns `tokamak_billing_charge_outbox_dead_lettered` alone, and it is
// the loop that is not optional.
//
// The reconciler's own view of the dead-letter depth is not lost: it is a
// cross-check from the other side, and it is reported on the pass's log line.
func (billingSettlementMetrics) ReconcileState(inconsistent, undelivered int64) {
	billingReconcileInconsistentGauge.Set(float64(inconsistent))
	billingReconcileUndeliveredGauge.Set(float64(undelivered))
}

// CyclePanic records a recovered settlement-loop panic.
func (billingSettlementMetrics) CyclePanic(loop string) {
	billingJobPanicsCounter.WithLabelValues(loop).Inc()
}

// ProvideBillingSettlementMetrics is the wire provider.
func ProvideBillingSettlementMetrics() jobs.SettlementMetrics { return billingSettlementMetrics{} }
