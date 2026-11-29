package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/passwordauth"
)

// Tokamak's own email-and-password sign-in. Every route is public — the
// caller holds no credential yet — and reaches this service through the
// gateway's plain /auth mount, which IP-limits it and counts a 401 from here
// toward its brute-force gate. The limiters below add per-account bounds
// that an IP limit cannot express.
//
// Error bodies carry a stable `code` the clients branch on, and never echo a
// password or say whether an address has an account.

const passwordRequestMaxBytes = 8 << 10

var (
	passwordLoginIPLimiter    = newRateLimiter(30, time.Minute)
	passwordLoginEmailLimiter = newRateLimiter(10, time.Minute)
	passwordSignupIPLimiter   = newRateLimiter(10, time.Hour)
	passwordMailIPLimiter     = newRateLimiter(10, 10*time.Minute)
	passwordMailEmailLimiter  = newRateLimiter(3, 10*time.Minute)
	passwordLinkIPLimiter     = newRateLimiter(30, time.Minute)
)

func handlePasswordRoutes(c *gin.Context, svc *application.PasswordAuthService) bool {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api")
	if !strings.HasPrefix(path, "/auth/password/") {
		return false
	}
	credentialCacheHeaders(c)
	method := c.Request.Method
	switch {
	case method == http.MethodGet && path == "/auth/password/capabilities":
		c.JSON(http.StatusOK, svc.Capabilities(c.Request.Context()))
	case method == http.MethodPost && path == "/auth/password/login":
		handlePasswordLogin(c, svc)
	case method == http.MethodPost && path == "/auth/password/register":
		handlePasswordRegister(c, svc)
	case method == http.MethodPost && path == "/auth/password/verify-email":
		handlePasswordVerifyEmail(c, svc)
	case method == http.MethodPost && path == "/auth/password/verify-email/resend":
		handlePasswordEmailRequest(c, svc.ResendVerification)
	case method == http.MethodPost && path == "/auth/password/forgot":
		handlePasswordEmailRequest(c, svc.ForgotPassword)
	case method == http.MethodPost && path == "/auth/password/reset":
		handlePasswordReset(c, svc)
	default:
		return false
	}
	return true
}

type passwordLoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type passwordRegisterRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	Name     string `json:"name"`
}

type passwordLinkRequest struct {
	Token    string `json:"token"`
	Password string `json:"password"`
}

type passwordEmailRequest struct {
	Email string `json:"email"`
}

func bindPasswordRequest(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, passwordRequestMaxBytes)
	if err := c.ShouldBindJSON(dst); err != nil {
		writePasswordError(c, http.StatusBadRequest, "invalid_request", "The request body is not valid.")
		return false
	}
	return true
}

func rateLimited(c *gin.Context) {
	c.Header("Retry-After", "60")
	writePasswordError(c, http.StatusTooManyRequests, "rate_limited", "Too many attempts. Wait a minute and try again.")
}

func emailKey(raw string) string {
	email, err := passwordauth.NormalizeEmail(raw)
	if err != nil {
		return ""
	}
	return email
}

func handlePasswordLogin(c *gin.Context, svc *application.PasswordAuthService) {
	var req passwordLoginRequest
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordLoginIPLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	if key := emailKey(req.Email); key != "" && !passwordLoginEmailLimiter.allow(key) {
		rateLimited(c)
		return
	}
	tokens, err := svc.Login(c.Request.Context(), req.Email, req.Password, c.ClientIP())
	if err != nil {
		writePasswordServiceError(c, err)
		return
	}
	writeTokenSet(c, http.StatusOK, tokens, "")
}

func handlePasswordRegister(c *gin.Context, svc *application.PasswordAuthService) {
	var req passwordRegisterRequest
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordSignupIPLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	if key := emailKey(req.Email); key != "" && !passwordMailEmailLimiter.allow(key) {
		rateLimited(c)
		return
	}
	if err := svc.Register(c.Request.Context(), req.Email, req.Password, req.Name); err != nil {
		writePasswordServiceError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "verification_sent"})
}

func handlePasswordVerifyEmail(c *gin.Context, svc *application.PasswordAuthService) {
	var req passwordLinkRequest
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordLinkIPLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	tokens, err := svc.VerifyEmail(c.Request.Context(), req.Token, req.Password, c.ClientIP())
	if err != nil {
		writePasswordServiceError(c, err)
		return
	}
	writeTokenSet(c, http.StatusOK, tokens, "email_verified")
}

// handlePasswordEmailRequest serves the two "email me a link" routes. Both
// answer 202 whether or not the address has an account.
func handlePasswordEmailRequest(c *gin.Context, send func(ctx context.Context, email string) error) {
	var req passwordEmailRequest
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordMailIPLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	if key := emailKey(req.Email); key != "" && !passwordMailEmailLimiter.allow(key) {
		rateLimited(c)
		return
	}
	if err := send(c.Request.Context(), req.Email); err != nil {
		writePasswordServiceError(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "accepted"})
}

