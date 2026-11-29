package platformstatus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tokamak/core/internal/config"
	domain "tokamak/core/internal/domain/platformstatus"
)

func TestProbesAndCache(t *testing.T) {
	var calls atomic.Int32
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/readyz" {
			t.Errorf("probe path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer auth.Close()
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer billing.Close()

	collector := NewCollector(&config.Config{AuthServiceURL: auth.URL + "/", BillingURL: billing.URL}, nil, nil, nil)
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	collector.now = func() time.Time { return clock }

	snapshot := collector.Snapshot(context.Background(), time.Minute)
	probes := map[string]*domain.Probe{}
	for _, service := range snapshot.Services {
		probes[service.Service] = service.Probe
	}
	if probe := probes["auth"]; probe == nil || !probe.OK {
		t.Fatalf("auth probe: %+v", probe)
	}
	if probe := probes["billing"]; probe == nil || probe.OK || !strings.Contains(probe.Detail, "HTTP 503") {
		t.Fatalf("billing probe: %+v", probe)
	}
	if probe := probes["core"]; probe == nil || !probe.Skipped {
		t.Fatalf("core probe without a database: %+v", probe)
	}

	collector.Snapshot(context.Background(), time.Minute)
	if calls.Load() != 1 {
		t.Fatalf("a fresh snapshot is reused, got %d probe calls", calls.Load())
	}
	clock = clock.Add(2 * time.Minute)
	collector.Snapshot(context.Background(), time.Minute)
	if calls.Load() != 2 {
		t.Fatalf("an expired snapshot is recollected, got %d probe calls", calls.Load())
	}
}

func TestHostOfDropsCredentialsAndPath(t *testing.T) {
	if got := hostOf("https://user:pass@id.example:8443/realms/tokamak/certs?x=1"); got != "id.example:8443" {
		t.Fatalf("hostOf: %s", got)
	}
}
