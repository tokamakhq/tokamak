package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
	pkgdelegation "tokamak/contract/authz/delegation"
)

// The OpenAI Realtime surface (core's handlers/realtime) brings two things no
// other route has: a WebSocket that lives for minutes, and a browser
// credential.
//
// A browser cannot set an Authorization header on a WebSocket, so OpenAI's
// browser clients authenticate with the subprotocols `realtime` and
// `openai-insecure-api-key.<token>`; a WebRTC browser posts its SDP with
// `Authorization: Bearer <token>`. Tokamak accepts ONLY its own ephemeral
// token in those places: `tkrt_` followed by the delegation JWT this gateway
// minted for the caller's POST /v1/realtime/client_secrets, which core
// returned as the client secret. The gateway verifies its own signature and
// expiry, forwards the JWT as core's inbound credential, and marks the request
// so core requires the token's single-use, model-bound record. A long-lived
// API key in a browser-visible subprotocol is refused, though OpenAI itself
// would accept one there.

const (
	realtimeTokenPrefix = "tkrt_"
	// realtimeEphemeralHeader is core's handlers/realtime.EphemeralHeader:
	// set only here, stripped from every inbound request.
	realtimeEphemeralHeader = "X-Tokamak-Realtime-Ephemeral"
	subprotocolKeyPrefix    = "openai-insecure-api-key."
)

// isRealtimeTokenPath reports the routes a tkrt_ token may open.
func isRealtimeTokenPath(method, path string) bool {
	return (method == http.MethodGet && path == "/v1/realtime") ||
		(method == http.MethodPost && path == "/v1/realtime/calls")
}

// liftRealtimeToken finds a tkrt_ token in the subprotocols or the bearer, and
// removes it from where it was. present=false means the request carries none;
// refused names a browser credential the gateway will not accept.
func liftRealtimeToken(r *http.Request) (token string, present bool, refused string) {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer "+realtimeTokenPrefix) {
		r.Header.Del("Authorization")
		return strings.TrimPrefix(strings.TrimPrefix(auth, "Bearer "), realtimeTokenPrefix), true, ""
	}
	values := r.Header.Values("Sec-WebSocket-Protocol")
	if len(values) == 0 {
		return "", false, ""
	}
	var kept []string
	for _, v := range values {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, subprotocolKeyPrefix) {
				secret := strings.TrimPrefix(p, subprotocolKeyPrefix)
				if !strings.HasPrefix(secret, realtimeTokenPrefix) {
					return "", false, "only a Tokamak ephemeral token (tkrt_, from POST /v1/realtime/client_secrets) may be sent as a WebSocket subprotocol"
				}
				token, present = strings.TrimPrefix(secret, realtimeTokenPrefix), true
				continue
			}
			kept = append(kept, p)
		}
	}
	if present {
		r.Header.Del("Sec-WebSocket-Protocol")
		if len(kept) > 0 {
			r.Header.Set("Sec-WebSocket-Protocol", strings.Join(kept, ", "))
		}
	}
	return token, present, ""
}

// serveRealtimeToken forwards a request authenticated by a tkrt_ token. It
// answers false when the request carries no such token, leaving it to the
// ordinary credential path.
func (p *coreProxy) serveRealtimeToken(c *gin.Context, class routeClass) bool {
	r := c.Request
	if !strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer "+realtimeTokenPrefix) && !hasSubprotocolKey(r) {
		return false
	}
	token, present, refused := liftRealtimeToken(r)
	if refused != "" {
		markCredentialRejected(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": refused})
		return true
	}
	if !present {
		return false
	}
	if !isRealtimeTokenPath(r.Method, r.URL.Path) {
		markCredentialRejected(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "an ephemeral realtime token only opens a realtime session or call"})
		return true
	}
	if p.keys == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "ephemeral tokens are unavailable"})
		return true
	}
	claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{
		AcceptedAudience: contract.AudienceCore,
		AllowedPurposes:  []string{contract.PurposeCoreAccess},
		PublicKeys:       p.keys,
		// Revocation is core's to check: it verifies this same token again as
		// its inbound credential, against the revocation list, before anything
		// runs.
		Revocation: revocationCheckedByCore{},
	})
	if err != nil {
		markCredentialRejected(c)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "ephemeral token is invalid or expired"})
		return true
	}
	markCredentialAccepted(c)
	// The token's principal goes through the same principal rate limit, 404
	// budget and key-class gate as any other credential. Route authorization
	// needs no second check: the realtime routes are auth-only, and the token
	// was minted for a caller the gateway authorized minutes ago (its
	// signature, audience and expiry are verified above).
	identity := identityFromClaims(claims)
	if !principalRateLimit(c, p.settings, p.limiter, identity, true) {
		return true
	}
	notFound, admitted := checkNotFoundBudget(c, p.cfg, p.limiter, identity, true, class)
	if !admitted {
		return true
	}
	if !enforceKeyClass(c, identity, true) {
		return true
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set(realtimeEphemeralHeader, "1")
	r.Header.Del("X-API-Key")
	r.Header.Del("Cookie")
	stripCallerScopeHeaders(r.Header)
	c.Request = withRouteClass(r, class)
	keepUpgradeOpen(c)
	p.proxy.ServeHTTP(c.Writer, c.Request)
	notFound.settle(c.Writer.Status())
	return true
}

// identityFromClaims is the principal a verified delegation token names, in
// the shape the rate limiter, 404 budget and key-class gate read.
func identityFromClaims(cl *pkgdelegation.Claims) identityResponse {
	id := identityResponse{
		ID:               cl.Subject,
		Subject:          cl.Subject,
		Email:            cl.TokamakPrincipalEmail,
		APIKeyID:         cl.TokamakPrincipalAPIKeyID,
		KeyClass:         cl.TokamakPrincipalCredentialClass,
		OrganizationID:   cl.TokamakPrincipalOrganizationID,
		BillingSubjectID: cl.TokamakBillingSubjectID,
		AuthMethod:       "session",
	}
	switch cl.TokamakPrincipalType {
	case pkgdelegation.PrincipalAPIKey:
		id.AuthMethod = "api_key"
	case pkgdelegation.PrincipalService:
		id.AuthMethod = "service"
	case pkgdelegation.PrincipalUser:
		// keeps the "session" default
	}
	return id
}

func hasSubprotocolKey(r *http.Request) bool {
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		if strings.Contains(v, subprotocolKeyPrefix) {
			return true
		}
	}
	return false
}

// isWebSocketUpgrade reports a WebSocket opening handshake.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") &&
		strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade")
}

// keepUpgradeOpen lifts the server's read and write deadlines for a WebSocket
// upgrade. net/http's ReadTimeout (10 minutes here, config.go) survives the
// hijack ReverseProxy makes for a 101, and would cut every realtime session at
// ten minutes; core bounds the session itself.
func keepUpgradeOpen(c *gin.Context) {
	if !isWebSocketUpgrade(c.Request) {
		return
	}
	rc := http.NewResponseController(c.Writer)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
}

// revocationCheckedByCore defers the jti revocation check to core, which owns
// the revocation list and verifies the token again on arrival.
type revocationCheckedByCore struct{}

func (revocationCheckedByCore) IsRevoked(string) (bool, error) { return false, nil }
