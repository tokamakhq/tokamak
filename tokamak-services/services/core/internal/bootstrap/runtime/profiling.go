package runtime

import (
	"os"
	goruntime "runtime"
	"strconv"
	"strings"

	"github.com/grafana/pyroscope-go"
	"github.com/rs/zerolog/log"

	"tokamak/core/internal/config"
)

func startPyroscopeProfiler(mode Mode, serviceName string) func() {
	if !envBool("PYROSCOPE_ENABLED") {
		return func() {}
	}
	serverAddress := strings.TrimSpace(os.Getenv("PYROSCOPE_SERVER_ADDRESS"))
	if serverAddress == "" {
		serverAddress = "http://pyroscope:4040"
	}
	if serviceName == "" {
		serviceName = defaultServiceName(mode)
	}
	if rate := envInt("PYROSCOPE_MUTEX_PROFILE_FRACTION"); rate > 0 {
		goruntime.SetMutexProfileFraction(rate)
	}
	if rate := envInt("PYROSCOPE_BLOCK_PROFILE_RATE"); rate > 0 {
		goruntime.SetBlockProfileRate(rate)
	}

	// The client's StandardLogger prints a [DEBUG] line to stdout for every
	// profile upload (~4/15s per pod) — opt-in only; nil keeps it silent.
	var clientLogger pyroscope.Logger
	if envBool("PYROSCOPE_DEBUG") {
		clientLogger = pyroscope.StandardLogger
	}
	cfg := pyroscope.Config{
		ApplicationName: serviceName,
		ServerAddress:   serverAddress,
		Logger:          clientLogger,
		Tags: map[string]string{
			"service":      serviceName,
			"environment":  envDefault("PYROSCOPE_ENVIRONMENT", envDefault("ENVIRONMENT", "development")),
			"version":      config.Version,
			"git_sha":      envDefault("GIT_SHA", envDefault("VERSION_TAG", config.Version)),
			"runtime_mode": string(mode),
		},
		ProfileTypes: profileTypesFromEnv(),
	}
	if user := strings.TrimSpace(os.Getenv("PYROSCOPE_BASIC_AUTH_USER")); user != "" {
		cfg.BasicAuthUser = user
	}
	if pass := strings.TrimSpace(os.Getenv("PYROSCOPE_BASIC_AUTH_PASSWORD")); pass != "" {
		cfg.BasicAuthPassword = pass
	}
	if tenantID := strings.TrimSpace(os.Getenv("PYROSCOPE_TENANT_ID")); tenantID != "" {
		cfg.TenantID = tenantID
	}
	if envBool("PYROSCOPE_DISABLE_GC_RUNS") {
		cfg.DisableGCRuns = true
	}

	profiler, err := pyroscope.Start(cfg)
	if err != nil {
		log.Warn().Err(err).Str("service", serviceName).Str("server", serverAddress).Msg("pyroscope: profiler disabled")
		return func() {}
	}
	log.Info().Str("service", serviceName).Str("server", serverAddress).Msg("pyroscope: profiler started")
	return func() {
		if err := profiler.Stop(); err != nil {
			log.Warn().Err(err).Str("service", serviceName).Msg("pyroscope: profiler stop failed")
		}
	}
}

func defaultServiceName(mode Mode) string {
	return "tokamak-core"
}

func profileTypesFromEnv() []pyroscope.ProfileType {
	raw := strings.TrimSpace(os.Getenv("PYROSCOPE_PROFILE_TYPES"))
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

func envDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "t", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

func envInt(key string) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return v
}
