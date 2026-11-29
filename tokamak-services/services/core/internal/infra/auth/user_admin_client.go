package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// SetUserDisabled suspends (disabled=true) or re-activates (disabled=false) a
// user in the auth store — the authoritative account kill switch. Suspending
// gates the user's API keys AND live JWT/OIDC sessions in tokamak_auth, which
// disabling the account in the external IdP cannot do.
//
// POST {auth}/api/auth/internal/users/{id}/(deactivate|activate) (service token)
func (c *RBACAdminClient) SetUserDisabled(ctx context.Context, userID uint, disabled bool) error {
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" {
		return fmt.Errorf("rbac admin client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	action := "activate"
	if disabled {
		action = "deactivate"
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/users/%s/%s",
		c.authServiceURL, strconv.FormatUint(uint64(userID), 10), action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build set-user-disabled request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("set-user-disabled request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("set-user-disabled returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// DisabledUserIDs returns, of the given user ids, the subset currently
// suspended. Best-effort: an unconfigured client or empty input yields an empty
// map (never an error), so the admin People list still renders — the credential
// gate is enforced independently in auth, so a display miss is never a security
// gap.
//
// GET {auth}/api/auth/internal/users/disabled?ids=1,2,3 (service token)
func (c *RBACAdminClient) DisabledUserIDs(ctx context.Context, userIDs []uint) (map[uint]bool, error) {
	out := make(map[uint]bool)
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" || len(userIDs) == 0 {
		return out, nil
	}
	parts := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id > 0 {
			parts = append(parts, strconv.FormatUint(uint64(id), 10))
		}
	}
	if len(parts) == 0 {
		return out, nil
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/users/disabled?ids=%s",
		c.authServiceURL, strings.Join(parts, ","))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return out, fmt.Errorf("build disabled-users request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return out, fmt.Errorf("disabled-users request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return out, fmt.Errorf("disabled-users returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var body struct {
		DisabledUserIDs []string `json:"disabled_user_ids"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return out, fmt.Errorf("decode disabled-users response: %w", err)
	}
	for _, raw := range body.DisabledUserIDs {
		if id, perr := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); perr == nil && id > 0 {
			out[uint(id)] = true
		}
	}
	return out, nil
}
