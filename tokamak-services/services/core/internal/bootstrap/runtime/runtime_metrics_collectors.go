package runtime

import (
	"database/sql"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/capture"
	"tokamak/core/internal/infra/database"
)

// captureMetricsSnapshotSource is deliberately smaller than capture.Service so
// the collector can be exercised with an in-memory snapshot. MetricsSnapshot
// returns the service-owned atomics; collection loads them individually without
// touching the database or starting any work.
type captureMetricsSnapshotSource interface {
	MetricsSnapshot() *capture.Metrics
}

type captureMetricSeries struct {
	operation string
	outcome   string
	value     func(*capture.Metrics) int64
}

// captureMetricSeriesList is a fixed enum. The labels are code-owned and never
// derived from a request, organization, model, destination, error, or other
// caller-controlled value. Keep one entry for each atomic in capture.Metrics.
var captureMetricSeriesList = [...]captureMetricSeries{
	{operation: "enqueue", outcome: "accepted", value: func(m *capture.Metrics) int64 { return m.Enqueued.Load() }},
	{operation: "enqueue", outcome: "dropped_full", value: func(m *capture.Metrics) int64 { return m.DroppedFull.Load() }},
	{operation: "stage", outcome: "dropped_outbox", value: func(m *capture.Metrics) int64 { return m.DroppedOutbox.Load() }},
	{operation: "build", outcome: "dropped", value: func(m *capture.Metrics) int64 { return m.DroppedBuild.Load() }},
	{operation: "build", outcome: "dropped_destination", value: func(m *capture.Metrics) int64 { return m.DroppedDestination.Load() }},
	{operation: "shutdown", outcome: "dropped", value: func(m *capture.Metrics) int64 { return m.DroppedShutdown.Load() }},
	{operation: "policy", outcome: "failed", value: func(m *capture.Metrics) int64 { return m.PolicyFailures.Load() }},
	{operation: "stage", outcome: "accepted", value: func(m *capture.Metrics) int64 { return m.Staged.Load() }},
	{operation: "upload", outcome: "accepted", value: func(m *capture.Metrics) int64 { return m.Uploaded.Load() }},
	{operation: "upload", outcome: "failed", value: func(m *capture.Metrics) int64 { return m.UploadFailures.Load() }},
	{operation: "upload", outcome: "dead_lettered", value: func(m *capture.Metrics) int64 { return m.DeadLettered.Load() }},
	{operation: "budget", outcome: "omitted", value: func(m *capture.Metrics) int64 { return m.BudgetOmitted.Load() }},
	{operation: "retention", outcome: "failed", value: func(m *capture.Metrics) int64 { return m.RetentionFailures.Load() }},
}

var captureEventsDesc = prometheus.NewDesc(
	"tokamak_capture_events_total",
	"Capture pipeline counters by fixed operation and outcome; stages and outcomes can overlap.",
	[]string{"operation", "outcome"},
	nil,
)

type captureMetricsCollector struct {
	source captureMetricsSnapshotSource
}

func newCaptureMetricsCollector(source captureMetricsSnapshotSource) prometheus.Collector {
	return &captureMetricsCollector{source: source}
}

func (c *captureMetricsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- captureEventsDesc
}

func (c *captureMetricsCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.source == nil {
		return
	}
	snapshot := c.source.MetricsSnapshot()
	if snapshot == nil {
		return
	}
	for _, series := range captureMetricSeriesList {
		ch <- prometheus.MustNewConstMetric(
			captureEventsDesc,
			prometheus.CounterValue,
			float64(series.value(snapshot)),
			series.operation,
			series.outcome,
		)
	}
}

// dbPoolStatsSource is implemented by *sql.DB. Keeping the source as the
// one-method interface makes tests deterministic and makes it explicit that
// collection is limited to the in-memory sql.DB.Stats call.
type dbPoolStatsSource interface {
	Stats() sql.DBStats
}

var dbPoolMetricDescs = [...]struct {
	desc       *prometheus.Desc
	value      func(sql.DBStats) float64
	metricType prometheus.ValueType
}{
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_max_open_connections",
			"Configured maximum number of open Core database connections; zero means unlimited.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.MaxOpenConnections) },
		metricType: prometheus.GaugeValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_open_connections",
			"Current number of open Core database connections.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.OpenConnections) },
		metricType: prometheus.GaugeValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_in_use_connections",
			"Current number of Core database connections in use.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.InUse) },
		metricType: prometheus.GaugeValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_idle_connections",
			"Current number of idle Core database connections.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.Idle) },
		metricType: prometheus.GaugeValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_wait_count_total",
			"Cumulative number of waits for a Core database connection.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.WaitCount) },
		metricType: prometheus.CounterValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_wait_duration_seconds_total",
			"Cumulative time spent waiting for a Core database connection, in seconds.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return s.WaitDuration.Seconds() },
		metricType: prometheus.CounterValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_max_idle_closed_total",
			"Cumulative number of Core database connections closed because of the idle limit.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.MaxIdleClosed) },
		metricType: prometheus.CounterValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_max_idle_time_closed_total",
			"Cumulative number of Core database connections closed because of the idle-time limit.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.MaxIdleTimeClosed) },
		metricType: prometheus.CounterValue,
	},
	{
		desc: prometheus.NewDesc(
			"tokamak_core_db_pool_max_lifetime_closed_total",
			"Cumulative number of Core database connections closed because of the lifetime limit.",
			nil,
			nil,
		),
		value:      func(s sql.DBStats) float64 { return float64(s.MaxLifetimeClosed) },
		metricType: prometheus.CounterValue,
	},
}

type dbPoolStatsCollector struct {
	source dbPoolStatsSource
}

func newDBPoolStatsCollector(source dbPoolStatsSource) prometheus.Collector {
	return &dbPoolStatsCollector{source: source}
}

func (c *dbPoolStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, metric := range dbPoolMetricDescs {
		ch <- metric.desc
	}
}

func (c *dbPoolStatsCollector) Collect(ch chan<- prometheus.Metric) {
	if c == nil || c.source == nil {
		return
	}
	stats := c.source.Stats()
	for _, metric := range dbPoolMetricDescs {
		ch <- prometheus.MustNewConstMetric(metric.desc, metric.metricType, metric.value(stats))
	}
}

var (
	captureMetricsRegistration sync.Once
	dbPoolMetricsRegistration  sync.Once
)

// wireRuntimeMetrics attaches only Core-owned runtime sources to the existing
// per-process registry. It is called once after the Wire application is built;
// no scrape-time SQL, polling goroutine, or tenant/request labels are added.
func wireRuntimeMetrics(app *Application) {
	if app != nil && app.CaptureService != nil {
		captureService := app.CaptureService
		captureMetricsRegistration.Do(func() {
			promRegistry.MustRegister(newCaptureMetricsCollector(captureService))
		})
	}

	if database.DB == nil {
		return
	}
	sqlDB, err := database.DB.DB()
	if err != nil {
		log.Warn().Err(err).Msg("metrics: unable to expose Core database pool stats")
		return
	}
	if sqlDB == nil {
		log.Warn().Msg("metrics: Core database returned a nil SQL pool")
		return
	}
	dbPoolMetricsRegistration.Do(func() {
		promRegistry.MustRegister(newDBPoolStatsCollector(sqlDB))
	})
}
