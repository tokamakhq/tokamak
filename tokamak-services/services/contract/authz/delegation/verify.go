package delegation

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Verify parses a compact JWS, checks the EdDSA signature against a key
// resolved by `kid`, then enforces every gate listed in plan §5.4: issuer,
// audience, purpose allowlist, hard 300s TTL cap, exp/nbf, jti revocation,
// and presence of required custom claims.
//
// On any failure it returns one of the sentinel errors from claims.go so
// callers can map them to 401 without leaking implementation detail.
func Verify(rawToken string, opts VerifyOptions) (*Claims, error) {
	if opts.PublicKeys == nil {
		return nil, fmt.Errorf("delegation.Verify: PublicKeys resolver required")
	}
	if opts.AcceptedAudience == "" {
		return nil, fmt.Errorf("delegation.Verify: AcceptedAudience required")
	}

	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithoutClaimsValidation(),
	)

	claims := &Claims{}
	tok, err := parser.ParseWithClaims(rawToken, claims, func(t *jwt.Token) (interface{}, error) {
		kid, _ := t.Header["kid"].(string)
		key, kerr := opts.PublicKeys.PublicKey(kid)
		if kerr != nil {
			return nil, ErrUnknownKey
		}
		if _, ok := t.Method.(*jwt.SigningMethodEd25519); !ok {
			return nil, ErrSignatureInvalid
		}
		return ed25519.PublicKey(key), nil
	})
	if err != nil {
		// Distinguish signature failure from key-lookup failure so the
		// caller can log the gateway/JWKS as the suspect.
		if errors.Is(err, ErrUnknownKey) {
			return nil, ErrUnknownKey
		}
		return nil, ErrSignatureInvalid
	}
	if tok == nil || !tok.Valid {
		return nil, ErrSignatureInvalid
	}

	if claims.Issuer != Issuer {
		return nil, ErrIssuerMismatch
	}
	if !slices.Contains(claims.Audience, opts.AcceptedAudience) {
		return nil, ErrAudienceMismatch
	}
	if claims.TokamakDelegationPurpose == "" || !slices.Contains(opts.AllowedPurposes, claims.TokamakDelegationPurpose) {
		return nil, ErrPurposeNotAllowed
	}

	now := opts.Now
	if now == nil {
		now = func() int64 { return time.Now().Unix() }
	}
	nowSec := now()

	if claims.IssuedAt == nil || claims.ExpiresAt == nil || claims.NotBefore == nil {
		return nil, ErrMissingClaim
	}
	iat := claims.IssuedAt.Unix()
	exp := claims.ExpiresAt.Unix()
	nbf := claims.NotBefore.Unix()
	if exp-iat > MaxTTLSeconds {
		return nil, ErrTTLTooLong
	}
	if nowSec >= exp {
		return nil, ErrExpired
	}
	if nowSec < nbf {
		return nil, ErrNotYetValid
	}

	if claims.ID == "" {
		return nil, ErrMissingClaim
	}
	if claims.Subject == "" {
		return nil, ErrMissingClaim
	}
	if claims.TokamakPrincipalType == "" {
		return nil, ErrMissingClaim
	}
	// TokamakPrincipalOrgID is intentionally allowed to be zero: service
	// principals and routes that don't gate on org membership (the §3 frozen
	// public API, for example) legitimately mint tokens without a resolved
	// org. Consumers that require a non-zero org must enforce that themselves
	// against claims.TokamakPrincipalOrgID after Verify returns.
	if len(claims.TokamakDelegationPermissions) == 0 {
		return nil, ErrMissingClaim
	}
	if claims.TokamakRequestID == "" {
		return nil, ErrMissingClaim
	}

	if opts.Revocation == nil {
		return nil, ErrRevocationUnavailable
	}
	revoked, rerr := opts.Revocation.IsRevoked(claims.ID)
	if rerr != nil {
		return nil, ErrRevocationUnavailable
	}
	if revoked {
		return nil, ErrJTIRevoked
	}

	return claims, nil
}
