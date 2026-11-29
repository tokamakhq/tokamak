// Metrics exposition for the gateway/core split. Plan §7 / Phase 4.2.
//
// Uses prometheus/client_golang for the wire-level exposition so the
// Prometheus default-collector metrics (process/go/build_info) are
// emitted automatically alongside the tokamak-specific gauges. The
// custom registry stays per-process so /metrics on the gateway and on
// the core report only that binary's series — no cross-process leakage
// even when both run on the same host.
package runtime

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/domain/authsync"
	"tokamak/core/internal/domain/inferencemetrics"
	"tokamak/core/internal/domain/jobmetrics"
	"tokamak/core/internal/domain/mcpactivity"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/usagetracking"
	coreauth "tokamak/core/internal/handlers/auth"
	"tokamak/core/internal/handlers/insightsmcp"
)

// promRegistry is the per-process registry. We deliberately do NOT use
// the global prometheus.DefaultRegisterer so a future package can't
// inject metrics from another scope (e.g. a test) into the live
// /metrics output. promhttp.HandlerFor(promRegistry, ...) binds the
// registry explicitly.
var promRegistry = prometheus.NewRegistry()

var (
	runtimeModeGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_runtime_mode",
		Help: "Mode label for this binary; constant 1.",
	}, []string{"mode"})

	jwksLastRefreshGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "tokamak_gateway_jwks_last_refresh_seconds_ago",
		Help: "Seconds since the JWKS client last fetched a fresh document. -1 if it has never succeeded.",
	})

	peerReachableGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_peer_reachable",
		Help: "1 when the peer service was reachable on the last probe, else 0.",
	}, []string{"peer"})

	peerReachableAgeGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "tokamak_peer_reachable_age_seconds",
		Help: "Seconds since the last peer reachability probe.",
	}, []string{"peer"})
)

func init() {
	promRegistry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewBuildInfoCollector(),
		runtimeModeGauge,
		jwksLastRefreshGauge,
		peerReachableGauge,
		peerReachableAgeGauge,
	)
	// Request-grade usage series (analytics A4). The collectors live in the
	// usagetracking domain package; registration stays here so the explicit
	// per-process registry remains the only exposition path.
	promRegistry.MustRegister(usagetracking.PrometheusCollectors()...)
	promRegistry.MustRegister(authsync.PrometheusCollectors()...)
	// Inference-path series: stream ends, rejects by stage, cooldown
	// parks and upstream connection reuse.
	promRegistry.MustRegister(inferencemetrics.PrometheusCollectors()...)
	promRegistry.MustRegister(jobmetrics.PrometheusCollectors()...)
	promRegistry.MustRegister(insightsmcp.PrometheusCollectors()...)
	promRegistry.MustRegister(mcpactivity.PrometheusCollectors()...)
	// Inbox-mode provider sync: automatic pauses, resumes and inbox size.
	promRegistry.MustRegister(model.CatalogPrometheusCollectors()...)
	// Initialize the JWKS gauge to -1 so a scrape immediately after boot
	// observes "no refresh yet" rather than 0 (which would falsely satisfy
	// the GatewayJWKSStale alert until the first refresh).
	jwksLastRefreshGauge.Set(-1)
}

// metricsState keeps the JWKS client pointer + the most recent peer
// label so the GaugeFunc-style updaters can sample on demand.
type metricsState struct {
	mu        sync.RWMutex
	mode      Mode
	peerLabel string
	jwks      *coreauth.JWKSClient
}

var metrics = &metricsState{}

// setMode is called once at boot to publish the runtime mode on the
// metrics surface.
func setMode(m Mode) {
	metrics.mu.Lock()
	metrics.mode = m
	metrics.peerLabel = "db"
	metrics.mu.Unlock()
	runtimeModeGauge.WithLabelValues(string(m)).Set(1)
}

// setJWKSClient records the JWKS client used by AcceptGatewayJWT so
// the metrics goroutine can poll its last-refresh age.
func setJWKSClient(c *coreauth.JWKSClient) {
	metrics.mu.Lock()
	metrics.jwks = c
	metrics.mu.Unlock()
}

// pollJWKSAge sets the jwks_last_refresh gauge. Polled every second
// from startMetricsListener so the gauge reflects wall-clock age
// without each scrape having to walk into the JWKS client.
func pollJWKSAge() {
	metrics.mu.RLock()
	jwks := metrics.jwks
	metrics.mu.RUnlock()
	if jwks == nil {
		jwksLastRefreshGauge.Set(-1)
		return
	}
	age := jwks.LastRefreshAge()
	if age < 0 {
		jwksLastRefreshGauge.Set(-1)
		return
	}
	jwksLastRefreshGauge.Set(age.Seconds())
}

// startMetricsListener binds /metrics on cfg.MetricsPort using
// promhttp's standard handler bound to the per-process registry. A
// background goroutine ticks the JWKS age + peer-age gauges so the
// values stay current between probes. The listener is a separate
// http.Server from the gin engine so an inbound /metrics scrape cannot
// collide with any business route.
func startMetricsListener(ctx context.Context, port int) {
	if port <= 0 {
		log.Warn().Msg("metrics: MetricsPort <= 0; metrics listener disabled")
		return
	}
	mux := http.NewServeMux()
	promHandler := promhttp.HandlerFor(promRegistry, promhttp.HandlerOpts{
		Registry:          promRegistry,
		EnableOpenMetrics: true,
	})
	mux.HandleFunc("/metrics", promHandler.ServeHTTP)
	addr := fmt.Sprintf(":%d", port)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Info().Int("port", port).Msg("metrics: listener starting")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Int("port", port).Msg("metrics: listener exited")
		}
	}()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				pollJWKSAge()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
}
