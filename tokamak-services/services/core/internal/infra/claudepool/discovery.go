package claudepool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	domain "tokamak/core/internal/domain/claudepool"
)

// ListModels handles Anthropic cursor pagination atomically. No partial result
// is returned on a failed page, redirect, malformed response or repeated cursor.
func (v *Validator) ListModels(ctx context.Context, endpoint, token string, aliases ...string) ([]domain.NativeModel, error) {
	if !domain.HostAllowed(endpoint, v.allowedHosts) {
		return nil, fmt.Errorf("native discovery endpoint is not allowlisted")
	}
	var models []domain.NativeModel
	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 20; page++ {
		u := strings.TrimRight(endpoint, "/") + "/models?limit=100"
		if cursor != "" {
			u += "&after_id=" + url.QueryEscape(cursor)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, fmt.Errorf("invalid discovery request")
		}
		req.Header.Set("Anthropic-Version", "2023-06-01")
		if strings.HasPrefix(token, "sk-ant-api") {
			req.Header.Set("X-API-Key", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := v.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("native discovery transport failed")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		// Subscription credentials may support messages/count_tokens but not
		// the Models API. Verify configured, priced IDs without generating.
		if page == 0 && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound) {
			return v.probePricedModels(ctx, endpoint, token, aliases)
		}
		if resp.StatusCode != http.StatusOK || readErr != nil || len(body) >= 2<<20 {
			return nil, fmt.Errorf("native discovery failed (HTTP %d)", resp.StatusCode)
		}
		var result struct {
			Data    []domain.NativeModel `json:"data"`
			HasMore bool                 `json:"has_more"`
			LastID  string               `json:"last_id"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return nil, fmt.Errorf("invalid native model response")
		}
		for _, m := range result.Data {
			if !strings.HasPrefix(m.ID, "claude-") || seen[m.ID] {
				return nil, fmt.Errorf("invalid or duplicate native model id")
			}
			seen[m.ID] = true
			models = append(models, m)
		}
		if !result.HasMore {
			return v.resolveAliases(ctx, endpoint, token, models, aliases)
		}
		if len(result.Data) == 0 || result.LastID == "" || result.LastID == cursor || result.LastID != result.Data[len(result.Data)-1].ID {
			return nil, fmt.Errorf("invalid native model pagination")
		}
		cursor = result.LastID
	}
	return nil, fmt.Errorf("native model pagination exceeded limit")
}

func (v *Validator) probePricedModels(ctx context.Context, endpoint, token string, ids []string) ([]domain.NativeModel, error) {
	if len(ids) == 0 || len(ids) > 32 {
		return nil, fmt.Errorf("native model probing requires 1-32 priced IDs")
	}
	models := []domain.NativeModel{}
	for _, id := range ids {
		if !strings.HasPrefix(id, "claude-") || strings.ContainsAny(id, "/\\?#[] ") {
			return nil, fmt.Errorf("invalid native model probe ID")
		}
		raw, _ := json.Marshal(map[string]any{
			"model":    id,
			"system":   []map[string]string{{"type": "text", "text": domain.ClaudeCodeIdentity}},
			"messages": []map[string]string{{"role": "user", "content": "count"}},
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(endpoint, "/")+"/messages/count_tokens", bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("invalid native model probe")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Anthropic-Version", "2023-06-01")
		if strings.HasPrefix(token, "sk-ant-api") {
			req.Header.Set("X-API-Key", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := v.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("native model probe unavailable")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode == 400 || resp.StatusCode == 403 || resp.StatusCode == 404 {
			continue
		}
		if resp.StatusCode != 200 || readErr != nil || len(body) >= 4096 {
			return nil, fmt.Errorf("native model probe failed (HTTP %d)", resp.StatusCode)
		}
		var count struct {
			InputTokens *int64 `json:"input_tokens"`
		}
		if json.Unmarshal(body, &count) != nil || count.InputTokens == nil || *count.InputTokens < 0 {
			return nil, fmt.Errorf("invalid native token count")
		}
		models = append(models, domain.NativeModel{ID: id, DisplayName: id})
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("no configured native model passed the upstream probe")
	}
	return models, nil
}

// Anthropic's list can contain snapshots while Claude sends an undated alias.
// Verify each configured alias through the upstream's own model lookup. Keep
// the caller-facing alias as its upstream ID; never guess a snapshot mapping.
func (v *Validator) resolveAliases(ctx context.Context, endpoint, token string, models []domain.NativeModel, aliases []string) ([]domain.NativeModel, error) {
	seen := map[string]bool{}
	for _, m := range models {
		seen[m.ID] = true
	}
	lookups := 0
	for _, alias := range aliases {
		if seen[alias] {
			continue
		}
		if !strings.HasPrefix(alias, "claude-") || strings.ContainsAny(alias, "/\\?#[] ") {
			return nil, fmt.Errorf("invalid native model alias")
		}
		lookups++
		if lookups > 32 {
			return nil, fmt.Errorf("native alias lookup limit exceeded")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/models/"+url.PathEscape(alias), nil)
		if err != nil {
			return nil, fmt.Errorf("invalid native alias request")
		}
		req.Header.Set("Anthropic-Version", "2023-06-01")
		if strings.HasPrefix(token, "sk-ant-api") {
			req.Header.Set("X-API-Key", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := v.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("native alias lookup failed")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			continue
		}
		if resp.StatusCode != http.StatusOK || readErr != nil || len(body) >= 128<<10 {
			return nil, fmt.Errorf("native alias lookup failed (HTTP %d)", resp.StatusCode)
		}
		var m domain.NativeModel
		if json.Unmarshal(body, &m) != nil || !strings.HasPrefix(m.ID, "claude-") {
			return nil, fmt.Errorf("invalid native alias response")
		}
		m.ID = alias
		models = append(models, m)
		seen[alias] = true
	}
	return models, nil
}
