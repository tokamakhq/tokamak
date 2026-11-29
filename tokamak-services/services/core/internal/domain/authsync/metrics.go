package authsync

import (
	"github.com/prometheus/client_golang/prometheus"
)

// Prometheus series for the auth-sync outbox. Registered explicitly by
// bootstrap/runtime/metrics.go (the repo deliberately avoids the global
// prometheus registerer); the collectors live here so the dispatcher can
// observe without importing bootstrap.
//
// These exist so detecting a stalled queue does NOT depend on someone having
// wired log-based alerting to one specific WARN message. A stall is an outage
// of the whole membership/RBAC pipeline (see StalledEvent), so it needs a
// series an alert rule can key off directly.
var (
	// queueStalled is the alertable signal: 1 while the head of the queue
	// cannot be delivered, 0 once it drains. A gauge rather than a counter
	// because "is it broken right now" is the question an operator asks.
	queueStalled = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_auth_sync_queue_stalled",
		Help: "1 while the auth-sync outbox head event cannot be delivered (every event behind it is also blocked), 0 otherwise.",
	})

	// stalledAgeSeconds is what separates a blip from an incident: an auth
	// restart stalls the queue for seconds, a bad credential for hours. Alert
	// on this crossing a threshold rather than on queueStalled alone.
	stalledAgeSeconds = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_auth_sync_stalled_event_age_seconds",
		Help: "Age of the blocked auth-sync head event, in seconds since it was enqueued. 0 when the queue is not stalled.",
	})

	// eventsTotal separates a queue that is quiet from one that is wedged:
	// queueStalled alone cannot tell you whether anything is flowing.
	eventsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_auth_sync_events_total",
		Help: "Auth-sync outbox events finalized, by outcome (sent, rejected).",
	}, []string{"outcome"})
)

// PrometheusCollectors returns the auth-sync collectors for explicit
// registration by bootstrap.
func PrometheusCollectors() []prometheus.Collector {
	return []prometheus.Collector{
		queueStalled,
		stalledAgeSeconds,
		eventsTotal,
	}
}

// ObserveDispatch records one dispatch cycle.
//
// A cycle that did not run (another replica held the lock) is deliberately
// NOT observed: its zero result means "nothing attempted", and writing that
// to the gauges would clear a real stall reported by the replica that does
// hold the lock.
func ObserveDispatch(result DispatchResult) {
	if !result.Ran {
		return
	}
	if result.Sent > 0 {
		eventsTotal.WithLabelValues("sent").Add(float64(result.Sent))
	}
	if result.Rejected > 0 {
		eventsTotal.WithLabelValues("rejected").Add(float64(result.Rejected))
	}
	if result.Stalled == nil {
		queueStalled.Set(0)
		stalledAgeSeconds.Set(0)
		return
	}
	queueStalled.Set(1)
	stalledAgeSeconds.Set(result.Stalled.Age.Seconds())
}
