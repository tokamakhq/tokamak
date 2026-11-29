package middlewares

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	"tokamak/contract"
	"tokamak/contract/insightsaccess"
	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/invite"
)

// RequireInternalEmail ensures the authenticated principal has an email from one of the allowed internal domains.
// The allowed domains are configured via the INTERNAL_EMAIL environment variable (comma-separated).
// Default: none (empty), so no address is internal unless configured.
func RequireInternalEmail() gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := PrincipalFromContext(c)
		if !ok || principal.ID == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Authentication required",
			})
			c.Abort()
			return
		}

		// Get email - fallback to username if email is empty and username looks like an email
		email := principal.Email
		if email == "" && strings.Contains(principal.Username, "@") {
			email = principal.Username
		}

		if isInternalEmail(email) {
			c.Next()
			return
		}

		// Log with masked email to avoid PII exposure
		log.Warn().
			Str("user_id", principal.ID).
			Str("email_domain", extractEmailDomain(email)).
			Str("path", c.Request.URL.Path).
			Msg("non-internal user attempted to access internal-only endpoint")

		c.JSON(http.StatusForbidden, gin.H{
			"error":   "Forbidden",
			"message": "Access restricted to internal users only",
		})
		c.Abort()
	}
}

// isInternalEmail checks if the email belongs to one of the allowed internal domains.
func isInternalEmail(email string) bool {
	if email == "" {
		return false
	}

	email = strings.ToLower(strings.TrimSpace(email))

	// Explicit override for preview user — internal access for sandbox testing.
	// Controlled by env-var gate so preview@tokamak.local never gets unconditional
	// internal access in production.
	if email == "preview@tokamak.local" {
		if os.Getenv("ENABLE_PREVIEW_BYPASS") == "true" {
			return true
		}
	}

	allowedDomains := getInternalEmailDomains()

	for _, domain := range allowedDomains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if domain == "" {
			continue
		}
		// Check if email ends with @domain
		suffix := "@" + domain
		if strings.HasSuffix(email, suffix) {
			return true
		}
	}

	return false
}

// getInternalEmailDomains returns the list of allowed internal email domains from config.
// Falls back to invite.InternalEmailDomains (empty by default) when no
// env override is configured.
func getInternalEmailDomains() []string {
	cfg := config.GetGlobal()
	if cfg == nil || cfg.InternalEmailDomains == "" {
		return invite.InternalEmailDomains
	}

	domains := strings.Split(cfg.InternalEmailDomains, ",")
	var result []string
	for _, d := range domains {
		d = strings.TrimSpace(d)
		if d != "" {
			result = append(result, d)
		}
	}

	if len(result) == 0 {
		return invite.InternalEmailDomains
	}

	return result
}

// IsInternalEmailUser checks if a user's email is from an internal domain.
// This can be used by handlers or services to check access.
func IsInternalEmailUser(email string) bool {
	return isInternalEmail(email)
}

// InviteChecker checks whether an email has an approved invite.
type InviteChecker interface {
	HasApprovedInvite(ctx context.Context, email string) bool
}

