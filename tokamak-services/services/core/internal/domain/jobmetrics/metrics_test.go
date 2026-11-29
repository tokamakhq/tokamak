package jobmetrics

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func gather(t *testing.T) map[string]map[string]float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(PrometheusCollectors()...)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]float64{}
	for _, fam := range families {
		byJob := map[string]float64{}
		for _, m := range fam.GetMetric() {
			labels := m.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != "job" {
				t.Fatalf("%s has labels %v, want job only", fam.GetName(), labels)
			}
			byJob[labels[0].GetValue()] = m.GetGauge().GetValue()
		}
		out[fam.GetName()] = byJob
	}
	return out
}

// The three jobs are pre-created at zero, so "never ran" is visible before the
// first tick, and the job label is the only label.
func TestJobSeriesPreCreated(t *testing.T) {
	got := gather(t)
	for _, name := range []string{
		"tokamak_core_job_last_run_timestamp_seconds",
		"tokamak_core_job_last_success_timestamp_seconds",
		"tokamak_core_job_last_run_duration_seconds",
	} {
		for _, job := range []string{InsightsSummary, InsightsLink, UsageReport} {
			if _, ok := got[name][job]; !ok {
				t.Fatalf("%s{job=%q} not pre-created", name, job)
			}
		}
		if len(got[name]) > len(jobs)+1 {
			t.Fatalf("%s has %d children", name, len(got[name]))
		}
	}
}

// A success moves both timestamps; a failure moves the run, not the success.
// An unknown job name lands on "other".
func TestObserveRun(t *testing.T) {
	ObserveRun(InsightsLink, time.Now().Add(-1500*time.Millisecond), nil)
	ok := gather(t)
	success := ok["tokamak_core_job_last_success_timestamp_seconds"][InsightsLink]
	if success == 0 || ok["tokamak_core_job_last_run_timestamp_seconds"][InsightsLink] != success {
		t.Fatalf("success did not stamp both timestamps: %v", ok)
	}
	if d := ok["tokamak_core_job_last_run_duration_seconds"][InsightsLink]; d < 1.4 || d > 60 {
		t.Fatalf("duration = %v", d)
	}
	time.Sleep(5 * time.Millisecond)
	ObserveRun(InsightsLink, time.Now(), errors.New("boom"))
	failed := gather(t)
	if failed["tokamak_core_job_last_success_timestamp_seconds"][InsightsLink] != success {
		t.Fatal("a failed run moved the success timestamp")
	}
	if failed["tokamak_core_job_last_run_timestamp_seconds"][InsightsLink] <= success {
		t.Fatal("a failed run did not move the run timestamp")
	}
	ObserveRun("org-42-report", time.Now(), nil)
	if _, ok := gather(t)["tokamak_core_job_last_run_timestamp_seconds"]["org-42-report"]; ok {
		t.Fatal("an unknown job name minted a series")
	}
	if Job("org-42-report") != Other {
		t.Fatal("unknown job not folded")
	}
}
