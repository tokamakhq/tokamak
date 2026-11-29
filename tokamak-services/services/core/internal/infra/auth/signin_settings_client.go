package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/signinsettings"
)

// SignInSettingsClient is the HTTP implementation of signinsettings.Client: it reads and writes the auth service's sign-in overrides.
//
// The overrides live in auth's own database, written through its internal API
// with the same service token core's other calls use, so auth needs no
// credential to reach core and a change is live the moment it is saved.
//
// GET/PUT/DELETE {auth}/api/auth/internal/signin-settings (service token)
type SignInSettingsClient struct {
	authServiceURL   string
	authServiceToken string
	httpClient       *http.Client
}

var _ signinsettings.Client = (*SignInSettingsClient)(nil)

// NewSignInSettingsClient builds the client from core's auth settings.
func NewSignInSettingsClient(cfg *config.Config) *SignInSettingsClient {
	authURL, authToken := "", ""
	if cfg != nil {
		authURL, authToken = cfg.AuthServiceURL, cfg.AuthServiceToken
	}
	return &SignInSettingsClient{
		authServiceURL:   strings.TrimRight(strings.TrimSpace(authURL), "/"),
		authServiceToken: strings.TrimSpace(authToken),
		httpClient:       &http.Client{Timeout: 10 * time.Second},
	}
}

// Get returns the live state.
func (c *SignInSettingsClient) Get(ctx context.Context) (signinsettings.State, error) {
	return c.do(ctx, http.MethodGet, nil, nil)
}

// Put stores overrides for the named switches and returns the new state.
func (c *SignInSettingsClient) Put(ctx context.Context, settings map[string]bool, updatedBy string) (signinsettings.State, error) {
	return c.do(ctx, http.MethodPut, map[string]any{"settings": settings, "updated_by": updatedBy}, nil)
}

// Reset removes the named overrides, or every override when none are named.
func (c *SignInSettingsClient) Reset(ctx context.Context, keys ...string) (signinsettings.State, error) {
	query := url.Values{}
	for _, k := range keys {
		query.Add("key", k)
	}
	return c.do(ctx, http.MethodDelete, nil, query)
}

func (c *SignInSettingsClient) do(ctx context.Context, method string, body any, query url.Values) (signinsettings.State, error) {
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" {
		return signinsettings.State{}, errors.New("sign-in settings client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	endpoint := c.authServiceURL + "/api/auth/internal/signin-settings"
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return signinsettings.State{}, fmt.Errorf("encode sign-in settings request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return signinsettings.State{}, fmt.Errorf("build sign-in settings request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return signinsettings.State{}, fmt.Errorf("sign-in settings request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		refusal := &signinsettings.Error{Status: resp.StatusCode}
		var payload struct {
			Error  string `json:"error"`
			Code   string `json:"code"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(raw, &payload) == nil {
			refusal.Code, refusal.Message, refusal.Reason = payload.Code, payload.Error, payload.Reason
		}
		return signinsettings.State{}, refusal
	}
	var state signinsettings.State
	if err := json.Unmarshal(raw, &state); err != nil {
		return signinsettings.State{}, fmt.Errorf("decode sign-in settings: %w", err)
	}
	return state, nil
}
