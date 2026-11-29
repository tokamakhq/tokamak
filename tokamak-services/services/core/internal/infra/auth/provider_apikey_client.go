// Package auth provides infrastructure-level authentication clients.
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tokamak/contract/utils/crypto"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/config"
	domainmodel "tokamak/core/internal/domain/model"

	"github.com/rs/zerolog/log"
)

// AuthServiceKeyMarker and SystemOrgID are re-exported from domain/model, their
// canonical owner, so the client and the domain share one source of truth without
// the domain having to import this infra package.
const (
	AuthServiceKeyMarker = domainmodel.AuthServiceKeyMarker
	SystemOrgID          = domainmodel.SystemOrgID
)

// reasonAuthServiceNotConfigured is the platform error code returned when the auth
// service URL/token are missing for a provider API key operation.
const reasonAuthServiceNotConfigured = "provider-apikey-auth-service-not-configured"

// ProviderAPIKeyClient is a client for managing provider API keys in the auth service.
type ProviderAPIKeyClient struct {
	authServiceURL              string
	authServiceToken            string
	modelProviderSecretPrevious string
	modelProviderSecret         string
	httpClient                  *http.Client
	cache                       *apiKeyCache
}

// NewProviderAPIKeyClient creates a new ProviderAPIKeyClient.
func NewProviderAPIKeyClient(cfg *config.Config) *ProviderAPIKeyClient {
	authURL := ""
	authToken := ""
	modelProviderSecret := ""
	previous := ""
	if cfg != nil {
		authURL = cfg.AuthServiceURL
		authToken = cfg.AuthServiceToken
		modelProviderSecret = cfg.ModelProviderSecret
		previous = cfg.ModelProviderSecretPrevious
	}

	return &ProviderAPIKeyClient{
		authServiceURL:              strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken:            strings.TrimSpace(authToken),
		modelProviderSecret:         strings.TrimSpace(modelProviderSecret),
		modelProviderSecretPrevious: previous,
		httpClient:                  &http.Client{Timeout: 30 * time.Second},
		cache:                       newAPIKeyCache(apiKeyCacheTTL, apiKeyCacheMaxEntries),
	}
}

// apiKeyEndpoint builds the auth-service URL for a provider's API key. The provider
// ID is URL-encoded so path-special characters cannot alter routing.
func (c *ProviderAPIKeyClient) apiKeyEndpoint(providerID string, orgID uint) string {
	return fmt.Sprintf("%s/api/auth/internal/providers/%s/api-key?org_id=%d",
		c.authServiceURL, url.PathEscape(providerID), orgID)
}

// cacheKey scopes a cache entry by org and provider so it matches the keys used by
// StoreProviderAPIKey / DeleteProviderAPIKey for invalidation.
func cacheKey(orgID uint, providerID string) string {
	return fmt.Sprintf("%d:%s", orgID, providerID)
}

// ResolveAPIKey returns the plaintext provider API key given the value stored in
// core's EncryptedAPIKey column. It centralizes the read path shared by every
// inference/OCR/image client:
//   - AuthServiceKeyMarker      → fetch the key from the auth service
//   - any other non-empty value → legacy local ciphertext, decrypt with the model-provider secret
//   - empty                     → no key configured, returns ("", nil)
func (c *ProviderAPIKeyClient) ResolveAPIKey(ctx context.Context, storedKey, providerID string) (string, error) {
	switch {
	case strings.TrimSpace(storedKey) == "":
		return "", nil
	case storedKey == AuthServiceKeyMarker:
		// Serve auth-service-backed keys from a short-lived cache so we don't make a
		// blocking HTTP round-trip on every inference/OCR/image call. The cache is
		// invalidated on store/delete so rotations take effect immediately.
		key := cacheKey(SystemOrgID, providerID)
		if cached, ok := c.cache.get(key); ok {
			return cached, nil
		}
		apiKey, found, err := c.GetProviderAPIKey(ctx, SystemOrgID, providerID)
		if err != nil {
			return "", err
		}
		if !found {
			return "", platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
				"provider API key not found in auth service", nil, "provider-apikey-not-found")
		}
		c.cache.set(key, apiKey)
		return apiKey, nil
	default:
		if c.modelProviderSecret == "" {
			return "", platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
				"MODEL_PROVIDER_SECRET not configured", nil, "model-provider-secret-not-configured")
		}
		return crypto.DecryptWithPrevious(c.modelProviderSecret, c.modelProviderSecretPrevious, storedKey)
	}
}

