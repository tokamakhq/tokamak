package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/domain/user"
)

const systemKeyMinterBodyLimit = 2048

type SystemKeyMinter struct {
	authBaseURL  string
	serviceToken string
	httpClient   *http.Client
}

type systemKeyRequest struct {
	Name             string `json:"name"`
	ExpiresInSeconds int64  `json:"expires_in_seconds,omitempty"`
}

type systemKeyResponse struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Suffix     string     `json:"suffix"`
	Source     string     `json:"source"`
	IsSystem   bool       `json:"is_system"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Key        string     `json:"key,omitempty"`
}

func NewSystemKeyMinter(authBaseURL, serviceToken string) *SystemKeyMinter {
	return &SystemKeyMinter{
		authBaseURL:  strings.TrimRight(strings.TrimSpace(authBaseURL), "/"),
		serviceToken: strings.TrimSpace(serviceToken),
		httpClient:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (m *SystemKeyMinter) CreateSystemKey(ctx context.Context, usr *user.User, name string, requestedTTL time.Duration) (*apikey.APIKey, string, error) {
	if m == nil || strings.TrimSpace(m.authBaseURL) == "" {
		return nil, "", fmt.Errorf("auth system key minter: auth service URL is required")
	}
	if strings.TrimSpace(m.serviceToken) == "" {
		return nil, "", fmt.Errorf("auth system key minter: auth service token is required")
	}
	if usr == nil || usr.ID == 0 {
		return nil, "", fmt.Errorf("auth system key minter: user is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, "", fmt.Errorf("auth system key minter: key name is required")
	}

	payload := systemKeyRequest{
		Name:             name,
		ExpiresInSeconds: ttlSeconds(requestedTTL),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("auth system key minter: marshal request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/users/%s/system-key", m.authBaseURL, strconv.FormatUint(uint64(usr.ID), 10))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("auth system key minter: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.serviceToken)

	client := m.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("auth system key minter: call auth service: %w", err)
	}
	defer resp.Body.Close()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, systemKeyMinterBodyLimit+1))
	if readErr != nil {
		return nil, "", fmt.Errorf("auth system key minter: read auth response: %w", readErr)
	}
	if len(respBody) > systemKeyMinterBodyLimit {
		respBody = append(respBody[:systemKeyMinterBodyLimit], []byte("...<truncated>")...)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("auth system key minter: auth service returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var out systemKeyResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, "", fmt.Errorf("auth system key minter: decode auth response: %w", err)
	}
	if strings.TrimSpace(out.Key) == "" {
		return nil, "", fmt.Errorf("auth system key minter: auth service returned empty key")
	}
	return &apikey.APIKey{
		ID:         out.ID,
		UserID:     usr.ID,
		Name:       out.Name,
		Prefix:     out.Prefix,
		Suffix:     out.Suffix,
		Source:     out.Source,
		IsSystem:   out.IsSystem,
		ExpiresAt:  out.ExpiresAt,
		RevokedAt:  out.RevokedAt,
		LastUsedAt: out.LastUsedAt,
		CreatedAt:  out.CreatedAt,
	}, out.Key, nil
}

func ttlSeconds(ttl time.Duration) int64 {
	if ttl <= 0 {
		return 0
	}
	seconds := ttl / time.Second
	if ttl%time.Second != 0 {
		seconds++
	}
	if seconds <= 0 {
		return 1
	}
	return int64(seconds)
}
