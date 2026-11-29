package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"tokamak/core/internal/domain/apikey"
)

const (
	apiKeyValidatorBodyLimit = 16 * 1024

	// validateCacheTTL bounds how long a positive verdict is served from
	// memory. Key revocations made elsewhere take up to this long to bite.
	validateCacheTTL = 60 * time.Second

	// validateNegativeTTL is deliberately shorter: a CLI key is typically
	// used seconds after it is minted, and a stale rejection must not
	// block it for a full minute.
	validateNegativeTTL = 15 * time.Second
)

// APIKeyValidator answers core's API-key validation against the auth
// service, which owns tokamak_auth.api_keys since the identity split.
// Core's own api_keys table stopped receiving new keys when minting moved
// to auth, so the OTLP ingest gate (the last local-only validator) rejected
// every post-split key with "NOT FOUND (hash mismatch?)".
//
// Verdicts are cached briefly keyed by the key's sha256 — OTLP exporters
// flush every few seconds, and without the cache every batch would be an
// auth round-trip. The validation endpoint authenticates by the key itself,
// so no service token is required.
//
// It satisfies apikey.RemoteKeyValidator.
type APIKeyValidator struct {
	authBaseURL string
	httpClient  *http.Client

	mu    sync.Mutex
	cache map[string]apiKeyVerdict
}

type apiKeyVerdict struct {
	info      *apikey.RemoteValidation
	ok        bool
	expiresAt time.Time
}

// NewAPIKeyValidator builds a validator pointed at the auth service.
// authBaseURL comes from cfg.AuthServiceURL.
func NewAPIKeyValidator(authBaseURL string) *APIKeyValidator {
	return &APIKeyValidator{
		authBaseURL: strings.TrimRight(strings.TrimSpace(authBaseURL), "/"),
		httpClient:  &http.Client{Timeout: 5 * time.Second},
		cache:       make(map[string]apiKeyVerdict),
	}
}

// ValidateAPIKey resolves rawKey via POST /api/auth/validate-api-key.
// Returns (identity, true, nil) on a vouched key, (nil, false, nil) when
// auth rejects it, and an error only when auth cannot be consulted — the
// caller falls back to its local table in that case.
func (v *APIKeyValidator) ValidateAPIKey(ctx context.Context, rawKey string) (*apikey.RemoteValidation, bool, error) {
	if v == nil || v.authBaseURL == "" {
		return nil, false, fmt.Errorf("api key validator not configured")
	}
	rawKey = strings.TrimSpace(rawKey)
	if rawKey == "" {
		return nil, false, nil
	}
	sum := sha256.Sum256([]byte(rawKey))
	cacheKey := hex.EncodeToString(sum[:])

	if verdict, hit := v.cachedVerdict(cacheKey); hit {
		return verdict.info, verdict.ok, nil
	}

	body, err := json.Marshal(map[string]string{"api_key": rawKey})
	if err != nil {
		return nil, false, fmt.Errorf("marshal validate-api-key payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		v.authBaseURL+"/api/auth/validate-api-key", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("build validate-api-key request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := v.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("validate-api-key request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		var identity struct {
			OrganizationID int64  `json:"organization_id"`
			TeamID         int64  `json:"team_id"`
			ID             string `json:"id"`
			Subject        string `json:"subject"`
			Username       string `json:"username"`
			Email          string `json:"email"`
			APIKeyID       string `json:"api_key_id"`
			APIKeySource   string `json:"api_key_source"`
			IsSystem       bool   `json:"is_system"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, apiKeyValidatorBodyLimit)).Decode(&identity); err != nil {
			return nil, false, fmt.Errorf("decode validate-api-key response: %w", err)
		}
		if strings.TrimSpace(identity.ID) == "" {
			return nil, false, fmt.Errorf("validate-api-key response missing principal id")
		}
		info := &apikey.RemoteValidation{
			UserID:         identity.ID,
			OrganizationID: identity.OrganizationID,
			TeamID:         identity.TeamID,
			Subject:        identity.Subject,
			Username:       identity.Username,
			Email:          identity.Email,
			KeyID:          identity.APIKeyID,
			KeySource:      identity.APIKeySource,
			IsSystem:       identity.IsSystem,
		}
		v.storeVerdict(cacheKey, apiKeyVerdict{info: info, ok: true, expiresAt: time.Now().Add(validateCacheTTL)})
		return info, true, nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusBadRequest:
		v.storeVerdict(cacheKey, apiKeyVerdict{ok: false, expiresAt: time.Now().Add(validateNegativeTTL)})
		return nil, false, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, false, fmt.Errorf("validate-api-key returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
}

func (v *APIKeyValidator) cachedVerdict(key string) (apiKeyVerdict, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	verdict, ok := v.cache[key]
	if !ok || time.Now().After(verdict.expiresAt) {
		delete(v.cache, key)
		return apiKeyVerdict{}, false
	}
	return verdict, true
}

func (v *APIKeyValidator) storeVerdict(key string, verdict apiKeyVerdict) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// Bound the cache; a flood of distinct invalid keys must not grow it
	// without limit.
	if len(v.cache) >= 4096 {
		v.cache = make(map[string]apiKeyVerdict)
	}
	v.cache[key] = verdict
}
