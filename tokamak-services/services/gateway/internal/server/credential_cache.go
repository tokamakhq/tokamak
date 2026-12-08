package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// credentialRouteCacheHeaders protects browser-session credential responses at
// the public edge, including refusals produced before the request reaches Auth
// or Core. The downstream services enforce the same policy for responses they
// generate; this layer covers gateway body, admission, access, rate and
// transport errors.
func credentialRouteCacheHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isCredentialRoute(c.Request.URL.Path) {
			c.Next()
			return
		}
		protectCredentialCacheHeaders(c.Writer)
		c.Writer = &credentialCacheWriter{ResponseWriter: c.Writer}
		c.Next()
	}
}

func isCredentialRoute(path string) bool {
	path = strings.TrimPrefix(path, "/api")
	switch path {
	case "/v1/auth/oidc/token", "/auth/preview-login", "/auth/refresh-token", "/auth/logout":
		return true
	default:
		// /auth/mcp/ mirrors Auth's own no-store scope for MCP OAuth, whose
		// token and approval responses carry codes and tokens.
		return strings.HasPrefix(path, "/auth/password/") || strings.HasPrefix(path, "/auth/email-code/") ||
			strings.HasPrefix(path, "/auth/google/") ||
			strings.HasPrefix(path, "/auth/mcp/")
	}
}

type credentialCacheWriter struct{ gin.ResponseWriter }

// Unwrap preserves net/http ResponseController capabilities for middleware
// installed after this wrapper, including request-body read deadlines.
func (w *credentialCacheWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *credentialCacheWriter) protect() { protectCredentialCacheHeaders(w.ResponseWriter) }

func (w *credentialCacheWriter) WriteHeader(status int) {
	w.protect()
	w.ResponseWriter.WriteHeader(status)
}

func (w *credentialCacheWriter) WriteHeaderNow() {
	w.protect()
	w.ResponseWriter.WriteHeaderNow()
}

func (w *credentialCacheWriter) Write(body []byte) (int, error) {
	w.protect()
	return w.ResponseWriter.Write(body)
}

func (w *credentialCacheWriter) WriteString(body string) (int, error) {
	w.protect()
	return w.ResponseWriter.WriteString(body)
}

func (w *credentialCacheWriter) Flush() {
	w.protect()
	w.ResponseWriter.Flush()
}

func protectCredentialCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}
