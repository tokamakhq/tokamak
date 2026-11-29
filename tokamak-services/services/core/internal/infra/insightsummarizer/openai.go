// Package insightsummarizer is the one model call Insights summaries make: a
// non-streaming chat completion. Routed (catalog.go) is the production
// Generator: it calls the internal model a platform administrator chose for
// the organization in the console, through core's own catalog → provider
// routing and the same upstream forward as the public routes, speaking the
// provider's dialect (dialect.go: Anthropic Messages for `anthropic`
// providers, OpenAI chat completions otherwise). Client (this file) is the
// legacy external-endpoint path, kept for deployments that set
// TOKAMAK_INSIGHTS_SUMMARY_{BASE_URL,API_KEY,MODEL} to point the summaries of
// organizations without a chosen model at a separate OpenAI-compatible
// service.
package insightsummarizer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	http    *http.Client
	baseURL string
	apiKey  string
	model   string
}

// New returns nil when the configuration is incomplete: a missing base URL,
// key or model means "summaries off", never a half-configured client.
func New(baseURL, apiKey, model string, timeout time.Duration) *Client {
	baseURL, apiKey, model = strings.TrimRight(strings.TrimSpace(baseURL), "/"), strings.TrimSpace(apiKey), strings.TrimSpace(model)
	if baseURL == "" || apiKey == "" || model == "" {
		return nil
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &Client{http: &http.Client{Timeout: timeout}, baseURL: baseURL, apiKey: apiKey, model: model}
}

func (c *Client) Model() string { return c.model }

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Stream      bool          `json:"stream"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Complete sends one system + user exchange and returns the assistant text.
func (c *Client) Complete(ctx context.Context, system, user string) (string, error) {
	body, err := json.Marshal(newChatRequest(c.model, system, user))
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("X-Tokamak-Workload-Class", "insights-summary")
	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return parseChatResponse(raw, res.StatusCode)
}

// newChatRequest is the one request shape both generators send: low
// temperature, bounded output, never streamed.
func newChatRequest(model, system, user string) chatRequest {
	return chatRequest{Model: model, Temperature: 0.2, MaxTokens: summaryMaxTokens, Messages: []chatMessage{{Role: "system", Content: system}, {Role: "user", Content: user}}}
}

// parseChatResponse reads an OpenAI-compatible chat completion body and
// returns the assistant text, turning an error status or an empty answer
// into an error the caller can log.
func parseChatResponse(raw []byte, status int) (string, error) {
	var out chatResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		if status >= 300 {
			return "", fmt.Errorf("summary model answered HTTP %d", status)
		}
		return "", fmt.Errorf("summary model answered non-JSON: %w", err)
	}
	if status >= 300 {
		msg := ""
		if out.Error != nil {
			msg = ": " + out.Error.Message
		}
		return "", fmt.Errorf("summary model answered HTTP %d%s", status, msg)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("summary model returned no content")
	}
	return out.Choices[0].Message.Content, nil
}
