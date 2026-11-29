// user_directory_client.go — the core half of auth's internal People
// directory surface (auth: internal/http/user_directory_handlers.go).
//
// Everything here is DISPLAY data for the platform console: what keys a
// person holds, whether a credential lease is live, which organizations auth
// believes they are in. None of it is an authorization input — core gates the
// operator on admin.users.manage before calling, and auth re-checks the
// service token on arrival.
//
// Every method degrades rather than fails. An unreachable auth means the
// People page renders with the key and session columns unknown, which is a
// visibly incomplete page; a propagated error would mean no page at all, and
// the core-owned half (usage, activity, logins, memberships) is most of what
// an operator came for.
package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"tokamak/core/internal/domain/persondirectory"
)

// UserAPIKeys lists the keys a user owns.
func (c *RBACAdminClient) UserAPIKeys(ctx context.Context, userID uint) ([]persondirectory.AuthAPIKey, error) {
	var body struct {
		Data []persondirectory.AuthAPIKey `json:"data"`
	}
	if err := c.directoryGet(ctx, fmt.Sprintf("users/%d/api-keys", userID), &body); err != nil {
		return nil, err
	}
	return body.Data, nil
}

// UserSessions lists credential leases and in-flight CLI device logins.
func (c *RBACAdminClient) UserSessions(ctx context.Context, userID uint) (persondirectory.AuthSessions, error) {
	var body persondirectory.AuthSessions
	if err := c.directoryGet(ctx, fmt.Sprintf("users/%d/sessions", userID), &body); err != nil {
		return persondirectory.AuthSessions{}, err
	}
	return body, nil
}

// UserOrganizations lists auth's view of the person's memberships.
func (c *RBACAdminClient) UserOrganizations(ctx context.Context, userID uint) ([]persondirectory.AuthOrg, error) {
	var body struct {
		Data []persondirectory.AuthOrg `json:"data"`
	}
	if err := c.directoryGet(ctx, fmt.Sprintf("users/%d/organizations", userID), &body); err != nil {
		return nil, err
	}
	return body.Data, nil
}

