package usagetracking

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// counterValue reads one kind of tokamak_usage_tokens_total through a private
// registry, so the test needs no import beyond client_golang.
func counterValue(t *testing.T, kind string) float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(usageTokensTotal); err != nil {
		t.Fatal(err)
	}
	defer reg.Unregister(usageTokensTotal)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "kind" && l.GetValue() == kind {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// TestObserveEventSplitsCacheCreationByTTL: tokamak_usage_tokens_total gains
// cache_creation_5m and cache_creation_1h next to cache_creation, and the two
// sum to it.
func TestObserveEventSplitsCacheCreationByTTL(t *testing.T) {
	kind := func(k string) float64 { return counterValue(t, k) }
	total0, fiveMin0, oneHour0 := kind("cache_creation"), kind("cache_creation_5m"), kind("cache_creation_1h")

	observeEvent(UsageEvent{Source: "proxy", CacheCreationTokens: 8000, CacheCreation1hTokens: 6000})
	observeEvent(UsageEvent{Source: "proxy", CacheCreationTokens: 500}) // flat report: all 5m

	if got := kind("cache_creation") - total0; got != 8500 {
		t.Fatalf("cache_creation grew by %v, want 8500", got)
	}
	if got := kind("cache_creation_5m") - fiveMin0; got != 2500 {
		t.Fatalf("cache_creation_5m grew by %v, want 2500", got)
	}
	if got := kind("cache_creation_1h") - oneHour0; got != 6000 {
		t.Fatalf("cache_creation_1h grew by %v, want 6000", got)
	}
}
