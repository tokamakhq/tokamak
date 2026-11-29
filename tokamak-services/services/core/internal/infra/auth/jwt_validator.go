package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// JWTValidator validates self-signed HS256 JWT tokens.
type JWTValidator struct {
	signingKey []byte
	issuer     string
	clockSkew  time.Duration
}

// NewJWTValidator creates a new validator for self-signed tokens.
func NewJWTValidator(signingKey []byte, issuer string, clockSkew time.Duration) (*JWTValidator, error) {
	if len(signingKey) < 32 {
		return nil, fmt.Errorf("signing key must be at least 32 bytes, got %d", len(signingKey))
	}
	if clockSkew < 0 {
		clockSkew = -clockSkew
	}
	return &JWTValidator{
		signingKey: signingKey,
		issuer:     issuer,
		clockSkew:  clockSkew,
	}, nil
}

// Validate parses and validates the given JWT returning principal claims.
func (v *JWTValidator) Validate(_ context.Context, rawToken string) (*PrincipalClaims, error) {
	parser := jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	token, err := parser.Parse(rawToken, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return v.signingKey, nil
	})
	if err != nil {
		return nil, fmt.Errorf("parse token: %w", err)
	}

	if !token.Valid {
		return nil, errors.New("invalid token")
	}

	mapClaims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("invalid claims")
	}
	purpose, present := mapClaims["type"]
	if (present && purpose != "access") || (!present && mapClaims["tokamak.token.lightweight"] != true) {
		return nil, errors.New("invalid access token purpose")
	}

	iss := claimString(mapClaims["iss"])
	if v.issuer != "" && iss != v.issuer {
		return nil, fmt.Errorf("issuer mismatch: got %s, want %s", iss, v.issuer)
	}

	sub := claimString(mapClaims["sub"])
	if sub == "" {
		return nil, errors.New("sub claim missing")
	}

	expires := jwtNumericTime(mapClaims["exp"])
	issued := jwtNumericTime(mapClaims["iat"])
	notBefore := jwtNumericTime(mapClaims["nbf"])

	now := time.Now().UTC()
	if !expires.IsZero() && now.After(expires.Add(v.clockSkew)) {
		return nil, errors.New("token expired")
	}
	if !notBefore.IsZero() && now.Add(v.clockSkew).Before(notBefore) {
		return nil, errors.New("token not yet valid")
	}

	preferredUsername := claimString(mapClaims["preferred_username"])
	email := claimString(mapClaims["email"])
	name := claimString(mapClaims["name"])
	picture := claimString(mapClaims["picture"])
	tokenID := claimString(mapClaims["jti"])

	var roles []string
	if rawRoles, ok := mapClaims["roles"].([]interface{}); ok {
		for _, role := range rawRoles {
			if s, ok := role.(string); ok {
				roles = append(roles, s)
			}
		}
	}

	var scopes []string
	if scopeStr, ok := mapClaims["scope"].(string); ok && scopeStr != "" {
		scopes = strings.Split(scopeStr, " ")
	}

	featureFlags := extractStringSlice(mapClaims["feature_flags"])

	attributes := tokamakAttributesFromClaims(mapClaims)

	return &PrincipalClaims{
		Subject:           sub,
		Issuer:            iss,
		PreferredUsername: preferredUsername,
		Email:             email,
		Name:              name,
		Picture:           picture,
		Roles:             roles,
		Scopes:            scopes,
		FeatureFlags:      featureFlags,
		Attributes:        attributes,
		ExpiresAt:         expires,
		IssuedAt:          issued,
		NotBefore:         notBefore,
		TokenID:           tokenID,
	}, nil
}

// Ready always returns true for self-signed validator (no JWKS to fetch).
func (v *JWTValidator) Ready() bool {
	return true
}
