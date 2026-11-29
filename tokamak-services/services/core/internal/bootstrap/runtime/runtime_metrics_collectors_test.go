package runtime

import (
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"tokamak/core/internal/domain/capture"
)

type syntheticCaptureSnapshotSource struct {
	snapshot *capture.Metrics
	calls    atomic.Int64
}

func (s *syntheticCaptureSnapshotSource) MetricsSnapshot() *capture.Metrics {
	s.calls.Add(1)
	return s.snapshot
}

func TestCaptureMetricsCollectorUsesCountersAndFixedLabels(t *testing.T) {
	snapshot := &capture.Metrics{}
	snapshot.Enqueued.Store(1)
	snapshot.DroppedFull.Store(2)
	snapshot.DroppedOutbox.Store(3)
	snapshot.DroppedBuild.Store(4)
	snapshot.DroppedDestination.Store(5)
	snapshot.DroppedShutdown.Store(6)
	snapshot.PolicyFailures.Store(7)
	snapshot.Staged.Store(8)
	snapshot.Uploaded.Store(9)
	snapshot.UploadFailures.Store(10)
	snapshot.DeadLettered.Store(11)
	snapshot.BudgetOmitted.Store(12)
	snapshot.RetentionFailures.Store(13)
	source := &syntheticCaptureSnapshotSource{snapshot: snapshot}

	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newCaptureMetricsCollector(source))
	if got := source.calls.Load(); got != 0 {
		t.Fatalf("registration read the snapshot %d times, want zero", got)
	}
	families := gatherRuntimeCollectorFamilies(t, registry)
	if len(families) != 1 {
		t.Fatalf("capture metric families = %d, want one", len(families))
	}
	family := families[0]
	if family.GetName() != "tokamak_capture_events_total" {
		t.Fatalf("capture family = %q", family.GetName())
	}
	if got := family.GetType(); got != dto.MetricType_COUNTER {
		t.Fatalf("capture metric type = %s, want COUNTER", got)
	}

	want := map[string]float64{
		"enqueue/accepted":          1,
		"enqueue/dropped_full":      2,
		"stage/dropped_outbox":      3,
		"build/dropped":             4,
		"build/dropped_destination": 5,
		"shutdown/dropped":          6,
		"policy/failed":             7,
		"stage/accepted":            8,
		"upload/accepted":           9,
		"upload/failed":             10,
		"upload/dead_lettered":      11,
		"budget/omitted":            12,
		"retention/failed":          13,
	}
	got := captureCollectorValues(t, family)
	if len(got) != len(want) {
		t.Fatalf("capture series count = %d, want %d (%v)", len(got), len(want), got)
	}
	for key, wantValue := range want {
		if gotValue, ok := got[key]; !ok || gotValue != wantValue {
			t.Errorf("capture series %q = %v, present=%v; want %v", key, gotValue, ok, wantValue)
		}
	}
	if gotCalls := source.calls.Load(); gotCalls != 1 {
		t.Fatalf("snapshot calls = %d, want one scrape-time snapshot", gotCalls)
	}
}

// A zero-value service supplies real atomics without constructing a repository
// or starting the capture pipeline. Every scrape reads absolute counter values,
// so repeated scrapes must not add them again.
func TestCaptureMetricsCollectorReadsLiveAtomicsWithoutDoubleCounting(t *testing.T) {
	service := &capture.Service{}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newCaptureMetricsCollector(service))
	families := gatherRuntimeCollectorFamilies(t, registry)
	if len(families) != 1 {
		t.Fatalf("capture metric families = %d, want one", len(families))
	}
	values := captureCollectorValues(t, families[0])
	if len(values) != 13 {
		t.Fatalf("zero-valued capture series = %d, want 13", len(values))
	}
	for key, value := range values {
		if value != 0 {
			t.Errorf("initial capture %s = %v, want zero", key, value)
		}
	}

	service.MetricsSnapshot().Enqueued.Add(7)
	service.MetricsSnapshot().UploadFailures.Add(2)
	for scrape := 0; scrape < 2; scrape++ {
		values = captureCollectorValues(t, gatherRuntimeCollectorFamilies(t, registry)[0])
		if values["enqueue/accepted"] != 7 || values["upload/failed"] != 2 {
			t.Fatalf("scrape %d counters = %v, want absolute 7 and 2", scrape, values)
		}
	}
	service.MetricsSnapshot().Enqueued.Add(3)
	values = captureCollectorValues(t, gatherRuntimeCollectorFamilies(t, registry)[0])
	if values["enqueue/accepted"] != 10 {
		t.Fatalf("live enqueue counter = %v, want 10", values["enqueue/accepted"])
	}
}

