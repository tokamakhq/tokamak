package usagetracking

import (
	"github.com/prometheus/client_golang/prometheus"

	"tokamak/core/internal/domain/tokenusage"
)

// The first request-grade Prometheus series in the repo — until now the only
// exposition was runtime gauges. Registered explicitly by
// bootstrap/runtime/metrics.go (the repo deliberately avoids the global
// prometheus registerer); the collectors live here so the writer can observe
// without importing bootstrap.
var (
	usageJournalPending   = prometheus.NewGauge(prometheus.GaugeOpts{Name: "tokamak_usage_journal_pending", Help: "Durably retained usage events awaiting successful persistence and quota finalization."})
	usageJournalOldestAge = prometheus.NewGauge(prometheus.GaugeOpts{Name: "tokamak_usage_journal_oldest_pending_age_seconds", Help: "Age of the oldest durably retained usage event: this replica's file journal, or the shared database journal (same value on every replica); 0 when empty."})
	usageJournalSuspects  = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "tokamak_usage_journal_replay_suspects", Help: "Journal entries this replica's replay has seen fail to persist, by state: suspect (in a failing batch) or quarantined (failed alone; retried last on every page)."}, []string{"state"})
	// Shared (database) journal series. The table is shared, so every replica
	// reports the same backlog: aggregate with max(), never sum().
	usageJournalDeadLettered = prometheus.NewGauge(prometheus.GaugeOpts{Name: "tokamak_usage_journal_dead_lettered", Help: "Usage journal entries retained for an operator after the attempt cap or a non-retryable failure (database journal only)."})
	usageJournalDrained      = prometheus.NewCounter(prometheus.CounterOpts{Name: "tokamak_usage_journal_fallback_drained_total", Help: "Usage events moved from this replica's file fallback into the database journal."})
	usageJournalIntake       = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tokamak_usage_journal_intake_total", Help: "Durable usage intake by store: db, file_fallback (database unavailable), failed (neither accepted it)."}, []string{"store"})
	usageWriteResults        = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "tokamak_usage_write_results_total", Help: "Usage inserts, confirmed replays and failed attempts."}, []string{"result"})
	usageRequestsTotal       = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_usage_requests_total",
		Help: "Usage events recorded, by ingest source and status class.",
	}, []string{"source", "status_class"})

	usageTokensTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_usage_tokens_total",
		Help: "Token volume recorded, by token kind. cache_creation_5m and cache_creation_1h split cache_creation by TTL and sum to it.",
	}, []string{"kind"})

	usageCostTotal = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_usage_cost_usd_total",
		Help: "Estimated cost recorded, in USD.",
	})

	usageDurationMS = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "tokamak_usage_request_duration_ms",
		Help:    "Upstream dispatch to last byte, milliseconds.",
		Buckets: prometheus.ExponentialBuckets(50, 2, 12), // 50ms … ~102s
	}, []string{"stream"})

	usageTTFTMS = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "tokamak_usage_time_to_first_token_ms",
		Help:    "Upstream dispatch to first streamed chunk, milliseconds.",
		Buckets: prometheus.ExponentialBuckets(25, 2, 11), // 25ms … ~25s
	})

	usageWriterQueueDepth = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_usage_writer_queue_depth",
		Help: "Usage events waiting in the batch writer's queue (sampled at flush ticks).",
	})

	usageEventsDropped = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "tokamak_usage_events_dropped_total",
		Help: "Usage events permanently lost, by reason (queue_full, write_failed).",
	}, []string{"reason"})

	usageWriterFlushRows = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "tokamak_usage_writer_flush_rows",
		Help:    "Rows per batch-writer flush.",
		Buckets: []float64{1, 2, 5, 10, 25, 50, 100, 200, 400},
	})

	usagePartitionsDropped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "tokamak_usage_partitions_dropped_total",
		Help: "token_usage monthly partitions dropped by the retention job.",
	})
)

// ObservePartitionDropped counts one retention drop (analytics A8). Lives
// here so the partition job shares the package's single registration path.
func ObservePartitionDropped() {
	usagePartitionsDropped.Inc()
}

// ObserveJournalIntake counts one durable intake by the store that took it:
// "db", "file_fallback" or "failed". Lives here so the journal store shares
// the package's single registration path.
func ObserveJournalIntake(store string) {
	usageJournalIntake.WithLabelValues(store).Inc()
}

// PrometheusCollectors returns every collector this package owns, for the
// runtime to register on its explicit per-process registry.
func PrometheusCollectors() []prometheus.Collector {
	return []prometheus.Collector{
		usageWriteResults, usageJournalPending, usageJournalOldestAge, usageJournalSuspects,
		usageJournalDeadLettered, usageJournalDrained, usageJournalIntake,
		usageRequestsTotal,
		usageTokensTotal,
		usageCostTotal,
		usageDurationMS,
		usageTTFTMS,
		usageWriterQueueDepth,
		usageEventsDropped,
		usageWriterFlushRows,
		usagePartitionsDropped,
	}
}

// observeEvent records the request-grade series for one normalized event.
// Called after a successful persist so the series and the table agree.
func observeEvent(e UsageEvent) {
	usageRequestsTotal.WithLabelValues(e.Source, statusClass(e.Status)).Inc()

	if e.InputTokens > 0 {
		usageTokensTotal.WithLabelValues("prompt").Add(float64(e.InputTokens))
	}
	if e.OutputTokens > 0 {
		usageTokensTotal.WithLabelValues("completion").Add(float64(e.OutputTokens))
	}
	if e.CacheReadTokens > 0 {
		usageTokensTotal.WithLabelValues("cache_read").Add(float64(e.CacheReadTokens))
	}
	if e.CacheCreationTokens > 0 {
		usageTokensTotal.WithLabelValues("cache_creation").Add(float64(e.CacheCreationTokens))
		// The TTL split of the same writes. cache_creation stays the
		// total, so these two sum to it rather than adding to it: never add all
		// three kinds together.
		fiveMin, oneHour := tokenusage.CacheCreationSplit(e.CacheCreationTokens, e.CacheCreation1hTokens)
		if fiveMin > 0 {
			usageTokensTotal.WithLabelValues("cache_creation_5m").Add(float64(fiveMin))
		}
		if oneHour > 0 {
			usageTokensTotal.WithLabelValues("cache_creation_1h").Add(float64(oneHour))
		}
	}

	if cost, _ := e.CostUSD.Float64(); cost > 0 {
		usageCostTotal.Add(cost)
	}

	if e.DurationMS != nil {
		usageDurationMS.WithLabelValues(boolLabel(e.Stream)).Observe(float64(*e.DurationMS))
	}
	if e.TimeToFirstTokenMS != nil {
		usageTTFTMS.Observe(float64(*e.TimeToFirstTokenMS))
	}
}

func statusClass(status *int) string {
	if status == nil {
		return "unknown"
	}
	switch {
	case *status < 300:
		return "2xx"
	case *status < 400:
		return "3xx"
	case *status < 500:
		return "4xx"
	default:
		return "5xx"
	}
}

func boolLabel(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
