package v1

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// The browser-side PKCE token exchange, proxied server-side.
//
// Why this endpoint exists: a deployment can serve the SPA from a public
// origin (app.example.com) while Keycloak resolves to a private network
// address (auth.example.com → 10.x). Chrome's Local Network
// Access rules refuse a public-origin `fetch()` aimed at a local-address
// subresource unless the user has granted a per-origin, per-profile
// permission, and kill it with `net::ERR_FAILED`:
//
//	Access to fetch at '…/protocol/openid-connect/token' from origin
//	'https://app.example.com' has been blocked by CORS policy: Permission
//	was denied for this request to access the `local` address space.
//
// The redirect to Keycloak's login page is a top-level navigation, which
// those rules do not restrict — so a real authorization code is issued and
// then expires unredeemed, and the failure surfaces as an unhelpful
// `invalid_grant / "Code not valid"` on any replay. Routing the exchange
// through Core keeps the browser talking only to the app's own public
// origin, which fixes it for every user, profile and browser at once and
// removes the private-network dependency from the login path.
//
// This is deliberately NOT a general-purpose proxy. Only the two grant
// types the browser flow needs are accepted, and `client_id` /
// `redirect_uri` are filled in from server config — never from the caller —
// so it cannot be driven at another client or redirect target.

const (
	// oidcTokenMaxRequestBytes bounds the JSON we parse. The real payload is
	// a code plus a 128-char verifier; 8 KiB is generous.
	oidcTokenMaxRequestBytes = 8 << 10
	// oidcTokenMaxResponseBytes bounds what we copy back from Keycloak. A
	// token response with a fat access token is a few KiB.
	oidcTokenMaxResponseBytes = 256 << 10
	// oidcTokenUpstreamTimeout must stay well inside Keycloak's 60s
	// authorization-code lifetime — a hung upstream that outlives the code
	// turns a retryable error into a dead login.
	oidcTokenUpstreamTimeout = 10 * time.Second
)

// oidcTokenClient is bounded on purpose: the zero-value http.Client has no
// timeout, so one wedged upstream would pin a Core worker indefinitely.
var oidcTokenClient = &http.Client{Timeout: oidcTokenUpstreamTimeout}

type oidcTokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code,omitempty"`
	CodeVerifier string `json:"code_verifier,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// RedirectURI is optional and must match the one the authorize request
	// used, because Keycloak byte-compares the two. It exists because one
	// deployment serves several frontends from different origins, each with
	// its own callback. It is checked against a server-side allowlist, never
	// trusted — see resolveOIDCRedirectURI.
	RedirectURI string `json:"redirect_uri,omitempty"`
}

// resolveOIDCRedirectURI decides which redirect_uri to send upstream.
//
// An absent value means "the deployment default", which keeps every existing
// caller working. A supplied value is honoured ONLY on an exact match against
// the configured allowlist: prefix or suffix matching here would be a code
// interception bug, since an attacker who could name the redirect target could
// have a victim's authorization code redeemed against a host they control.
func resolveOIDCRedirectURI(requested, deflt string, extra []string) (string, bool) {
	if strings.TrimSpace(requested) == "" {
		return deflt, true
	}
	if requested == deflt {
		return requested, true
	}
	for _, allowed := range extra {
		if requested == strings.TrimSpace(allowed) {
			return requested, true
		}
	}
	return "", false
}

// PostOIDCToken godoc
// @Summary Exchange an OAuth authorization code or refresh token
// @Description Server-side proxy for the Keycloak PKCE token endpoint. Accepts grant_type=authorization_code (code + code_verifier) or grant_type=refresh_token (refresh_token); client_id and redirect_uri are supplied from server configuration. Keycloak's status and body are returned verbatim.
// @Tags Server API
// @Accept json
// @Produce json
// @Param request body object true "grant_type plus code+code_verifier, or refresh_token"
// @Success 200 {object} map[string]any "Keycloak token response"
// @Failure 400 {object} map[string]string "Malformed request or rejected grant"
// @Failure 503 {object} map[string]string "OAuth is not configured on this deployment"
// @Router /v1/auth/oidc/token [post]
func (v1Route *V1Route) PostOIDCToken(c *gin.Context) {
	// Apply before validation and every upstream/disabled-service failure too.
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	if v1Route.cfg == nil || v1Route.cfg.KeycloakBaseURL == "" || v1Route.cfg.KeycloakRealm == "" || v1Route.cfg.KeycloakClientID == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "oauth is not configured on this deployment"})
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, oidcTokenMaxRequestBytes)
	var req oidcTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid token request payload"})
		return
	}

	form := url.Values{}
	form.Set("client_id", v1Route.cfg.KeycloakClientID)
	switch req.GrantType {
	case "authorization_code":
		// Both are opaque to us; Keycloak is the authority on their validity.
		// We only refuse the empty cases so a malformed client gets a clear
		// 400 instead of a confusing upstream invalid_grant.
		if strings.TrimSpace(req.Code) == "" || strings.TrimSpace(req.CodeVerifier) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "code and code_verifier are required for authorization_code"})
			return
		}
		form.Set("grant_type", "authorization_code")
		form.Set("code", req.Code)
		form.Set("code_verifier", req.CodeVerifier)
		// Must byte-match the redirect_uri the authorize request used. The
		// caller may name it (several frontends, several callbacks) but only
		// from the configured allowlist — never freely.
		redirectURI, ok := resolveOIDCRedirectURI(
			req.RedirectURI,
			v1Route.cfg.OAuthRedirectURI,
			v1Route.cfg.OAuthRedirectURIsExtra,
		)
		if !ok {
			// Deliberately does not echo the rejected value back.
			c.JSON(http.StatusBadRequest, gin.H{"error": "redirect_uri is not allowed"})
			return
		}
		form.Set("redirect_uri", redirectURI)
	case "refresh_token":
		if strings.TrimSpace(req.RefreshToken) == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "refresh_token is required for refresh_token grant"})
			return
		}
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", req.RefreshToken)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported grant_type"})
		return
	}

	endpoint := strings.TrimSuffix(v1Route.cfg.KeycloakBaseURL, "/") +
		"/realms/" + url.PathEscape(v1Route.cfg.KeycloakRealm) +
		"/protocol/openid-connect/token"

	upstream, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to build token request"})
		return
	}
	upstream.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	upstream.Header.Set("Accept", "application/json")
	// Forward the caller's IP so Keycloak's event log attributes attempts to
	// the end user rather than to Core.
	//
	// This is BEST-EFFORT ATTRIBUTION, not an anti-brute-force control, and it
	// must not be mistaken for one. Gin's TrustedProxies defaults to
	// 0.0.0.0/0 and is not narrowed anywhere in core or the gateway, so
	// ClientIP() returns the left-most caller-supplied X-Forwarded-For entry —
	// an attacker can put whatever they like there. The same limitation is
	// already acknowledged for the CLI login limiter in
	// services/auth/internal/http/cli_login_handlers.go.
	//
	// Two consequences worth being explicit about, since this route is
	// unauthenticated:
	//   - Keycloak's per-IP lockout can be evaded through this path by
	//     rotating the header. Before this proxy existed the browser reached
	//     Keycloak directly and could not forge the address Keycloak saw, so
	//     this is a real (if narrow) reduction, accepted here because the
	//     alternative — forwarding nothing — attributes every attempt in the
	//     deployment to Core and would make that lockout fire on everyone.
	//   - The RateLimitMiddleware on this route keys off the same value, so it
	//     bounds honest traffic and per-client bursts, not a determined
	//     attacker.
	// Closing both properly means narrowing TrustedProxies to the real ingress
	// chain, which is a repo-wide change affecting every route's limiting and
	// logging, so it belongs in its own PR rather than riding along here.
	if ip := clientIPForUpstream(c); ip != "" {
		upstream.Header.Set("X-Forwarded-For", ip)
	}

	resp, err := oidcTokenClient.Do(upstream)
	if err != nil {
		// A timeout here is the interesting case: the code may since have
		// expired, so the client must restart the flow rather than retry.
		status := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			status = http.StatusGatewayTimeout
		}
		c.JSON(status, gin.H{"error": "identity provider unreachable"})
		return
	}
	defer func() { _ = resp.Body.Close() }()

	// Read one byte past the cap so the truncated case is detectable. Silently
	// forwarding a truncated body would hand the browser invalid JSON under a
	// 200, which surfaces as a mystifying client-side parse error; a token
	// response can legitimately grow with custom claims or group memberships,
	// so this is reachable rather than theoretical.
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcTokenMaxResponseBytes+1))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to read identity provider response"})
		return
	}
	if len(body) > oidcTokenMaxResponseBytes {
		c.JSON(http.StatusBadGateway, gin.H{"error": "identity provider response too large"})
		return
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	// Keycloak's status and body pass through untouched so the SPA keeps
	// seeing the real OAuth error codes (invalid_grant, and so on).
	c.Data(resp.StatusCode, contentType, body)
}

// clientIPForUpstream returns the caller IP in a form safe to put in an
// X-Forwarded-For header, or "" when it cannot be determined.
func clientIPForUpstream(c *gin.Context) string {
	ip := strings.TrimSpace(c.ClientIP())
	if ip == "" {
		return ""
	}
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