type syntheticDBStatsSource struct {
	stats sql.DBStats
	calls atomic.Int64
}

func (s *syntheticDBStatsSource) Stats() sql.DBStats {
	s.calls.Add(1)
	return s.stats
}

func TestDBPoolStatsCollectorMapsSQLStatsTypesAndValues(t *testing.T) {
	source := &syntheticDBStatsSource{stats: sql.DBStats{
		MaxOpenConnections: 32,
		OpenConnections:    11,
		InUse:              7,
		Idle:               4,
		WaitCount:          19,
		WaitDuration:       1500 * time.Millisecond,
		MaxIdleClosed:      23,
		MaxIdleTimeClosed:  29,
		MaxLifetimeClosed:  31,
	}}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newDBPoolStatsCollector(source))
	if got := source.calls.Load(); got != 0 {
		t.Fatalf("registration read Stats %d times, want zero", got)
	}
	families := gatherRuntimeCollectorFamilies(t, registry)

	wantGauge := map[string]float64{
		"tokamak_core_db_pool_max_open_connections": 32,
		"tokamak_core_db_pool_open_connections":     11,
		"tokamak_core_db_pool_in_use_connections":   7,
		"tokamak_core_db_pool_idle_connections":     4,
	}
	wantCounter := map[string]float64{
		"tokamak_core_db_pool_wait_count_total":            19,
		"tokamak_core_db_pool_wait_duration_seconds_total": 1.5,
		"tokamak_core_db_pool_max_idle_closed_total":       23,
		"tokamak_core_db_pool_max_idle_time_closed_total":  29,
		"tokamak_core_db_pool_max_lifetime_closed_total":   31,
	}
	if len(families) != len(wantGauge)+len(wantCounter) {
		t.Fatalf("pool metric families = %d, want nine", len(families))
	}
	seen := map[string]bool{}
	for _, family := range families {
		name := family.GetName()
		metrics := family.GetMetric()
		if len(metrics) != 1 || len(metrics[0].GetLabel()) != 0 {
			t.Fatalf("%s must expose one unlabelled pool series, got %v", name, metrics)
		}
		if want, ok := wantGauge[name]; ok {
			if family.GetType() != dto.MetricType_GAUGE || metrics[0].Gauge == nil {
				t.Fatalf("%s type = %s, want GAUGE", name, family.GetType())
			}
			if got := metrics[0].GetGauge().GetValue(); got != want {
				t.Errorf("%s value = %v, want %v", name, got, want)
			}
			seen[name] = true
			continue
		}
		if want, ok := wantCounter[name]; ok {
			if family.GetType() != dto.MetricType_COUNTER || metrics[0].Counter == nil {
				t.Fatalf("%s type = %s, want COUNTER", name, family.GetType())
			}
			if got := metrics[0].GetCounter().GetValue(); got != want {
				t.Errorf("%s value = %v, want %v", name, got, want)
			}
			seen[name] = true
		}
	}
	if len(seen) != len(wantGauge)+len(wantCounter) {
		t.Fatalf("pool metric families = %d, want nine (%v)", len(seen), seen)
	}
	if gotCalls := source.calls.Load(); gotCalls != 1 {
		t.Fatalf("Stats calls = %d, want one in-memory Stats snapshot", gotCalls)
	}
}

