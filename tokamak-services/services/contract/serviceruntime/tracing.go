package serviceruntime

import (
	"context"
	"net/http"
	"strconv"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// StartTracing wires a real OTLP/HTTP span exporter + batching
// TracerProvider when OTEL_ENABLED is truthy, and installs it as the
// global provider so the otelhttp instrumentation already in place
// actually EXPORTS spans.
//
// Without this, InitOTel only installs the W3C propagator and the global
// TracerProvider stays a no-op — spans propagate across hops (traceparent
// flows gateway → core) but are never exported anywhere. Call AFTER
// InitOTel so the propagator is already set.
//
// Connection settings come from the standard OTEL_EXPORTER_OTLP_* env
// vars (read directly by otlptracehttp.New), e.g.
//
//	OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318
//	OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20...   (optional)
//
// Sampling honors OTEL_TRACES_SAMPLER_ARG (ratio 0..1, default 1.0).
//
// Returns a shutdown func that flushes the batch processor and closes the
// exporter. Safe to `defer` unconditionally: it is a no-op when tracing is
// disabled or exporter init failed (failure degrades, never blocks boot).
func StartTracing(ctx context.Context, serviceName string) func(context.Context) error {
	noop := func(context.Context) error { return nil }
	if !BoolEnv("OTEL_ENABLED") {
		return noop
	}

	// Master switch for outbound HTTP spans: wrap the process-wide default
	// transport once. Every http.Client with a nil Transport (the vast
	// majority here — they only set Timeout) routes through it, so bespoke
	// clients get client spans + traceparent injection with zero per-call
	// edits. Clients that set their OWN Transport (resty, aws-sdk) are
	// instrumented at their construction site instead.
	http.DefaultTransport = otelhttp.NewTransport(http.DefaultTransport)

	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		log.Warn().Err(err).Str("service", serviceName).Msg("otel: trace exporter init failed; tracing disabled")
		return noop
	}

	// Empty schema URL on the custom attributes so resource.Merge never
	// conflicts with resource.Default()'s schema (which tracks whatever
	// semconv version the SDK ships). Literal attribute keys keep this
	// stable across otel/semconv version bumps.
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			"",
			attribute.String("service.name", serviceName),
			attribute.String("service.version", Env("VERSION_TAG", "dev")),
			attribute.String("deployment.environment", Env("OTEL_ENVIRONMENT", Env("ENVIRONMENT", "development"))),
			attribute.String("git_sha", Env("GIT_SHA", Env("VERSION_TAG", "dev"))),
		),
	)
	if err != nil {
		res = resource.NewWithAttributes("", attribute.String("service.name", serviceName))
	}

	ratio := 1.0
	if raw := Env("OTEL_TRACES_SAMPLER_ARG", ""); raw != "" {
		if v, perr := strconv.ParseFloat(raw, 64); perr == nil {
			ratio = v
		}
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	otel.SetTracerProvider(tp)

	log.Info().
		Str("service", serviceName).
		Str("endpoint", Env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318")).
		Float64("sampler_ratio", ratio).
		Msg("otel: trace exporter started")

	return tp.Shutdown
}