// DirectorySummaries rolls up a whole page of people in one call.
//
// Returned keyed by numeric user id so the caller can merge without parsing;
// ids auth did not answer for are simply absent, which the caller renders as
// "no keys" rather than "unknown" — auth answering for a user at all means it
// looked, and a user with no keys produces zeroes.
func (c *RBACAdminClient) DirectorySummaries(ctx context.Context, userIDs []uint) (map[uint]persondirectory.AuthSummary, error) {
	out := make(map[uint]persondirectory.AuthSummary, len(userIDs))
	if c == nil || len(userIDs) == 0 {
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
	var body struct {
		Data []persondirectory.AuthSummary `json:"data"`
	}
	if err := c.directoryGet(ctx, "users/directory?ids="+strings.Join(parts, ","), &body); err != nil {
		return out, err
	}
	for _, s := range body.Data {
		if id, perr := strconv.ParseUint(strings.TrimSpace(s.UserID), 10, 64); perr == nil && id > 0 {
			out[uint(id)] = s
		}
	}
	return out, nil
}

// RevokeUserSessions revokes every live lease the user holds and reports how
// many were touched. Unlike the reads, a failure here IS propagated: an
// operator told the console to sign someone out, and reporting success
// without having done it would be a lie about a security action.
func (c *RBACAdminClient) RevokeUserSessions(ctx context.Context, userID uint) (int64, error) {
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" {
		return 0, fmt.Errorf("auth directory client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	endpoint := fmt.Sprintf("%s/api/auth/internal/users/%d/sessions/revoke", c.authServiceURL, userID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("build revoke-sessions request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("revoke-sessions request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return 0, fmt.Errorf("revoke-sessions returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var body struct {
		Revoked int64 `json:"revoked"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body); err != nil {
		return 0, fmt.Errorf("decode revoke-sessions response: %w", err)
	}
	return body.Revoked, nil
}

// directoryGet is the shared read path: service token in, JSON out, body
// bounded so a misbehaving peer cannot exhaust core's memory.
func (c *RBACAdminClient) directoryGet(ctx context.Context, suffix string, into any) error {
	return c.directoryGetLimit(ctx, suffix, into, 4<<20)
}

// directoryGetLimit is directoryGet with an explicit body bound, for the one
// read whose answer scales with the number of accounts.
func (c *RBACAdminClient) directoryGetLimit(ctx context.Context, suffix string, into any, limit int64) error {
	if c == nil || c.authServiceURL == "" || c.authServiceToken == "" {
		return fmt.Errorf("auth directory client not configured (AUTH_SERVICE_URL / AUTH_SERVICE_TOKEN)")
	}
	endpoint := c.authServiceURL + "/api/auth/internal/" + suffix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build auth directory request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.authServiceToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("auth directory request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("auth directory returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(into); err != nil {
		return fmt.Errorf("decode auth directory response: %w", err)
	}
	return nil
}

// AllDisabledUserIDs returns every suspended account on the platform.
//
// The People list's Enabled / Disabled filter has to narrow the candidate set
// BEFORE it paginates, and suspension lives in auth. The set is small by
// nature — a suspension is a deliberate operator action — so fetching it whole
// is cheaper than any per-page negotiation would be.
func (c *RBACAdminClient) AllDisabledUserIDs(ctx context.Context) (map[uint]bool, error) {
	out := make(map[uint]bool)
	var body struct {
		DisabledUserIDs []string `json:"disabled_user_ids"`
		Complete        bool     `json:"complete"`
	}
	if err := c.directoryGet(ctx, "users/disabled?all=1", &body); err != nil {
		return out, err
	}
	if !body.Complete {
		// An older auth ignores ?all and answers for the (absent) id list,
		// i.e. with an empty set. Treating that as "nobody is suspended"
		// would silently show suspended people under the Enabled filter, so
		// say so instead and let the caller drop the filter.
		return out, fmt.Errorf("auth did not answer the complete disabled set")
	}
	for _, raw := range body.DisabledUserIDs {
		if id, perr := strconv.ParseUint(strings.TrimSpace(raw), 10, 64); perr == nil && id > 0 {
			out[uint(id)] = true
		}
	}
	return out, nil
}

// PlatformRoleHolders returns every user holding a direct, unexpired
// platform-scope assignment of one of roles (nil: any platform role), mapped
// to the matching role names. The People list's Platform role filter applies
// this set in SQL before paginating, so unlike the display reads above an
// incomplete answer is an ERROR, never a degraded result: an auth that does
// not mark its answer complete (an older auth without the route) fails.
func (c *RBACAdminClient) PlatformRoleHolders(ctx context.Context, roles []string) (map[uint][]string, error) {
	out := make(map[uint][]string)
	var body struct {
		Data []struct {
			UserID string   `json:"user_id"`
			Roles  []string `json:"roles"`
		} `json:"data"`
		Complete bool `json:"complete"`
	}
	suffix := "users/directory/platform-roles"
	if len(roles) > 0 {
		suffix += "?roles=" + url.QueryEscape(strings.Join(roles, ","))
	}
	if err := c.directoryGetLimit(ctx, suffix, &body, 64<<20); err != nil {
		return out, err
	}
	if !body.Complete {
		return out, fmt.Errorf("auth did not answer the complete platform-role holder set")
	}
	for _, h := range body.Data {
		if id, perr := strconv.ParseUint(strings.TrimSpace(h.UserID), 10, 64); perr == nil && id > 0 {
			out[uint(id)] = h.Roles
		}
	}
	return out, nil
}

// PlatformRoleNames lists the platform-scope roles in auth's catalog.
func (c *RBACAdminClient) PlatformRoleNames(ctx context.Context) ([]string, error) {
	var body struct {
		Data []string `json:"data"`
	}
	if err := c.directoryGet(ctx, "users/directory/platform-role-names", &body); err != nil {
		return nil, err
	}
	return body.Data, nil
}