func TestDBPoolStatsCollectorReadsOneFreshSnapshotPerScrape(t *testing.T) {
	source := &syntheticDBStatsSource{}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(newDBPoolStatsCollector(source))
	families := gatherRuntimeCollectorFamilies(t, registry)
	if len(families) != 9 {
		t.Fatalf("zero-valued pool families = %d, want nine", len(families))
	}
	for _, family := range families {
		if got := unlabelledRuntimeMetricValue(t, family); got != 0 {
			t.Errorf("initial %s = %v, want zero", family.GetName(), got)
		}
	}

	source.stats = sql.DBStats{
		OpenConnections: 3,
		InUse:           2,
		Idle:            1,
		WaitCount:       4,
		WaitDuration:    125 * time.Millisecond,
	}
	want := map[string]float64{
		"tokamak_core_db_pool_max_open_connections":        0,
		"tokamak_core_db_pool_open_connections":            3,
		"tokamak_core_db_pool_in_use_connections":          2,
		"tokamak_core_db_pool_idle_connections":            1,
		"tokamak_core_db_pool_wait_count_total":            4,
		"tokamak_core_db_pool_wait_duration_seconds_total": 0.125,
	}
	for scrape := 0; scrape < 2; scrape++ {
		for _, family := range gatherRuntimeCollectorFamilies(t, registry) {
			if got := unlabelledRuntimeMetricValue(t, family); got != want[family.GetName()] {
				t.Errorf("scrape %d %s = %v, want %v", scrape, family.GetName(), got, want[family.GetName()])
			}
		}
		if got := source.calls.Load(); got != int64(scrape+2) {
			t.Fatalf("Stats calls after scrape = %d, want %d", got, scrape+2)
		}
	}
}

func TestRuntimeCollectorsTolerateUnavailableSources(t *testing.T) {
	for _, test := range []struct {
		name      string
		collector prometheus.Collector
	}{
		{name: "nil capture source", collector: newCaptureMetricsCollector(nil)},
		{name: "nil database source", collector: newDBPoolStatsCollector(nil)},
		{name: "nil capture snapshot", collector: newCaptureMetricsCollector(&syntheticCaptureSnapshotSource{})},
	} {
		t.Run(test.name, func(t *testing.T) {
			registry := prometheus.NewPedanticRegistry()
			registry.MustRegister(test.collector)
			if families := gatherRuntimeCollectorFamilies(t, registry); len(families) != 0 {
				t.Fatalf("unavailable source exposed %d metric families, want none", len(families))
			}
		})
	}
}

func gatherRuntimeCollectorFamilies(t *testing.T, registry prometheus.Gatherer) []*dto.MetricFamily {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	return families
}

func captureCollectorValues(t *testing.T, family *dto.MetricFamily) map[string]float64 {
	t.Helper()
	got := make(map[string]float64, len(family.GetMetric()))
	for _, metric := range family.GetMetric() {
		if len(metric.GetLabel()) != 2 || metric.Counter == nil {
			t.Fatalf("capture metric must be a counter with only operation/outcome labels: %v", metric)
		}
		labels := map[string]string{}
		for _, label := range metric.GetLabel() {
			if label.GetName() != "operation" && label.GetName() != "outcome" {
				t.Fatalf("unexpected capture label %q", label.GetName())
			}
			labels[label.GetName()] = label.GetValue()
		}
		key := labels["operation"] + "/" + labels["outcome"]
		if _, duplicate := got[key]; duplicate {
			t.Fatalf("duplicate capture series %q", key)
		}
		got[key] = metric.GetCounter().GetValue()
	}
	return got
}

func unlabelledRuntimeMetricValue(t *testing.T, family *dto.MetricFamily) float64 {
	t.Helper()
	metrics := family.GetMetric()
	if len(metrics) != 1 || len(metrics[0].GetLabel()) != 0 {
		t.Fatalf("%s must have one unlabelled metric, got %v", family.GetName(), metrics)
	}
	switch family.GetType() {
	case dto.MetricType_COUNTER:
		return metrics[0].GetCounter().GetValue()
	case dto.MetricType_GAUGE:
		return metrics[0].GetGauge().GetValue()
	default:
		t.Fatalf("%s has unexpected type %s", family.GetName(), family.GetType())
		return 0
	}
}