// ProviderAPIKeyResponse is the response from auth service GET API key endpoint.
type ProviderAPIKeyResponse struct {
	APIKey string `json:"api_key"`
}

// StoreProviderAPIKey stores (PUT) the provider API key in the auth service.
// orgID is the organization ID - auth service uses this to scope the key.
func (c *ProviderAPIKeyClient) StoreProviderAPIKey(ctx context.Context, orgID uint, providerID, apiKey string) error {
	if c.authServiceURL == "" || c.authServiceToken == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
			"auth service not configured for provider API key storage", nil, reasonAuthServiceNotConfigured)
	}

	endpoint := c.apiKeyEndpoint(providerID, orgID)

	payload := map[string]string{"api_key": apiKey}
	body, err := json.Marshal(payload)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to marshal API key payload")
	}

	log.Debug().
		Str("provider_id", providerID).
		Str("endpoint", endpoint).
		Msg("[ProviderAPIKeyClient] Storing provider API key in auth service")

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to create PUT request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to store provider API key")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeExternal,
			fmt.Sprintf("auth service returned status %d when storing provider API key: %s", resp.StatusCode, string(respBody)), nil, "provider-apikey-store-error")
	}

	// The stored key changed; drop any cached copy so the next read sees the update.
	c.cache.delete(cacheKey(orgID, providerID))
	return nil
}

// GetProviderAPIKey retrieves the provider API key from the auth service.
// orgID is the organization ID - auth service uses this to scope the key.
// Returns (apiKey, found, error). found=false means key not in auth service (not an error).
func (c *ProviderAPIKeyClient) GetProviderAPIKey(ctx context.Context, orgID uint, providerID string) (string, bool, error) {
	if c.authServiceURL == "" || c.authServiceToken == "" {
		return "", false, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
			"auth service not configured for provider API key retrieval", nil, reasonAuthServiceNotConfigured)
	}

	endpoint := c.apiKeyEndpoint(providerID, orgID)

	log.Debug().
		Str("provider_id", providerID).
		Str("endpoint", endpoint).
		Msg("[ProviderAPIKeyClient] Retrieving provider API key from auth service")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to create GET request")
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to get provider API key")
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil // Key not found is not an error
	}

	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", false, platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeExternal,
			fmt.Sprintf("auth service returned status %d when getting provider API key: %s", resp.StatusCode, string(respBody)), nil, "provider-apikey-get-error")
	}

	var result ProviderAPIKeyResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", false, platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to decode API key response")
	}

	return result.APIKey, true, nil
}

// DeleteProviderAPIKey deletes the provider API key from the auth service.
// orgID is the organization ID - auth service uses this to scope the key.
func (c *ProviderAPIKeyClient) DeleteProviderAPIKey(ctx context.Context, orgID uint, providerID string) error {
	if c.authServiceURL == "" || c.authServiceToken == "" {
		return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeInternal,
			"auth service not configured for provider API key deletion", nil, reasonAuthServiceNotConfigured)
	}

	endpoint := c.apiKeyEndpoint(providerID, orgID)

	log.Debug().
		Str("provider_id", providerID).
		Str("endpoint", endpoint).
		Msg("[ProviderAPIKeyClient] Deleting provider API key from auth service")

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to create DELETE request")
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerInfrastructure, err, "failed to delete provider API key")
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return platformerrors.NewError(ctx, platformerrors.LayerInfrastructure, platformerrors.ErrorTypeExternal,
			fmt.Sprintf("auth service returned status %d when deleting provider API key: %s", resp.StatusCode, string(respBody)), nil, "provider-apikey-delete-error")
	}

	// The key is gone; drop any cached copy so the next read does not serve it.
	c.cache.delete(cacheKey(orgID, providerID))
	return nil
}
