package middlewares

import (
	"github.com/gin-gonic/gin"
	"tokamak/core/internal/cors"
)

// CORSMiddlewareWithConfig returns a CORS middleware configured with optional extra origins.
// extraOrigins is a comma-separated string of additional allowed origins (from CORS_EXTRA_ORIGINS env).
func CORSMiddlewareWithConfig(extraOrigins string) gin.HandlerFunc {
	cfg := cors.DefaultConfig()
	if extra := cors.ParseOrigins(extraOrigins); len(extra) > 0 {
		cfg = cfg.MergeOrigins(extra)
	}
	return cors.GinMiddleware(cfg)
}
