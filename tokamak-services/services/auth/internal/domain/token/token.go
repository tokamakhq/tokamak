package token

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"tokamak/auth/internal/domain/identity"
)

type Pair struct {
	AccessToken      string    `json:"access_token"`
	RefreshToken     string    `json:"refresh_token"`
	ExpiresIn        int       `json:"expires_in"`
	TokenType        string    `json:"token_type"`
	ExpiresAt        time.Time `json:"-"`
	RefreshExpiresAt time.Time `json:"-"`
}

type Issuer struct {
	signingKey []byte
	issuer     string
	accessTTL  time.Duration
	refreshTTL time.Duration
}

func NewIssuer(signingKey []byte, issuer string, accessTTL, refreshTTL time.Duration) (*Issuer, error) {
	if len(signingKey) < 32 {
		return nil, fmt.Errorf("signing key must be at least 32 bytes, got %d", len(signingKey))
	}
	if strings.TrimSpace(issuer) == "" {
		issuer = "tokamak-auth"
	}
	if accessTTL <= 0 {
		accessTTL = time.Hour
	}
	if refreshTTL <= 0 {
		refreshTTL = 7 * 24 * time.Hour
	}
	return &Issuer{signingKey: signingKey, issuer: issuer, accessTTL: accessTTL, refreshTTL: refreshTTL}, nil
}

func (i *Issuer) IssueAccessToken(user identity.User, roles []string, rbacVersion int64) (string, error) {
	return i.issueAccessToken(user, roles, rbacVersion, time.Now().UTC())
}

func (i *Issuer) issueAccessToken(user identity.User, roles []string, rbacVersion int64, now time.Time) (string, error) {
	jti, err := generateJTI()
	if err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}
	claims := jwt.MapClaims{
		"type":                               "access",
		"sub":                                strconv.FormatInt(user.ID, 10),
		"iss":                                i.issuer,
		"iat":                                now.Unix(),
		"exp":                                now.Add(i.accessTTL).Unix(),
		"jti":                                jti,
		"tokamak.principal.type":             "user",
		"tokamak.principal.organization_id":  user.ActiveOrganizationID,
		"tokamak.rbac_version":               rbacVersion,
		"tokamak.token.lightweight":          true,
		"tokamak.token.policy_embedded":      false,
		"tokamak.token.permission_embedded":  false,
		"tokamak.token.organization_claimed": user.ActiveOrganizationID != 0,
	}
	if user.Email != "" {
		claims["email"] = user.Email
	}
	if user.Name != "" {
		claims["name"] = user.Name
	}
	if user.Username != "" {
		claims["preferred_username"] = user.Username
	}
	if user.Picture != "" {
		claims["picture"] = user.Picture
	}
	if len(roles) > 0 {
		claims["roles"] = roles
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(i.signingKey)
}

func (i *Issuer) IssueRefreshToken(user identity.User) (string, error) {
	return i.issueRefreshToken(user, time.Now().UTC())
}

func (i *Issuer) issueRefreshToken(user identity.User, now time.Time) (string, error) {
	jti, err := generateJTI()
	if err != nil {
		return "", fmt.Errorf("generate jti: %w", err)
	}
	claims := jwt.MapClaims{
		"sub":  strconv.FormatInt(user.ID, 10),
		"iss":  i.issuer,
		"iat":  now.Unix(),
		"exp":  now.Add(i.refreshTTL).Unix(),
		"jti":  jti,
		"type": "refresh",
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(i.signingKey)
}

func (i *Issuer) IssuePair(user identity.User, roles []string, rbacVersion int64) (*Pair, error) {
	// JWT exp, database expiry and cookie expiry use the same second precision.
	now := time.Now().UTC().Truncate(time.Second)
	accessToken, err := i.issueAccessToken(user, roles, rbacVersion, now)
	if err != nil {
		return nil, fmt.Errorf("issue access token: %w", err)
	}
	refreshToken, err := i.issueRefreshToken(user, now)
	if err != nil {
		return nil, fmt.Errorf("issue refresh token: %w", err)
	}
	return &Pair{
		AccessToken:      accessToken,
		RefreshToken:     refreshToken,
		ExpiresIn:        int(i.accessTTL.Seconds()),
		TokenType:        "Bearer",
		ExpiresAt:        time.Unix(now.Add(i.accessTTL).Unix(), 0).UTC(),
		RefreshExpiresAt: time.Unix(now.Add(i.refreshTTL).Unix(), 0).UTC(),
	}, nil
}

func (i *Issuer) RefreshTTL() time.Duration {
	return i.refreshTTL
}

func (i *Issuer) AccessTTL() time.Duration {
	return i.accessTTL
}

func Hash(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func generateJTI() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
