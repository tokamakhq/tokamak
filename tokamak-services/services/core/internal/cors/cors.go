package cors

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// DefaultAllowedOrigins contains the standard origins allowed across all services.
var DefaultAllowedOrigins = []string{
	"http://localhost",
	"http://localhost:3000",
	"http://localhost:3001",
	"http://localhost:8080",
	"http://127.0.0.1",
	"http://127.0.0.1:3000",
	"http://127.0.0.1:3001",
	"http://127.0.0.1:8080",
	"https://tokamak.sh",
	"https://dev.example.com",
	"https://api.tokamak.sh",
	"https://api-dev.example.com",
	"https://tokamak.sh",
	"http://tauri.localhost",
	"tauri://localhost",
}

// DefaultAllowedHeaders contains the standard headers allowed across all services.
var DefaultAllowedHeaders = []string{
	"Authorization",
	"Content-Type",
	"X-API-Key",
	"Idempotency-Key",
	"X-Request-Id",
	"X-Requested-With",
	"Mcp-Session-Id",
	"mcp-protocol-version",
	"X-Tool-Call-ID",
}

// DefaultAllowedMethods contains the standard HTTP methods allowed.
var DefaultAllowedMethods = []string{
	"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS",
}

// DefaultExposedHeaders contains headers exposed to the browser.
var DefaultExposedHeaders = []string{
	"X-Request-Id",
	"Content-Length",
	"Mcp-Session-Id",
	"Mcp-Protocol-Version",
}

// Config holds CORS configuration options.
type Config struct {
	// AllowedOrigins is the list of origins allowed to make requests.
	// If empty, DefaultAllowedOrigins is used.
	AllowedOrigins []string

	// AllowedHeaders is the list of headers allowed in requests.
	// If empty, DefaultAllowedHeaders is used.
	AllowedHeaders []string

	// AllowedMethods is the list of HTTP methods allowed.
	// If empty, DefaultAllowedMethods is used.
	AllowedMethods []string

	// ExposedHeaders is the list of headers exposed to the browser.
	// If empty, DefaultExposedHeaders is used.
	ExposedHeaders []string

	// AllowCredentials indicates whether credentials (cookies, auth headers) are allowed.
	AllowCredentials bool

	// MaxAge is the max age (in seconds) for preflight cache.
	// Defaults to 3600 (1 hour).
	MaxAge string
}

// DefaultConfig returns a Config with sensible defaults for all services.
func DefaultConfig() Config {
	return Config{
		AllowedOrigins:   DefaultAllowedOrigins,
		AllowedHeaders:   DefaultAllowedHeaders,
		AllowedMethods:   DefaultAllowedMethods,
		ExposedHeaders:   DefaultExposedHeaders,
		AllowCredentials: true,
		MaxAge:           "3600",
	}
}

// MergeOrigins returns a new Config with additional origins appended to the defaults.
func (c Config) MergeOrigins(extra []string) Config {
	seen := make(map[string]bool, len(c.AllowedOrigins))
	for _, o := range c.AllowedOrigins {
		seen[o] = true
	}

	merged := make([]string, len(c.AllowedOrigins))
	copy(merged, c.AllowedOrigins)

	for _, o := range extra {
		if o != "" && !seen[o] {
			merged = append(merged, o)
			seen[o] = true
		}
	}

	return Config{
		AllowedOrigins:   merged,
		AllowedHeaders:   c.AllowedHeaders,
		AllowedMethods:   c.AllowedMethods,
		ExposedHeaders:   c.ExposedHeaders,
		AllowCredentials: c.AllowCredentials,
		MaxAge:           c.MaxAge,
	}
}

// ParseOrigins splits a comma-separated string of origins into a slice.
// Useful for parsing environment variables like CORS_ALLOWED_ORIGINS.
func ParseOrigins(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}

// GinMiddleware returns a Gin middleware handler that applies CORS headers.
func GinMiddleware(cfg Config) gin.HandlerFunc {
	if len(cfg.AllowedOrigins) == 0 {
		cfg.AllowedOrigins = DefaultAllowedOrigins
	}
	if len(cfg.AllowedHeaders) == 0 {
		cfg.AllowedHeaders = DefaultAllowedHeaders
	}
	if len(cfg.AllowedMethods) == 0 {
		cfg.AllowedMethods = DefaultAllowedMethods
	}
	if len(cfg.ExposedHeaders) == 0 {
		cfg.ExposedHeaders = DefaultExposedHeaders
	}
	if cfg.MaxAge == "" {
		cfg.MaxAge = "3600"
	}

	allowedOriginSet := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		allowedOriginSet[o] = true
	}

	methods := strings.Join(cfg.AllowedMethods, ", ")
	headers := strings.Join(cfg.AllowedHeaders, ", ")
	exposed := strings.Join(cfg.ExposedHeaders, ", ")

	return func(c *gin.Context) {
		origin := c.Request.Header.Get("Origin")

		if allowedOriginSet[origin] {
			c.Writer.Header().Set("Access-Control-Allow-Origin", origin)
			if cfg.AllowCredentials {
				c.Writer.Header().Set("Access-Control-Allow-Credentials", "true")
			}
		}

		c.Writer.Header().Set("Access-Control-Allow-Methods", methods)
		c.Writer.Header().Set("Access-Control-Allow-Headers", headers)
		c.Writer.Header().Set("Access-Control-Expose-Headers", exposed)
		c.Writer.Header().Set("Access-Control-Max-Age", cfg.MaxAge)

		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}

// NetHTTPMiddleware returns a net/http middleware that applies CORS headers.
// Used by services that don't use Gin (e.g. memory-tools).
func NetHTTPMiddleware(cfg Config) func(http.Handler) http.Handler {
	if len(cfg.AllowedOrigins) == 0 {
		cfg.AllowedOrigins = DefaultAllowedOrigins
	}
	if len(cfg.AllowedHeaders) == 0 {
		cfg.AllowedHeaders = DefaultAllowedHeaders
	}
	if len(cfg.AllowedMethods) == 0 {
		cfg.AllowedMethods = DefaultAllowedMethods
	}
	if len(cfg.ExposedHeaders) == 0 {
		cfg.ExposedHeaders = DefaultExposedHeaders
	}
	if cfg.MaxAge == "" {
		cfg.MaxAge = "3600"
	}

	allowedOriginSet := make(map[string]bool, len(cfg.AllowedOrigins))
	for _, o := range cfg.AllowedOrigins {
		allowedOriginSet[o] = true
	}

	methods := strings.Join(cfg.AllowedMethods, ", ")
	headers := strings.Join(cfg.AllowedHeaders, ", ")
	exposed := strings.Join(cfg.ExposedHeaders, ", ")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")

			if allowedOriginSet[origin] {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				if cfg.AllowCredentials {
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
			}

			w.Header().Set("Access-Control-Allow-Methods", methods)
			w.Header().Set("Access-Control-Allow-Headers", headers)
			w.Header().Set("Access-Control-Expose-Headers", exposed)
			w.Header().Set("Access-Control-Max-Age", cfg.MaxAge)

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
