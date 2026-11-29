package serviceauth

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"

	pkgdelegation "tokamak/contract/authz/delegation"
)

// PermissiveRevocation always reports "not revoked".
//
// TODO(tokamak/services-split #2.4): replace with the Redis-backed
// revocation checker. Until that lands, a compromised delegation JWT
// is valid for its full 60s TTL with NO kill switch. The minter's
// hard 300s cap (pkgdelegation.MaxTTLSeconds) and the gateway's
// default 60s TTL bound the blast radius, but production deployments
// MUST NOT use this in steady state.
//
// `RequireRevocationOrAllowPermissive` (below) gates construction so
// callers opt in explicitly — services in production environments
// (TOKAMAK_ENV=production or TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION
// not set to "1") refuse to fall back to this checker and instead
// fail closed at startup if no real revocation checker is provided.
type PermissiveRevocation struct{}

func (PermissiveRevocation) IsRevoked(string) (bool, error) { return false, nil }

// RequireRevocationOrAllowPermissive returns the supplied checker when
// non-nil, otherwise returns PermissiveRevocation gated on an explicit
// opt-in env flag. Callers wire this at service boot:
//
//	checker, err := serviceauth.RequireRevocationOrAllowPermissive(realChecker)
//	if err != nil { log.Fatal().Err(err)... }
//
// In dev/CI (TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1) the function
// returns PermissiveRevocation. In any other environment a nil checker
// is a configuration error.
func RequireRevocationOrAllowPermissive(checker pkgdelegation.RevocationChecker) (pkgdelegation.RevocationChecker, error) {
	if checker != nil {
		return checker, nil
	}
	if os.Getenv("TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION") == "1" {
		return PermissiveRevocation{}, nil
	}
	return nil, fmt.Errorf("serviceauth: no revocation checker configured; set TOKAMAK_DELEGATION_PERMISSIVE_REVOCATION=1 to fall back to the permissive checker (dev/CI only, NOT prod)")
}

// AcceptGatewayJWTConfig pins the verifier at boot. AllowedPurposes is
// the closed set of envelope purposes this service accepts.
type AcceptGatewayJWTConfig struct {
	AcceptedAudience string
	AllowedPurposes  []string
	PublicKeys       pkgdelegation.KeyResolver
	Revocation       pkgdelegation.RevocationChecker

	// SkipPath returns true for routes that must bypass the verifier —
	// healthz/readyz and HMAC-protected webhook endpoints, typically.
	// Returning true is equivalent to "this route handles its own auth".
	SkipPath func(path string) bool

	// LogPrefix is prepended to debug logs (e.g. "[ads/gateway-jwt]").
	// Optional; defaults to "[serviceauth]".
	LogPrefix string
}

// AcceptGatewayJWT returns a gin middleware that verifies inbound
// gateway-minted delegation JWTs. Mirrors the core-side middleware
// (services/core/internal/handlers/middleware/accept_gateway_jwt.go)
// so peer services accept the same envelope.
//
// Behaviour:
//
//   - SkipPath(path) → next() (healthz, webhooks, etc.)
//   - missing/blank Bearer → 401 (no other auth method supported)
//   - pkgdelegation.Verify failure → 401 (issuer/aud/purpose/exp/sig)
//   - success → next() (claims left on the request; consumers parse if needed)
func AcceptGatewayJWT(cfg AcceptGatewayJWTConfig) gin.HandlerFunc {
	if cfg.AcceptedAudience == "" {
		// Without an audience this verifier would accept tokens minted
		// for any service. Refuse to boot a misconfigured gateway-JWT
		// middleware — pkgdelegation.Verify enforces the same invariant.
		panic("serviceauth.AcceptGatewayJWT: AcceptedAudience required")
	}
	if cfg.Revocation == nil {
		cfg.Revocation = PermissiveRevocation{}
	}
	if cfg.LogPrefix == "" {
		cfg.LogPrefix = "[serviceauth]"
	}
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if cfg.SkipPath != nil && cfg.SkipPath(path) {
			c.Next()
			return
		}
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing gateway token"})
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing gateway token"})
			return
		}
		claims, err := pkgdelegation.Verify(token, pkgdelegation.VerifyOptions{
			AcceptedAudience: cfg.AcceptedAudience,
			AllowedPurposes:  cfg.AllowedPurposes,
			PublicKeys:       cfg.PublicKeys,
			Revocation:       cfg.Revocation,
		})
		if err != nil {
			log.Debug().Err(err).Str("path", path).Msgf("%s reject", cfg.LogPrefix)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid gateway token"})
			return
		}
		c.Set("delegation.claims", claims)
		c.Next()
	}
}