func handlePasswordReset(c *gin.Context, svc *application.PasswordAuthService) {
	var req passwordLinkRequest
	if !bindPasswordRequest(c, &req) {
		return
	}
	if !passwordLinkIPLimiter.allow(c.ClientIP()) {
		rateLimited(c)
		return
	}
	result, err := svc.ResetPassword(c.Request.Context(), req.Token, req.Password, c.ClientIP())
	if err != nil {
		writePasswordServiceError(c, err)
		return
	}
	// sessions_ended is the truth about the other sessions: false means the
	// password changed but at least one kind could not be ended, and the page
	// must say so rather than claim they were.
	if result.Tokens == nil {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"status": "password_updated", "sessions_ended": result.SessionsEnded})
		return
	}
	writeTokenSet(c, http.StatusOK, *result.Tokens, "password_updated", gin.H{"sessions_ended": result.SessionsEnded})
}

// writeTokenSet answers with the same shape as the OIDC token response the
// redirect flow produces, so both clients store and refresh it unchanged.
func writeTokenSet(c *gin.Context, status int, t passwordauth.TokenSet, outcome string, extra ...gin.H) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	body := gin.H{
		"access_token":       t.AccessToken,
		"refresh_token":      t.RefreshToken,
		"token_type":         t.TokenType,
		"expires_in":         t.ExpiresIn,
		"refresh_expires_in": t.RefreshExpiresIn,
		"scope":              t.Scope,
	}
	if outcome != "" {
		body["status"] = outcome
	}
	for _, e := range extra {
		for k, v := range e {
			body[k] = v
		}
	}
	c.JSON(status, body)
}

func writePasswordError(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.JSON(status, gin.H{"error": message, "code": code})
}

// writePasswordServiceError maps the flow's typed refusals to HTTP. A wrong
// password and an outage are deliberately different answers: the first is
// the caller's to fix, the second is ours.
func writePasswordServiceError(c *gin.Context, err error) {
	if msg, ok := passwordauth.IsWeakPassword(err); ok {
		writePasswordError(c, http.StatusBadRequest, "weak_password", msg)
		return
	}
	switch {
	case errors.Is(err, passwordauth.ErrDisabled):
		writePasswordError(c, http.StatusNotFound, "password_login_disabled", "Email and password sign-in is not enabled here.")
	case errors.Is(err, passwordauth.ErrSignupDisabled):
		writePasswordError(c, http.StatusForbidden, "signup_disabled", "New accounts are by invitation. Request an invite instead.")
	case errors.Is(err, passwordauth.ErrMailUnavailable):
		writePasswordError(c, http.StatusServiceUnavailable, "email_unavailable", "Account emails are not configured on this deployment.")
	case errors.Is(err, passwordauth.ErrInvalidCredentials):
		writePasswordError(c, http.StatusUnauthorized, "invalid_credentials", "Incorrect email or password.")
	case errors.Is(err, passwordauth.ErrEmailNotVerified):
		writePasswordError(c, http.StatusForbidden, "email_not_verified", "Confirm your email address first. Check your inbox for the link.")
	case errors.Is(err, passwordauth.ErrAccountSetupRequired):
		writePasswordError(c, http.StatusConflict, "account_setup_required", "Your account needs one more step. Continue in secure sign-in.")
	case errors.Is(err, passwordauth.ErrSecondFactorRequired):
		writePasswordError(c, http.StatusForbidden, "second_factor_required", "This account uses an authenticator, which a code by email cannot replace. Continue in secure sign-in.")
	case errors.Is(err, passwordauth.ErrInvalidLink):
		writePasswordError(c, http.StatusBadRequest, "invalid_link", "This link is invalid, already used or expired. Ask for a new one.")
	case errors.Is(err, passwordauth.ErrInvalidEmail):
		writePasswordError(c, http.StatusBadRequest, "invalid_email", passwordauth.ErrInvalidEmail.Error()+".")
	case errors.Is(err, passwordauth.ErrInvalidName):
		writePasswordError(c, http.StatusBadRequest, "invalid_name", "Name is too long or contains unsupported characters.")
	case errors.Is(err, passwordauth.ErrProviderUnavailable):
		writePasswordError(c, http.StatusServiceUnavailable, "identity_provider_unavailable", "Sign-in is temporarily unavailable. Try again shortly.")
	default:
		log.Error().Err(err).Str("path", c.Request.URL.Path).Msg("password auth request failed")
		writePasswordError(c, http.StatusInternalServerError, "internal_error", "Something went wrong. Try again.")
	}
}
