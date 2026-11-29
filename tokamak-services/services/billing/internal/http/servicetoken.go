package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
)

// minServiceTokenLength is the shortest secret this service will boot with.
// 32 characters of a random token is ~192 bits at base64; anything shorter is
// guessable at the rate a cluster-private HTTP endpoint can be probed.
const minServiceTokenLength = 32

// ServiceTokenAuth authenticates the /internal/v1/* surface.
//
// # Why this is a SECOND, SEPARATE credential
//
// The mono donor shared one token between two callers, and the lesson (plan
// §4.1, R12) is that a shared service token has no revocation story: rotating it
// for one caller breaks the other, so in practice nobody rotates it, and a leak
// on either side grants both surfaces. So the credential set here is:
//
//	TOKAMAK_BILLING_INTERNAL_TOKENS   — this PR's internal money API (B2)
//	TOKAMAK_BILLING_CORE_TOKENS       — core's admission path (C0/C1), a
//	                                    DIFFERENT variable holding a DIFFERENT
//	                                    secret, added by that PR
//
// They are separate variables rather than one list with two values on purpose:
// two variables can be rotated and revoked independently, and an operator can
// see from the environment alone which caller a leaked secret belongs to.
//
// Each variable is comma-separated so a rotation can hold the old and the new
// secret at once, which is the other half of making rotation actually happen.
//
// # Constant-time comparison
//
// Every candidate is compared as a fixed-length SHA-256 digest with
// subtle.ConstantTimeCompare. Hashing first is what makes the comparison
// genuinely constant-time: comparing the raw strings leaks the token's LENGTH
// through the early-exit in the length check, and a length oracle plus a
// byte-at-a-time timing signal is a practical attack on a long-lived secret.
// Every configured token is checked even after a match, so the number of
// comparisons does not depend on which token matched.
func ServiceTokenAuth(tokens [][32]byte, realm string) gin.HandlerFunc {
	return func(c *gin.Context) {
		presented, ok := bearerToken(c.Request.Header.Get("Authorization"))
		if !ok {
			unauthorized(c, realm)
			return
		}
		digest := sha256.Sum256([]byte(presented))
		matched := 0
		for i := range tokens {
			matched |= subtle.ConstantTimeCompare(digest[:], tokens[i][:])
		}
		if matched != 1 {
			log.Debug().Str("realm", realm).Msg("[billing/service-token] reject")
			unauthorized(c, realm)
			return
		}
		// The PRINCIPAL, for the verbs that audit an actor: the realm plus a
		// fingerprint of the token that matched. A shared token has no per-person
		// identity, and a fingerprint is the honest amount of one — it tells an
		// auditor WHICH configured secret acted, never what the secret is, and a
		// body-supplied actor tells them only what the caller chose to claim.
		c.Set(servicePrincipalKey, realm+":"+hex.EncodeToString(digest[:4]))
		c.Next()
	}
}

// servicePrincipalKey is the gin context key the ops verbs read their actor from.
const servicePrincipalKey = "service.principal"

// servicePrincipal returns the authenticated service principal, or "".
func servicePrincipal(c *gin.Context) string {
	return c.GetString(servicePrincipalKey)
}

func bearerToken(header string) (string, bool) {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	return token, token != ""
}

// unauthorized answers with the same body for a missing and for a wrong token.
// Distinguishing them would tell a prober whether it had found the header name,
// which is free information about a cluster-private surface.
func unauthorized(c *gin.Context, realm string) {
	c.Header("WWW-Authenticate", `Bearer realm="`+realm+`"`)
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
		"error": gin.H{"code": "unauthorized", "message": "a valid billing service token is required"},
	})
}

// ParseServiceTokens turns the configured comma-separated secrets into digests.
//
// It fails closed on a short secret rather than warning: a weak token on a money
// API is not a configuration smell to log, it is the whole boundary. An empty
// configuration returns no digests, and the caller then declines to register the
// surface at all — the same fail-closed shape B1 uses for a missing JWKS URL,
// because an unauthenticated internal money endpoint is worse than a missing one.
func ParseServiceTokens(raw string) ([][32]byte, error) {
	var out [][32]byte
	for _, part := range strings.Split(raw, ",") {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		if len(token) < minServiceTokenLength {
			return nil, errors.New("billing service token is shorter than the " +
				itoa(minServiceTokenLength) + "-character minimum; generate a random secret")
		}
		out = append(out, sha256.Sum256([]byte(token)))
	}
	return out, nil
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
