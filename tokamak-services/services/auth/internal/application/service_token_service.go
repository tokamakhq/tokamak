// Package application — service-token orchestration.
//
// Issuance generates a fresh opaque token, hashes it, and persists the
// hashed row. The plaintext is returned exactly once and never stored or
// logged. Validation re-hashes a presented token and looks up the row.
package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tokamak/auth/internal/domain/servicetoken"
)

// ServiceTokenRepository is the storage contract the application service
// needs. Auth's Postgres store satisfies it.
type ServiceTokenRepository interface {
	CreateServiceToken(ctx context.Context, token servicetoken.Token, hash string) (servicetoken.Token, error)
	ListServiceTokens(ctx context.Context, serviceName, audience string) ([]servicetoken.Token, error)
	RevokeServiceToken(ctx context.Context, tokenID string, revokedAt time.Time) error
	ValidateServiceToken(ctx context.Context, rawToken string) (servicetoken.Token, error)
}

// ServiceTokenService implements the Auth-side service-token lifecycle.
type ServiceTokenService struct {
	repo ServiceTokenRepository
	now  func() time.Time
}

// NewServiceTokenService wires a service. now defaults to time.Now when nil.
func NewServiceTokenService(repo ServiceTokenRepository) *ServiceTokenService {
	return &ServiceTokenService{repo: repo, now: time.Now}
}

// IssuedToken bundles the persisted row with the plaintext secret. The
// secret is returned exactly once at issuance.
type IssuedToken struct {
	Token  servicetoken.Token `json:"token"`
	Secret string             `json:"secret"`
}

// Issue creates a new service token. The plaintext lives only in the
// returned IssuedToken; subsequent reads of the token row will not include
// the secret.
func (s *ServiceTokenService) Issue(ctx context.Context, in servicetoken.IssueInput) (IssuedToken, error) {
	if s == nil || s.repo == nil {
		return IssuedToken{}, errors.New("service token service is not initialized")
	}
	if err := in.Validate(); err != nil {
		return IssuedToken{}, err
	}
	secret, hash, err := servicetoken.GenerateSecret()
	if err != nil {
		return IssuedToken{}, fmt.Errorf("generate service token secret: %w", err)
	}
	created := servicetoken.Token{
		ServiceName: in.ServiceName,
		Audience:    in.Audience,
		Scopes:      in.Scopes,
		Prefix:      servicetoken.Prefix,
		Suffix:      servicetoken.SuffixOf(secret),
		ExpiresAt:   s.now().Add(in.TTL).UTC(),
	}
	stored, err := s.repo.CreateServiceToken(ctx, created, hash)
	if err != nil {
		return IssuedToken{}, err
	}
	stored.Prefix = servicetoken.Prefix
	stored.Suffix = created.Suffix
	return IssuedToken{Token: stored, Secret: secret}, nil
}

// List returns service tokens, optionally filtered by name and audience.
func (s *ServiceTokenService) List(ctx context.Context, serviceName, audience string) ([]servicetoken.Token, error) {
	if s == nil || s.repo == nil {
		return nil, errors.New("service token service is not initialized")
	}
	return s.repo.ListServiceTokens(ctx, serviceName, audience)
}

// Revoke marks the token as revoked. Returns servicetoken.ErrNotFound when
// no matching row exists or the row was already revoked.
func (s *ServiceTokenService) Revoke(ctx context.Context, tokenID string) error {
	if s == nil || s.repo == nil {
		return errors.New("service token service is not initialized")
	}
	return s.repo.RevokeServiceToken(ctx, tokenID, s.now())
}

// Validate looks up a presented plaintext token, returning the canonical
// row when it is active.
func (s *ServiceTokenService) Validate(ctx context.Context, rawToken string) (servicetoken.Token, error) {
	if s == nil || s.repo == nil {
		return servicetoken.Token{}, errors.New("service token service is not initialized")
	}
	return s.repo.ValidateServiceToken(ctx, rawToken)
}
