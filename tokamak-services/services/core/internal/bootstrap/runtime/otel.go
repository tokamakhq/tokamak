// Package runtime — OTel bootstrap.
//
// Plan §7 / Phase 4.1: gateway and core both export traces under
// distinct OTEL_SERVICE_NAMEs, and a single client request produces
// ONE trace spanning both services. To make traceparent flow across
// the gateway → core hop we need:
//
//  1. A global TextMapPropagator that knows the W3C `traceparent` /
//     `tracestate` / `baggage` header set. We install
//     propagation.NewCompositeTextMapPropagator(TraceContext, Baggage)
//     at boot so it kicks in regardless of OTEL_ENABLED state.
//
//  2. An inbound gin middleware that extracts the propagated context
//     from request headers and stores it on the request's Context().
//     The HTTPDispatcher's otelhttp.NewTransport then injects on the
//     outbound call.
//
// Without a real OTel SDK configured (OTEL_ENABLED=false, the default
// in dev compose), the global TracerProvider is a no-op. The propagator
// still copies inbound `traceparent` headers through — see
// http_dispatcher_trace_test.go for the wire-level guarantee.
package runtime

import (
	"context"
	"net/http"
	"os"
	"strconv"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"tokamak/core/internal/config"
)

// initOTelPropagation sets the global W3C trace-context + baggage
// propagator and returns the chosen OTEL_SERVICE_NAME for downstream logging.
func initOTelPropagation(mode Mode) string {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	serviceName := os.Getenv("OTEL_SERVICE_NAME")
	if serviceName == "" {
		serviceName = "tokamak-core"
		// Surface the choice for child processes / instrumentation that
		// reads the env directly.
		_ = os.Setenv("OTEL_SERVICE_NAME", serviceName)
	}
	return serviceName
}

// The companion ExtractTraceparent gin middleware lives in
// internal/shared/middleware so http_server.go can mount it alongside
// the rest of the shared chain.

// startTracerProvider wires a real OTLP/HTTP span exporter + batching
// TracerProvider when OTEL_ENABLED is truthy, and installs it globally so
// the otelhttp-instrumented dispatcher actually EXPORTS spans (not just
// propagates traceparent). Call AFTER initOTelPropagation.
//
// Connection settings come from the standard OTEL_EXPORTER_OTLP_* env vars
// read directly by otlptracehttp.New (e.g.
// OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector:4318,
// OTEL_EXPORTER_OTLP_HEADERS=...). Sampling honors OTEL_TRACES_SAMPLER_ARG
// (ratio 0..1, default 1.0).
//
// Returns a shutdown func that flushes the batch processor; safe to defer
// unconditionally — a no-op when disabled or exporter init failed, so a
// bad endpoint degrades observability rather than blocking boot.
func startTracerProvider(ctx context.Context, serviceName string) func(context.Context) error {
	noop := func(context.Context) error { return nil }
	if !envBool("OTEL_ENABLED") {
		return noop
	}

	// Master switch for outbound HTTP spans: wrap the process-wide default
	// transport once. Every http.Client with a nil Transport (most clients
	// here only set Timeout) routes through it, so LLM, search, billing and
	// identity calls get client spans + traceparent injection with
	// no per-call edits. Clients with their OWN Transport (resty, aws-sdk)
	// are instrumented at their construction site.
	http.DefaultTransport = otelhttp.NewTransport(http.DefaultTransport)

	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		log.Warn().Err(err).Str("service", serviceName).Msg("otel: trace exporter init failed; tracing disabled")
		return noop
	}

	// Empty schema URL on the custom attributes so resource.Merge never
	// conflicts with resource.Default()'s schema. Literal attribute keys
	// keep this stable across otel/semconv version bumps.
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			"",
			attribute.String("service.name", serviceName),
			attribute.String("service.version", envDefault("VERSION_TAG", config.Version)),
			attribute.String("deployment.environment", envDefault("OTEL_ENVIRONMENT", envDefault("ENVIRONMENT", "development"))),
			attribute.String("git_sha", envDefault("GIT_SHA", envDefault("VERSION_TAG", config.Version))),
		),
	)
	if err != nil {
		res = resource.NewWithAttributes("", attribute.String("service.name", serviceName))
	}

	ratio := 1.0
	if raw := envDefault("OTEL_TRACES_SAMPLER_ARG", ""); raw != "" {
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
		Str("endpoint", envDefault("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318")).
		Float64("sampler_ratio", ratio).
		Msg("otel: trace exporter started")

	return tp.Shutdown
}
