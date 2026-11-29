package serviceruntime

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

func NewRouter(serviceName string) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(traceContextMiddleware())
	// Inbound server span per request. Runs AFTER traceContextMiddleware so
	// the span is a child of the extracted remote trace, and BEFORE the
	// handlers so any otelhttp client span on an outbound hop nests under
	// it. No-op (non-recording) when OTEL_ENABLED is off / no exporter is
	// installed; covers every current and future route with zero per-route
	// wiring.
	router.Use(otelgin.Middleware(serviceName))
	router.Use(requestIDMiddleware())
	router.Use(loggingMiddleware(serviceName, log.Logger))
	return router
}

// MountOpenAPI serves the swag-generated swagger.json at /openapi.json
// and /swagger.json without auth so docs tools, the gateway aggregator,
// and CI generators can fetch it directly. specPath is the on-disk path
// to the file produced by `swag init` (typically `./swagger/swagger.json`
// relative to the service's working directory).
//
// Mount before any auth middleware so the spec stays reachable for
// unauthenticated consumers. Identical 15-line helper used to be
// copy-pasted into ads/auth servers; this central version is the
// source of truth.
func MountOpenAPI(router *gin.Engine, specPath string) {
	handler := func(c *gin.Context) {
		c.Header("Content-Type", "application/json")
		c.File(specPath)
	}
	router.GET("/openapi.json", handler)
	router.GET("/swagger.json", handler)
}

func MountHealth(router *gin.Engine, serviceName string, ready func(context.Context) error) {
	router.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "service": serviceName})
	})
	router.GET("/readyz", func(c *gin.Context) {
		if ready != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			defer cancel()
			if err := ready(ctx); err != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{
					"status":  "not_ready",
					"service": serviceName,
					"error":   err.Error(),
				})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready", "service": serviceName})
	})
}

func traceContextMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := otel.GetTextMapPropagator().Extract(c.Request.Context(), propagation.HeaderCarrier(c.Request.Header))
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

func requestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if id == "" {
			id = uuid.NewString()
		}
		c.Request.Header.Set("X-Request-ID", id)
		c.Writer.Header().Set("X-Request-ID", id)
		c.Next()
	}
}

func loggingMiddleware(serviceName string, logger zerolog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		logger.Info().
			Str("service", serviceName).
			Str("method", c.Request.Method).
			Str("path", c.Request.URL.Path).
			Int("status", c.Writer.Status()).
			Dur("duration", time.Since(start)).
			Msg("request completed")
	}
}
