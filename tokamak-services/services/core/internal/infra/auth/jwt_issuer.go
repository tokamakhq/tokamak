package auth

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/core/internal/domain/user"
)

// TokenPair holds an access token and a refresh token.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	TokenType    string `json:"token_type"`
}

// TokenIssuer creates and validates self-signed JWT tokens using HS256.
type TokenIssuer struct {
	signingKey []byte
	issuer     string
	accessTTL  time.Duration
	refreshTTL time.Duration
}

// NewTokenIssuer creates a token issuer.
// signingKey must be at least 32 bytes.
func NewTokenIssuer(signingKey []byte, issuer string, accessTTL, refreshTTL time.Duration) (*TokenIssuer, error) {
	if len(signingKey) < 32 {
		return nil, fmt.Errorf("signing key must be at least 32 bytes, got %d", len(signingKey))
	}
	if issuer == "" {
		issuer = "tokamak"
	}
	if accessTTL <= 0 {
		accessTTL = time.Hour
	}
	if refreshTTL <= 0 {
		refreshTTL = 7 * 24 * time.Hour
	}
	return &TokenIssuer{
		signingKey: signingKey,
		issuer:     issuer,
		accessTTL:  accessTTL,
		refreshTTL: refreshTTL,
	}, nil
}

// IssueAccessToken creates a signed access token for the given user and roles.
func (t *TokenIssuer) IssueAccessToken(u *user.User, roles []string) (string, error) {
	now := time.Now().UTC()
	jti, err := generateJTI()
	if err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}

	claims := jwt.MapClaims{
		"sub":                       strconv.FormatUint(uint64(u.ID), 10),
		"iss":                       t.issuer,
		"iat":                       now.Unix(),
		"exp":                       now.Add(t.accessTTL).Unix(),
		"jti":                       jti,
		"type":                      "access",
		"tokamak.principal.type":    "user",
		"tokamak.token.lightweight": true,
	}

	if u.Email != nil {
		claims["email"] = *u.Email
	}
	if u.Name != nil {
		claims["name"] = *u.Name
	}
	if u.Username != nil {
		claims["preferred_username"] = *u.Username
	}
	if u.Picture != nil {
		claims["picture"] = *u.Picture
	}
	if len(roles) > 0 {
		claims["roles"] = roles
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(t.signingKey)
}

// IssueImpersonationAccessToken creates a signed access token for the target user
// with additional claims identifying the admin who initiated the impersonation.
func (t *TokenIssuer) IssueImpersonationAccessToken(u *user.User, roles []string, impersonatorID, impersonatorEmail string) (string, error) {
	now := time.Now().UTC()
	jti, err := generateJTI()
	if err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}

	claims := jwt.MapClaims{
		"sub":                       strconv.FormatUint(uint64(u.ID), 10),
		"iss":                       t.issuer,
		"iat":                       now.Unix(),
		"exp":                       now.Add(t.accessTTL).Unix(),
		"jti":                       jti,
		"type":                      "access",
		"tokamak.principal.type":    "user",
		"tokamak.token.lightweight": true,
		"attributes": map[string]any{
			"impersonated_by_id":    impersonatorID,
			"impersonated_by_email": impersonatorEmail,
		},
	}

	if u.Email != nil {
		claims["email"] = *u.Email
	}
	if u.Name != nil {
		claims["name"] = *u.Name
	}
	if u.Username != nil {
		claims["preferred_username"] = *u.Username
	}
	if u.Picture != nil {
		claims["picture"] = *u.Picture
	}
	if len(roles) > 0 {
		claims["roles"] = roles
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(t.signingKey)
}

// IssueRefreshToken creates a signed refresh token with minimal claims.
func (t *TokenIssuer) IssueRefreshToken(u *user.User) (string, error) {
	now := time.Now().UTC()
	jti, err := generateJTI()
	if err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}

	claims := jwt.MapClaims{
		"sub":  strconv.FormatUint(uint64(u.ID), 10),
		"iss":  t.issuer,
		"iat":  now.Unix(),
		"exp":  now.Add(t.refreshTTL).Unix(),
		"jti":  jti,
		"type": "refresh",
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(t.signingKey)
}

// IssueTokenPair creates both an access and refresh token.
func (t *TokenIssuer) IssueTokenPair(u *user.User, roles []string) (*TokenPair, error) {
	accessToken, err := t.IssueAccessToken(u, roles)
	if err != nil {
		return nil, fmt.Errorf("issue access token: %w", err)
	}

	refreshToken, err := t.IssueRefreshToken(u)
	if err != nil {
		return nil, fmt.Errorf("issue refresh token: %w", err)
	}

	return &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    int(t.accessTTL.Seconds()),
		TokenType:    "Bearer",
	}, nil
}

// AccessTTL returns the configured access token TTL.
func (t *TokenIssuer) AccessTTL() time.Duration {
	return t.accessTTL
}

// RefreshTTL returns the configured refresh token TTL.
func (t *TokenIssuer) RefreshTTL() time.Duration {
	return t.refreshTTL
}

func generateJTI() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
