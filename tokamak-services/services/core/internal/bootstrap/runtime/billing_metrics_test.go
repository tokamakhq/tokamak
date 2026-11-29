package runtime

import (
	"testing"
	"time"

	"tokamak/core/internal/domain/billingcharge"
)

// ── E1 at the exposition end ────────────────────────────────────────────────
//
// The dispatcher's own tests pin that a failed count produces the sentinel
// instead of zero. These pin the other half: that the sentinel reaches the GAUGE
// unclamped, that the series is unknown before any pass has run, and that only
// one loop writes the dead-letter depth.
//
// Read back through the registry rather than with prometheus/testutil, which
// would add a module requirement (kylelemons/godebug) for three assertions.

// gaugeValue reads one unlabelled gauge off the process registry.
func gaugeValue(t *testing.T, name string) float64 {
	t.Helper()
	families, err := promRegistry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		metrics := fam.GetMetric()
		if len(metrics) != 1 {
			t.Fatalf("%s has %d children, want 1 unlabelled series", name, len(metrics))
		}
		return metrics[0].GetGauge().GetValue()
	}
	t.Fatalf("%s is not registered; a gauge nothing exposes is not an alert", name)
	return 0
}

// TestTheOutboxGaugesStartUnknown.
//
// A scrape landing between process start and the dispatcher's first pass would
// otherwise report an empty outbox — and so would every scrape during a database
// outage, because the count queries are the first thing to fail. Both are "nobody
// knows", and 0 is the one value that must never stand in for it: 0 RESOLVES the
// alert that says a customer's hold is still standing.
//
// It calls the boot routine itself rather than reading whatever the live gauges
// happen to hold: init() runs once per process, so a test that read them
// directly would be pinning whichever test ran before it.
func TestTheOutboxGaugesStartUnknown(t *testing.T) {
	// Every "how much is outstanding" gauge, including the three that were left
	// out at first: `reconcile_undelivered` is written in the same call as
	// `reconcile_inconsistent`, and the finalizer's two were written only on a
	// healthy pass — so all three sat at 0 from boot until the first successful
	// read, each a positive claim made by a process that had not looked.
	var sink billingSettlementMetrics
	sink.ChargeOutboxLag(4, time.Second, 1)
	sink.ReconcileState(2, 3)
	sink.UncertainBacklog(5)
	sink.BreakerWorkPending(6)

	markBillingGaugesUnknown()
	for _, name := range []string{
		"tokamak_billing_charge_outbox_pending",
		"tokamak_billing_charge_outbox_oldest_seconds",
		"tokamak_billing_charge_outbox_dead_lettered",
		"tokamak_billing_reconcile_inconsistent",
		"tokamak_billing_reconcile_undelivered",
		"tokamak_billing_attempts_uncertain",
		"tokamak_billing_breaker_work_pending",
	} {
		if got := gaugeValue(t, name); got != -1 {
			t.Errorf("%s = %v before the first pass, want -1. A zero here is a positive "+
				"claim that no money is outstanding, made by a process that has not looked",
				name, got)
		}
	}
}

// TestTheFinalizerSentinelsReachTheGaugeUnclamped: the finalizer loop publishes
// -1 for a backlog or depth it could not read, and the sink must pass that
// through the same way it does for the outbox figures.
func TestTheFinalizerSentinelsReachTheGaugeUnclamped(t *testing.T) {
	var sink billingSettlementMetrics

	sink.UncertainBacklog(billingcharge.UnknownCount)
	if got := gaugeValue(t, "tokamak_billing_attempts_uncertain"); got != -1 {
		t.Errorf("attempts_uncertain = %v, want the -1 sentinel", got)
	}
	sink.BreakerWorkPending(billingcharge.UnknownCount)
	if got := gaugeValue(t, "tokamak_billing_breaker_work_pending"); got != -1 {
		t.Errorf("breaker_work_pending = %v, want the -1 sentinel", got)
	}
}

