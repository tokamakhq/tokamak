package claudepool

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
	"time"

	domain "tokamak/core/internal/domain/claudepool"
)

// Validator implements domain/claudepool.TokenValidator with one cheap
// count_tokens call against Anthropic, using the Claude Code identity block so
// the call is shaped exactly like the traffic the pool will serve.
type Validator struct {
	allowedHosts []string
	baseURL      string
	client       *http.Client
}

// NewValidator builds a validator against baseURL ("./v1"). The target must be
// an HTTPS URL on the pool's host allowlist: every plaintext token an admin
// registers is sent here once, so a misconfigured URL would leak all of them.
func NewValidator(baseURL string, allowedHosts []string) (*Validator, error) {
	if !domain.HostAllowed(baseURL, allowedHosts) {
		return nil, fmt.Errorf("claude pool: validation URL %q is not an HTTPS URL on the allowlist %v", baseURL, allowedHosts)
	}
	return &Validator{
		allowedHosts: append([]string(nil), allowedHosts...),
		baseURL:      strings.TrimRight(baseURL, "/"),
		client: &http.Client{
			Timeout: 15 * time.Second,
			// A redirect would carry the bearer token to whatever host the upstream
			// names; the validation target is fixed, so refuse to follow.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Validate implements domain.TokenValidator.
func (v *Validator) Validate(ctx context.Context, token string) (domain.ValidationResult, error) {
	body := map[string]any{
		"model":    "claude-haiku-4-5",
		"system":   []map[string]string{{"type": "text", "text": domain.ClaudeCodeIdentity}},
		"messages": []map[string]string{{"role": "user", "content": "ping"}},
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.baseURL+"/messages/count_tokens", bytes.NewReader(raw))
	if err != nil {
		return domain.ValidationResult{}, err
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
		return domain.ValidationResult{}, fmt.Errorf("validation request failed: %w", err)
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, 4096)
	respBody, _ := io.ReadAll(limited)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(respBody, &envelope)
		msg := envelope.Error.Message
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return domain.ValidationResult{}, fmt.Errorf("HTTP %d %s", resp.StatusCode, msg)
	}
	res := domain.ValidationResult{}
	if org := strings.TrimSpace(resp.Header.Get("anthropic-organization-id")); org != "" {
		sum := sha256.Sum256([]byte(org))
		res.AccountFingerprint = hex.EncodeToString(sum[:16])
	}
	return res, nil
}
