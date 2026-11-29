package corecompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

var ErrUnauthorized = errors.New("core compatibility upstream unauthorized")

type Client struct {
	baseURL string
	client  *http.Client
}

func NewClient(coreURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(coreURL, "/"),
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *Client) GetJSON(ctx context.Context, headers http.Header, path string, out any) error {
	if c == nil || c.baseURL == "" {
		return fmt.Errorf("auth core compatibility url is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	copyCallerCredentialHeaders(req.Header, headers)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return ErrUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream %s returned %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return err
	}
	return nil
}

func copyCallerCredentialHeaders(dst, src http.Header) {
	for _, key := range []string{"Authorization", "X-API-Key", "Cookie", "X-Request-ID"} {
		if values, ok := src[key]; ok {
			dst[key] = append([]string(nil), values...)
		}
	}
}