// RequireInternalOrInvited ensures the authenticated principal has an email from
// an internal domain OR has an approved invite. Returns 403 otherwise.
func RequireInternalOrInvited(checker InviteChecker) gin.HandlerFunc {
	return func(c *gin.Context) {
		if skipsInternalOrInvitedGate(c.Request.Method, c.Request.URL.Path) {
			c.Next()
			return
		}

		principal, ok := PrincipalFromContext(c)
		if !ok || principal.ID == "" {
			c.JSON(http.StatusUnauthorized, gin.H{
				"error":   "Unauthorized",
				"message": "Authentication required",
			})
			c.Abort()
			return
		}

		email := principal.Email
		if email == "" && strings.Contains(principal.Username, "@") {
			email = principal.Username
		}

		if ar, ok := contract.AuthorizedRequestFromContext(c); ok &&
			ar.Principal.Type == contract.PrincipalUser &&
			ar.Principal.EmailVerified && ar.Principal.OnboardingEligible {
			c.Next()
			return
		}

		// Allow internal email users
		if isInternalEmail(email) {
			c.Next()
			return
		}

		// Allow invited users
		if checker != nil && email != "" && checker.HasApprovedInvite(c.Request.Context(), email) {
			c.Next()
			return
		}

		// Allow an organization's agents. An agent is not a
		// person and has no email or invitation; its access comes from the
		// organization that owns it, where only a member holding
		// org.agents.manage (who passed this gate) could create it. Admitted
		// only on the gateway-signed service account claim of an api_key
		// principal. RequireInternalEmail stays closed to agents.
		if isAgentKeyPrincipal(c) {
			c.Next()
			return
		}

		// Allow an MCP service token on the MCP resource only. Like an agent
		// key it has no email: it acts as its organization's MCP principal,
		// and only an administrator who passed this gate could
		// issue it. The gateway has already checked the grant's shape, scopes
		// and organization.
		if isMCPServicePrincipal(c) {
			c.Next()
			return
		}

		log.Warn().
			Str("user_id", principal.ID).
			Str("email_domain", extractEmailDomain(email)).
			Str("path", c.Request.URL.Path).
			Msg("non-internal/non-invited user attempted to access restricted endpoint")

		c.JSON(http.StatusForbidden, gin.H{
			"error":   "Forbidden",
			"message": "Access restricted to internal and invited users only",
		})
		c.Abort()
	}
}

func skipsInternalOrInvitedGate(method, path string) bool {
	return strings.EqualFold(method, http.MethodPost) && path == "/v1/me/bootstrap"
}

// UserEmailLookup is a function that looks up a user's email by issuer and subject.
// Returns the email or empty string if not found.
type UserEmailLookup func(ctx context.Context, issuer, subject string) string

// EnrichPrincipalEmail is a middleware that fills in a missing principal.Email
// by looking up the user from the database. This handles the case where the
// Keycloak access token does not include the email claim.
func EnrichPrincipalEmail(lookup UserEmailLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		principal, ok := PrincipalFromContext(c)
		if !ok {
			c.Next()
			return
		}

		// Only look up if email is missing
		email := principal.Email
		if email == "" && strings.Contains(principal.Username, "@") {
			email = principal.Username
		}
		if email != "" {
			c.Next()
			return
		}

		// DB fallback
		if principal.Issuer != "" && principal.Subject != "" {
			if dbEmail := lookup(c.Request.Context(), principal.Issuer, principal.Subject); dbEmail != "" {
				principal.Email = dbEmail
				setPrincipal(c, principal)
			}
		}

		c.Next()
	}
}

// extractEmailDomain extracts the domain portion from an email address.
// Returns empty string if email format is invalid.
func extractEmailDomain(email string) string {
	if email == "" {
		return ""
	}
	parts := strings.Split(email, "@")
	if len(parts) != 2 {
		return ""
	}
	return parts[1]
}

// isAgentKeyPrincipal reports whether the request authenticated with an
// organization's agent key: an api_key principal whose verified delegation
// carries tokamak.principal.service_account_id.
func isAgentKeyPrincipal(c *gin.Context) bool {
	ar, ok := contract.AuthorizedRequestFromContext(c)
	return ok && ar.Principal.Type == contract.PrincipalAPIKey && ar.Principal.ServiceAccountID != ""
}

// isMCPServicePrincipal reports whether the request authenticated on the MCP
// resource with a service token: a gateway-signed user principal
// carrying a service grant for its own organization.
func isMCPServicePrincipal(c *gin.Context) bool {
	if c.Request.URL.Path != insightsaccess.Endpoint {
		return false
	}
	ar, ok := contract.AuthorizedRequestFromContext(c)
	if !ok || ar.Principal.Type != contract.PrincipalUser || ar.Principal.ServiceAccountID != "" {
		return false
	}
	grant := ar.Principal.MCPGrant
	return grant.Service() && grant.OrganizationID > 0 && grant.OrganizationID == ar.Principal.OrgID
}
