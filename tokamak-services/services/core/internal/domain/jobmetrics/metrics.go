// Package jobmetrics owns the freshness gauges of core's background jobs:
// when each last ran, how long that run took, and
// when it last succeeded. A job whose last success falls behind its cadence
// is stale even though the process is up, which is the failure these gauges
// exist to catch.
//
// CARDINALITY: the only label is the job name, folded onto a fixed
// allow-list; anything else is "other".
package jobmetrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Job names (`job` label).
const (
	InsightsSummary = "insights_summary"
	InsightsLink    = "insights_link"
	UsageReport     = "usage_report"
	Other           = "other"
)

var jobs = map[string]bool{InsightsSummary: true, InsightsLink: true, UsageReport: true}

var (
	lastRunTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_core_job_last_run_timestamp_seconds",
		Help: "Unix time the background job's last run finished, success or not; 0 until its first run in this process.",
	}, []string{"job"})

	lastSuccessTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_core_job_last_success_timestamp_seconds",
		Help: "Unix time the background job's last successful run finished; 0 until its first success in this process.",
	}, []string{"job"})

	lastRunDuration = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_core_job_last_run_duration_seconds",
		Help: "Wall time of the background job's last run, success or not.",
	}, []string{"job"})
)

func init() {
	for job := range jobs {
		lastRunTimestamp.WithLabelValues(job)
		lastSuccessTimestamp.WithLabelValues(job)
		lastRunDuration.WithLabelValues(job)
	}
}

// PrometheusCollectors returns every collector this package owns, for the
// runtime to register on its explicit per-process registry.
func PrometheusCollectors() []prometheus.Collector {
	return []prometheus.Collector{lastRunTimestamp, lastSuccessTimestamp, lastRunDuration}
}

// Job folds a job name onto the allow-list.
func Job(name string) string {
	if jobs[name] {
		return name
	}
	return Other
}

// ObserveRun records one run of job that started at start. err nil is a
// success. Call it once per run, after the run finished.
func ObserveRun(job string, start time.Time, err error) {
	job = Job(job)
	now := time.Now()
	lastRunDuration.WithLabelValues(job).Set(now.Sub(start).Seconds())
	lastRunTimestamp.WithLabelValues(job).Set(float64(now.UnixNano()) / 1e9)
	if err == nil {
		lastSuccessTimestamp.WithLabelValues(job).Set(float64(now.UnixNano()) / 1e9)
	}
}
