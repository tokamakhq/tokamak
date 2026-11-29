package application

import (
	"context"

	"tokamak/auth/internal/repository/postgres"
)

type ProviderAPIKeyService struct {
	store *postgres.Store
}

func NewProviderAPIKeyService(store *postgres.Store) *ProviderAPIKeyService {
	return &ProviderAPIKeyService{store: store}
}

// StoreProviderAPIKey stores or upserts a provider API key for the given org + provider.
// The API key is stored encrypted at rest via the auth service's DB encryption.
func (s *ProviderAPIKeyService) StoreProviderAPIKey(ctx context.Context, orgID int64, providerID, apiKey string) error {
	return s.store.CreateProviderAPIKey(ctx, orgID, providerID, apiKey)
}

// GetProviderAPIKey retrieves a provider API key. Returns ErrNotFound if not set.
func (s *ProviderAPIKeyService) GetProviderAPIKey(ctx context.Context, orgID int64, providerID string) (string, error) {
	return s.store.GetProviderAPIKey(ctx, orgID, providerID)
}

// DeleteProviderAPIKey soft-deletes a provider API key.
func (s *ProviderAPIKeyService) DeleteProviderAPIKey(ctx context.Context, orgID int64, providerID string) error {
	return s.store.DeleteProviderAPIKey(ctx, orgID, providerID)
}