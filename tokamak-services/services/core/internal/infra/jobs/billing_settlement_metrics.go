package jobs

import "time"

// SettlementMetrics is the lag-SLO sink for the three settlement jobs.
//
// It is a PORT rather than a direct write into the process's Prometheus registry,
// and the direction is forced rather than chosen: the registry lives in
// bootstrap/runtime, and runtime already imports this package to construct the
// jobs — so a write the other way would be an import cycle. Declaring the
// interface here and letting runtime implement it is the only arrangement that
// keeps one registry and one exposition endpoint.
//
// A NIL SINK IS A WORKING CONFIGURATION. Every one of these jobs must be
// constructible in a deployment that has not enabled billing, and a metric is
// observability rather than correctness: the log lines carry the same facts, so a
// missing sink degrades a dashboard and not the money.
type SettlementMetrics interface {
	// ChargeOutboxLag reports the AT-19 delivery backlog.
	//
	// THREE FIGURES, because they answer three different questions: a backlog of
	// ten thousand YOUNG rows is a throughput problem, ONE row three hours old is a
	// stuck resolution — a customer's hold standing on the billing side — and a
	// dead-letter depth above zero is money nobody is trying to deliver at all. An
	// alert on the count alone fires on the first and misses the other two.
	ChargeOutboxLag(pending int64, oldest time.Duration, deadLettered int64)

	// UncertainBacklog reports AT-11's open alert as a number, so it can be
	// alerted on rather than grepped for.
	UncertainBacklog(n int64)

	// ReconcileState reports the plan §4.4 invariant check: how many
	// inconsistencies the last pass found, and how many envelopes it still sees
	// outstanding.
	//
	// IT DOES NOT CARRY THE DEAD-LETTER DEPTH, deliberately. It used to, and the
	// dispatcher publishes the same series every 5s — so one gauge had two writers
	// and its value depended on which loop ran last. The dispatcher owns that
	// series; the reconciler's own view of it is a cross-check and belongs on the
	// pass's log line, not on a gauge somebody else is already setting.
	ReconcileState(inconsistent, undelivered int64)

	// CyclePanic records that one pass of `loop` panicked and was recovered.
	//
	// IT IS A COUNTER BECAUSE THE QUESTION IS A RATE. A recovered panic that is
	// only logged makes "this loop has been crash-looping on one poisoned row for
	// an hour" an exercise in log archaeology, and these three loops run inside the
	// process that serves gateway traffic — so the recovery is what keeps core
	// alive, and the counter is the only thing that says the recovery is happening
	// at all. `loop` is a small closed set of build-time constants (see
	// chargeDispatcherLoop and its siblings), never a row id or an error string.
	CyclePanic(loop string)

	// BreakerWorkPending reports the standing depth of AT-14 trips that are owed and
	// not yet discharged.
	//
	// A GAUGE RATHER THAN THE PER-ROW PAGE, which already exists: the page says one
	// trip failed, and only the depth says whether the backlog is draining. Every row
	// is a (route, provider, pricing_version) triple that may be mispriced and is
	// STILL SERVING, so a depth that does not fall is unbounded platform loss
	// accumulating behind a breaker that was never armed.
	BreakerWorkPending(n int64)
}

// noSettlementMetrics is the nil-safe default.
type noSettlementMetrics struct{}

func (noSettlementMetrics) ChargeOutboxLag(int64, time.Duration, int64) {}
func (noSettlementMetrics) UncertainBacklog(int64)                      {}
func (noSettlementMetrics) ReconcileState(int64, int64)                 {}
func (noSettlementMetrics) BreakerWorkPending(int64)                    {}
func (noSettlementMetrics) CyclePanic(string)                           {}

// settlementMetricsOr returns m, or a sink that drops everything.
func settlementMetricsOr(m SettlementMetrics) SettlementMetrics {
	if m == nil {
		return noSettlementMetrics{}
	}
	return m
}
