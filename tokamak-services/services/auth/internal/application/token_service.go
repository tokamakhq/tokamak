package application

import (
	"context"
	"errors"
	"strings"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/token"
)

var ErrAuthDisabled = errors.New("auth token service is not configured")

type IdentityRepository interface {
	FindUserByID(ctx context.Context, id int64) (identity.User, bool, error)
	UpsertUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, error)
	RBACVersion(ctx context.Context) (int64, error)
	IsPlatformAdmin(ctx context.Context, userID int64) (bool, error)
}

type RefreshTokenRepository interface {
	StoreRefreshToken(ctx context.Context, userID int64, tokenHash string, expiresAt time.Time) error
	ValidateRefreshToken(ctx context.Context, tokenHash string) (int64, error)
	RevokeRefreshToken(ctx context.Context, tokenHash string) error
	RotateRefreshToken(ctx context.Context, userID int64, oldHash, newHash string, expiresAt time.Time) error
}

type TokenService struct {
	issuer       *token.Issuer
	identityRepo IdentityRepository
	refreshRepo  RefreshTokenRepository
	adminEmails  map[string]struct{}
	preview      PreviewConfig
}

type PreviewConfig struct {
	Mode    string
	Issuer  string
	Subject string
	Email   string
	Name    string
}

type TokenConfig struct {
	SigningSecret string
	Issuer        string
	AccessTTL     time.Duration
	RefreshTTL    time.Duration
	AdminEmails   []string
	Preview       PreviewConfig
}

type AccessTokenResponse struct {
	AccessToken      string    `json:"access_token"`
	RefreshToken     string    `json:"refresh_token"`
	TokenType        string    `json:"token_type"`
	ExpiresIn        int       `json:"expires_in"`
	ExpiresAt        time.Time `json:"expires_at"`
	RefreshExpiresAt time.Time `json:"-"`
}

func NewTokenService(identityRepo IdentityRepository, refreshRepo RefreshTokenRepository, cfg TokenConfig) (*TokenService, error) {
	if strings.TrimSpace(cfg.SigningSecret) == "" {
		return nil, ErrAuthDisabled
	}
	issuer, err := token.NewIssuer([]byte(cfg.SigningSecret), cfg.Issuer, cfg.AccessTTL, cfg.RefreshTTL)
	if err != nil {
		return nil, err
	}
	adminEmails := make(map[string]struct{}, len(cfg.AdminEmails))
	for _, email := range cfg.AdminEmails {
		email = strings.ToLower(strings.TrimSpace(email))
		if email != "" {
			adminEmails[email] = struct{}{}
		}
	}
	return &TokenService{
		issuer:       issuer,
		identityRepo: identityRepo,
		refreshRepo:  refreshRepo,
		adminEmails:  adminEmails,
		preview:      cfg.Preview,
	}, nil
}

func (s *TokenService) PreviewLogin(ctx context.Context) (*AccessTokenResponse, error) {
	if s == nil {
		return nil, ErrAuthDisabled
	}
	if strings.ToLower(strings.TrimSpace(s.preview.Mode)) != "local" {
		return nil, errors.New("preview login is not enabled")
	}
	email := defaultString(s.preview.Email, "preview@tokamak.local")
	name := defaultString(s.preview.Name, "Sandbox Preview")
	subject := defaultString(s.preview.Subject, "sandbox-preview-user")
	issuer := defaultString(s.preview.Issuer, "preview_local")
	username := email
	if local, _, ok := strings.Cut(email, "@"); ok && strings.TrimSpace(local) != "" {
		username = local
	}
	user, err := s.identityRepo.UpsertUser(ctx, identity.ExternalIdentity{
		Provider:      "preview_local",
		EmailVerified: true,
		Issuer:        issuer,
		Subject:       subject,
		Username:      username,
		Email:         email,
		Name:          name,
	})
	if err != nil {
		return nil, err
	}
	return s.issueAndStorePair(ctx, user)
}

func (s *TokenService) Refresh(ctx context.Context, refreshToken string) (*AccessTokenResponse, error) {
	if s == nil {
		return nil, ErrAuthDisabled
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, errors.New("refresh_token required")
	}
	hash := token.Hash(refreshToken)
	userID, err := s.refreshRepo.ValidateRefreshToken(ctx, hash)
	if err != nil {
		return nil, err
	}
	user, ok, err := s.identityRepo.FindUserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("user not found")
	}
	return s.issuePair(ctx, user, hash)
}

func (s *TokenService) Logout(ctx context.Context, refreshToken string) error {
	if s == nil {
		return ErrAuthDisabled
	}
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil
	}
	return s.refreshRepo.RevokeRefreshToken(ctx, token.Hash(refreshToken))
}

// IssueSession mints a Tokamak session for an existing user. It is for sign-in
// methods this service proves itself (the emailed one-time code), where no
// identity provider issues a token. The pair refreshes through
// /auth/refresh-token and revokes through /auth/logout like any other
// self-issued session.
func (s *TokenService) IssueSession(ctx context.Context, user identity.User) (*AccessTokenResponse, error) {
	if s == nil {
		return nil, ErrAuthDisabled
	}
	return s.issueAndStorePair(ctx, user)
}

func (s *TokenService) issueAndStorePair(ctx context.Context, user identity.User) (*AccessTokenResponse, error) {
	return s.issuePair(ctx, user, "")
}

func (s *TokenService) issuePair(ctx context.Context, user identity.User, oldHash string) (*AccessTokenResponse, error) {
	rbacVersion, err := s.identityRepo.RBACVersion(ctx)
	if err != nil {
		rbacVersion = 1
	}
	roles := s.rolesForUser(ctx, user)
	pair, err := s.issuer.IssuePair(user, roles, rbacVersion)
	if err != nil {
		return nil, err
	}
	expiresAt := pair.RefreshExpiresAt
	if oldHash == "" {
		err = s.refreshRepo.StoreRefreshToken(ctx, user.ID, token.Hash(pair.RefreshToken), expiresAt)
	} else {
		err = s.refreshRepo.RotateRefreshToken(ctx, user.ID, oldHash, token.Hash(pair.RefreshToken), expiresAt)
	}
	if err != nil {
		return nil, err
	}
	return &AccessTokenResponse{
		AccessToken:      pair.AccessToken,
		RefreshToken:     pair.RefreshToken,
		TokenType:        pair.TokenType,
		ExpiresIn:        pair.ExpiresIn,
		ExpiresAt:        pair.ExpiresAt,
		RefreshExpiresAt: pair.RefreshExpiresAt,
	}, nil
}

func (s *TokenService) rolesForUser(ctx context.Context, user identity.User) []string {
	if _, ok := s.adminEmails[strings.ToLower(user.Email)]; ok && user.Email != "" {
		return []string{"admin"}
	}
	isAdmin, err := s.identityRepo.IsPlatformAdmin(ctx, user.ID)
	if err == nil && isAdmin {
		return []string{"admin"}
	}
	return nil
}

func defaultString(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	return value
}
