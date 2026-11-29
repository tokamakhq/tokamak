package httpapi

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"tokamak/auth/internal/application"
	"tokamak/contract/configenv"
)

func handleEnvironmentReport(c *gin.Context, tokens *application.ServiceTokenService, policy *application.SignInPolicy) bool {
	if _, ok := trimAuthPrefix(c.Request.URL.Path, "/internal/environment-report"); !ok {
		return false
	}
	if _, ok := requireServiceToken(c, tokens, signInSettingsAudience); !ok {
		return true
	}
	if c.Request.Method != http.MethodGet {
		c.Header("Allow", "GET")
		c.JSON(http.StatusMethodNotAllowed, gin.H{"error": "method not allowed"})
		return true
	}
	report := configenv.CurrentReport()
	if report == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "environment report unavailable"})
		return true
	}
	if policy != nil {
		state := policy.State(c.Request.Context())
		overrides := map[string]string{}
		for name, value := range map[string]bool{
			"password": state.Effective.Password, "email_code": state.Effective.EmailCode, "self_signup": state.Effective.SelfSignup,
		} {
			if _, exists := state.Overrides[name]; exists {
				key := map[string]string{"password": "TOKAMAK_AUTH_PASSWORD_LOGIN_ENABLED", "email_code": "TOKAMAK_AUTH_EMAIL_CODE_LOGIN_ENABLED", "self_signup": "TOKAMAK_AUTH_SELF_SIGNUP_ENABLED"}[name] //nolint:gosec // G101: env var names, not credentials
				overrides[key] = strconv.FormatBool(value)
			}
		}
		report.WithOverrides(overrides)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, report)
	return true
}