// TestTheSentinelReachesTheGaugeUnclamped: the dispatcher publishes -1 for a
// figure it could not read, and the sink must pass it through. Clamping it to
// zero — "a count cannot be negative" — would reintroduce the whole defect at the
// last hop.
func TestTheSentinelReachesTheGaugeUnclamped(t *testing.T) {
	var sink billingSettlementMetrics

	sink.ChargeOutboxLag(41, 7*time.Second, 2)
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_pending"); got != 41 {
		t.Fatalf("pending = %v, want 41", got)
	}

	sink.ChargeOutboxLag(billingcharge.UnknownCount, billingcharge.UnknownAge,
		billingcharge.UnknownCount)
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_pending"); got != -1 {
		t.Errorf("pending = %v, want the -1 sentinel", got)
	}
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_oldest_seconds"); got != -1 {
		t.Errorf("oldest_seconds = %v, want the -1 sentinel — the duration sentinel has to "+
			"survive the conversion to seconds", got)
	}
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_dead_lettered"); got != -1 {
		t.Errorf("dead_lettered = %v, want the -1 sentinel", got)
	}
}

// TestOnlyTheDispatcherWritesTheDeadLetterGauge.
//
// Two loops writing one series means the published value is whichever ran last,
// and these two run at different rates: the dispatcher every 5s, the reconciler
// every 60s behind a flag. So the reconciler routinely overwrote a fresh reading
// with a minute-old one — and a reconciler pass whose own count came back stale
// or zero would overwrite the dispatcher's reading of a real backlog with it.
func TestOnlyTheDispatcherWritesTheDeadLetterGauge(t *testing.T) {
	var sink billingSettlementMetrics

	sink.ChargeOutboxLag(0, 0, 9)
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_dead_lettered"); got != 9 {
		t.Fatalf("dead_lettered = %v, want 9 from the dispatcher", got)
	}

	// The reconciler reports its own view of the invariants and NOTHING about the
	// dead-letter depth. If ReconcileState still took a third figure this would not
	// compile; that it does is the enforcement.
	sink.ReconcileState(0, 3)
	if got := gaugeValue(t, "tokamak_billing_charge_outbox_dead_lettered"); got != 9 {
		t.Errorf("dead_lettered = %v after a reconciler pass, want the dispatcher's 9 "+
			"untouched — one loop owns the series", got)
	}
	if got := gaugeValue(t, "tokamak_billing_reconcile_undelivered"); got != 3 {
		t.Errorf("reconcile_undelivered = %v, want 3", got)
	}
}

// TestTheJobPanicCounterIsRegisteredPerLoop: the counter is what turns "this loop
// is crash-looping on one row" from log archaeology into a number, so it has to
// be on the registry and it has to separate the loops.
func TestTheJobPanicCounterIsRegisteredPerLoop(t *testing.T) {
	var sink billingSettlementMetrics
	sink.CyclePanic("billing_charge_dispatcher")
	sink.CyclePanic("billing_settlement_reconciler")
	sink.CyclePanic("billing_charge_dispatcher")

	families, err := promRegistry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	got := map[string]float64{}
	for _, fam := range families {
		if fam.GetName() != "tokamak_billing_settlement_job_panics_total" {
			continue
		}
		for _, m := range fam.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "loop" {
					got[l.GetValue()] = m.GetCounter().GetValue()
				}
			}
		}
	}
	if got["billing_charge_dispatcher"] != 2 || got["billing_settlement_reconciler"] != 1 {
		t.Errorf("panics by loop = %v, want {charge_dispatcher: 2, reconciler: 1}", got)
	}
}

// TestTheSettlementOutcomeCollectorsAreRegistered.
//
// The counters live in the domain package that decides them, and this repo does
// not use the global prometheus registerer — so a collector nobody registers here
// is a metric that exists in the code and on no exposition endpoint. That failure
// is completely silent, which is why it is asserted.
func TestTheSettlementOutcomeCollectorsAreRegistered(t *testing.T) {
	families, err := promRegistry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	seen := map[string]bool{}
	for _, fam := range families {
		seen[fam.GetName()] = true
	}
	// settlements_total is a CounterVec with no children until something settles, so
	// Gather does not report it; the charge total is a plain Counter and always
	// present. Registration is proved by the second, and by the fact that a
	// duplicate or missing registration would have panicked in init().
	if !seen["tokamak_billing_settled_charge_usd_total"] {
		t.Error("tokamak_billing_settled_charge_usd_total is not on the registry; the " +
			"settlement collectors were never registered")
	}
	for _, metric := range []string{"tokamak_billing_negative_margin_total", "tokamak_billing_negative_margin_usd_total"} {
		if !seen[metric] {
			t.Errorf("%s is not on the registry", metric)
		}
	}
}
