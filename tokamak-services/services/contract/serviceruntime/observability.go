package serviceruntime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/grafana/pyroscope-go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func InitOTel(serviceName string) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	if serviceName != "" && strings.TrimSpace(Env("OTEL_SERVICE_NAME", "")) == "" {
		_ = setenv("OTEL_SERVICE_NAME", serviceName)
	}
}

// metricsRegistry is the process's ONE Prometheus registry.
//
// It is package-level rather than created inside StartMetricsListener so a
// service can register its own collectors without having to do it before the
// listener starts. Registration order used to be load-bearing — a collector
// registered after the listener was built went to a registry nobody scraped,
// and the symptom was a metric that simply never appeared. A single lazily
// created registry removes the ordering constraint entirely.
var (
	metricsRegistryOnce sync.Once
	metricsRegistry     *prometheus.Registry
)

// MetricsRegistry returns the registry the /metrics listener serves.
func MetricsRegistry() *prometheus.Registry {
	metricsRegistryOnce.Do(func() { metricsRegistry = prometheus.NewRegistry() })
	return metricsRegistry
}

// RegisterMetrics adds service-owned collectors to the scraped registry.
//
// It tolerates a duplicate registration rather than panicking, because the
// alternative makes a test that builds two service instances in one process
// crash on the second — and "the metric was already registered" is never a
// reason to fail a request path.
func RegisterMetrics(cs ...prometheus.Collector) {
	reg := MetricsRegistry()
	for _, c := range cs {
		if err := reg.Register(c); err != nil {
			var already prometheus.AlreadyRegisteredError
			if errors.As(err, &already) {
				continue
			}
			log.Warn().Err(err).Msg("metrics collector registration failed")
		}
	}
}

func StartMetricsListener(ctx context.Context, serviceName string, port int) {
	if port <= 0 {
		log.Warn().Str("service", serviceName).Msg("metrics listener disabled")
		return
	}
	registry := MetricsRegistry()
	RegisterMetrics(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewBuildInfoCollector(),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "tokamak_service_up",
			Help:        "Constant 1 while the service process is alive.",
			ConstLabels: prometheus.Labels{"service": serviceName},
		}, func() float64 { return 1 }),
	)
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		Registry:          registry,
		EnableOpenMetrics: true,
	}))
	srv := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Info().Str("service", serviceName).Int("port", port).Msg("metrics listener starting")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error().Err(err).Str("service", serviceName).Int("port", port).Msg("metrics listener exited")
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
}

func StartPyroscope(serviceName string) func() {
	if !BoolEnv("PYROSCOPE_ENABLED") {
		return func() {}
	}
	if rate := IntEnv("PYROSCOPE_MUTEX_PROFILE_FRACTION", 0); rate > 0 {
		goruntime.SetMutexProfileFraction(rate)
	}
	if rate := IntEnv("PYROSCOPE_BLOCK_PROFILE_RATE", 0); rate > 0 {
		goruntime.SetBlockProfileRate(rate)
	}
	// The client's StandardLogger prints a [DEBUG] line to stdout for every
	// profile upload (~4/15s per pod) — opt-in only; nil keeps it silent.
	var clientLogger pyroscope.Logger
	if BoolEnv("PYROSCOPE_DEBUG") {
		clientLogger = pyroscope.StandardLogger
	}
	cfg := pyroscope.Config{
		ApplicationName: serviceName,
		ServerAddress:   Env("PYROSCOPE_SERVER_ADDRESS", "http://pyroscope:4040"),
		Logger:          clientLogger,
		Tags: map[string]string{
			"service":      serviceName,
			"environment":  Env("PYROSCOPE_ENVIRONMENT", Env("ENVIRONMENT", "development")),
			"version":      Env("VERSION_TAG", "dev"),
			"git_sha":      Env("GIT_SHA", Env("VERSION_TAG", "dev")),
			"runtime_mode": serviceName,
		},
		ProfileTypes: profileTypesFromEnv(),
	}
	if user := Env("PYROSCOPE_BASIC_AUTH_USER", ""); user != "" {
		cfg.BasicAuthUser = user
	}
	if pass := Env("PYROSCOPE_BASIC_AUTH_PASSWORD", ""); pass != "" {
		cfg.BasicAuthPassword = pass
	}
	if tenantID := Env("PYROSCOPE_TENANT_ID", ""); tenantID != "" {
		cfg.TenantID = tenantID
	}
	profiler, err := pyroscope.Start(cfg)
	if err != nil {
		log.Warn().Err(err).Str("service", serviceName).Msg("pyroscope profiler disabled")
		return func() {}
	}
	log.Info().Str("service", serviceName).Msg("pyroscope profiler started")
	return func() {
		if err := profiler.Stop(); err != nil {
			log.Warn().Err(err).Str("service", serviceName).Msg("pyroscope profiler stop failed")
		}
	}
}

func profileTypesFromEnv() []pyroscope.ProfileType {
	raw := strings.TrimSpace(Env("PYROSCOPE_PROFILE_TYPES", ""))
	if raw == "" {
		return []pyroscope.ProfileType{
			pyroscope.ProfileCPU,
			pyroscope.ProfileAllocObjects,
			pyroscope.ProfileAllocSpace,
			pyroscope.ProfileInuseObjects,
			pyroscope.ProfileInuseSpace,
			pyroscope.ProfileGoroutines,
		}
	}
	var out []pyroscope.ProfileType
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "cpu":
			out = append(out, pyroscope.ProfileCPU)
		case "alloc_objects", "alloc-objects":
			out = append(out, pyroscope.ProfileAllocObjects)
		case "alloc_space", "alloc-space":
			out = append(out, pyroscope.ProfileAllocSpace)
		case "inuse_objects", "inuse-objects":
			out = append(out, pyroscope.ProfileInuseObjects)
		case "inuse_space", "inuse-space":
			out = append(out, pyroscope.ProfileInuseSpace)
		case "goroutines", "goroutine":
			out = append(out, pyroscope.ProfileGoroutines)
		case "mutex_count", "mutex-count":
			out = append(out, pyroscope.ProfileMutexCount)
		case "mutex_duration", "mutex-duration":
			out = append(out, pyroscope.ProfileMutexDuration)
		case "block_count", "block-count":
			out = append(out, pyroscope.ProfileBlockCount)
		case "block_duration", "block-duration":
			out = append(out, pyroscope.ProfileBlockDuration)
		}
	}
	if len(out) == 0 {
		return []pyroscope.ProfileType{pyroscope.ProfileCPU}
	}
	return out
}
