package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/contract/browserauth"
)

const refreshTokenCookieName = "refresh_token"
const refreshPolicyKey = "tokamak.refresh_cookie_policy"

func credentialCacheHeaders(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
}

func credentialRouteCacheHeaders(c *gin.Context) {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if path == "/auth/preview-login" || path == "/auth/refresh-token" || path == "/auth/logout" || strings.HasPrefix(path, "/auth/password/") || strings.HasPrefix(path, "/auth/email-code/") {
		credentialCacheHeaders(c)
		// CoreCompat may copy upstream cache headers later. Reassert policy at
		// commit so an upstream response cannot make credentials cacheable.
		c.Writer = &credentialCacheWriter{ResponseWriter: c.Writer}
	}
}

type credentialCacheWriter struct{ gin.ResponseWriter }

func (w *credentialCacheWriter) protect() {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}
func (w *credentialCacheWriter) WriteHeader(status int) {
	w.protect()
	w.ResponseWriter.WriteHeader(status)
}
func (w *credentialCacheWriter) WriteHeaderNow() { w.protect(); w.ResponseWriter.WriteHeaderNow() }
func (w *credentialCacheWriter) Write(body []byte) (int, error) {
	w.protect()
	return w.ResponseWriter.Write(body)
}
func (w *credentialCacheWriter) WriteString(body string) (int, error) {
	w.protect()
	return w.ResponseWriter.WriteString(body)
}
func (w *credentialCacheWriter) Flush() { w.protect(); w.ResponseWriter.Flush() }

func cookiePolicy(c *gin.Context) *browserauth.Policy {
	p, _ := c.Get(refreshPolicyKey)
	policy, _ := p.(*browserauth.Policy)
	return policy
}

func handleTokenRoutes(c *gin.Context, svc *application.TokenService) bool {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	switch path {
	case "/auth/preview-login", "/auth/refresh-token", "/auth/logout":
	default:
		return false
	}
	credentialCacheHeaders(c)
	// Match independently of service availability, so GET logout can never
	// fall through to CoreCompat, revoke a token or mutate a cookie.
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", http.MethodPost)
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return true
	}
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth token service is not configured"})
		return true
	}
	switch path {
	case "/auth/preview-login":
		handlePreviewLogin(c, svc)
	case "/auth/refresh-token":
		handleRefresh(c, svc)
	case "/auth/logout":
		handleLogout(c, svc)
	}
	return true
}

// Session-setting routes validate every supplied Origin; requests carrying a
// refresh cookie must supply it. Origin-less non-browser clients without a
// cookie retain the explicit credential contract.
func sessionOriginAllowed(c *gin.Context, require bool) bool {
	values := c.Request.Header.Values("Origin")
	if !require && len(values) == 0 {
		return true
	}
	if cookiePolicy(c).Allows(values) {
		return true
	}
	c.JSON(http.StatusForbidden, gin.H{"error": "browser origin is not allowed"})
	return false
}

func hasRefreshCookie(c *gin.Context) bool {
	_, err := c.Request.Cookie(refreshTokenCookieName)
	return err == nil
}

func handlePreviewLogin(c *gin.Context, svc *application.TokenService) {
	credentialCacheHeaders(c)
	if !sessionOriginAllowed(c, hasRefreshCookie(c)) {
		return
	}
	resp, err := svc.PreviewLogin(c.Request.Context())
	if err != nil {
		status := http.StatusInternalServerError
		if strings.Contains(err.Error(), "not enabled") {
			status = http.StatusNotFound
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	setRefreshCookie(c, resp.RefreshToken, resp.RefreshExpiresAt)
	c.JSON(http.StatusOK, resp)
}

func handleRefresh(c *gin.Context, svc *application.TokenService) {
	credentialCacheHeaders(c)
	refreshToken, source := refreshTokenFromRequest(c)
	if !sessionOriginAllowed(c, source == refreshSourceCookie) {
		return
	}
	if refreshToken == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "refresh_token required"})
		return
	}
	resp, err := svc.Refresh(c.Request.Context(), refreshToken)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired refresh token"})
		return
	}
	setRefreshCookie(c, resp.RefreshToken, resp.RefreshExpiresAt)
	c.JSON(http.StatusOK, resp)
}

func handleLogout(c *gin.Context, svc *application.TokenService) {
	credentialCacheHeaders(c)
	refreshToken, source := refreshTokenFromRequest(c)
	if !sessionOriginAllowed(c, source == refreshSourceCookie) {
		return
	}
	if err := svc.Logout(c.Request.Context(), refreshToken); err != nil && !errors.Is(err, application.ErrAuthDisabled) {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to logout"})
		return
	}
	clearRefreshCookie(c)
	c.JSON(http.StatusOK, gin.H{"status": "logged out"})
}

type refreshSource uint8

const (
	refreshSourceNone refreshSource = iota
	refreshSourceCookie
	refreshSourceBody
	refreshSourceHeader
)

func refreshTokenFromRequest(c *gin.Context) (string, refreshSource) {
	// A present cookie (even empty) cannot be bypassed by a body/header token.
	if cookie, err := c.Cookie(refreshTokenCookieName); err == nil {
		return strings.TrimSpace(cookie), refreshSourceCookie
	}
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, passwordRequestMaxBytes)
	if err := c.ShouldBindJSON(&body); err == nil && strings.TrimSpace(body.RefreshToken) != "" {
		return strings.TrimSpace(body.RefreshToken), refreshSourceBody
	}
	header := strings.TrimSpace(c.GetHeader("Authorization"))
	if header == "" {
		return "", refreshSourceNone
	}
	if len(header) > len("Bearer ") && strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		return strings.TrimSpace(header[len("Bearer "):]), refreshSourceHeader
	}
	return header, refreshSourceHeader
}

func setRefreshCookie(c *gin.Context, value string, expires time.Time) {
	http.SetCookie(c.Writer, &http.Cookie{ //nolint:gosec // G124: HttpOnly, SameSite and the request-derived Secure policy are all set
		Name: refreshTokenCookieName, Value: value, Path: "/", Expires: expires,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: cookiePolicy(c).Secure(),
	})
}

func clearRefreshCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{ //nolint:gosec // G124: HttpOnly, SameSite and the request-derived Secure policy are all set
		Name: refreshTokenCookieName, Value: "", Path: "/", Expires: time.Unix(0, 0), MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: cookiePolicy(c).Secure(),
	})
}
