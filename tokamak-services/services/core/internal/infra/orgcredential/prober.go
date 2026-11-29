// Package orgcredential holds the infrastructure behind domain/orgcredential:
// the side-effect-free HTTP probe that tests an organization's provider key.
package orgcredential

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

	domain "tokamak/core/internal/domain/orgcredential"
)

// anthropicVersion is the API version the probe speaks; the request path
// forwards whatever the caller sent.
const anthropicVersion = "2023-06-01"

// Prober implements domain/orgcredential.Prober over HTTP.
//
// Every call it makes is free and generates nothing: GET /models to list, and
// for Anthropic POST /messages/count_tokens (which counts, it does not
// complete) or for OpenAI GET /models/{id} to prove one model is reachable.
// Nothing it does reaches token_usage. It never follows a redirect, so a key
// cannot be walked to another host.
type Prober struct {
	client *http.Client
}

// NewProber builds the prober with a bounded timeout.
func NewProber() *Prober {
	return &Prober{client: &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

var _ domain.Prober = (*Prober)(nil)

func authorize(req *http.Request, kind, secret string) {
	switch kind {
	case domain.KindAnthropic:
		req.Header.Set("X-Api-Key", secret)
		req.Header.Set("Anthropic-Version", anthropicVersion)
	default:
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	req.Header.Set("Accept", "application/json")
}

// ListModels implements domain.Prober.
func (p *Prober) ListModels(ctx context.Context, ep domain.Endpoint, secret string) domain.ProbeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(ep.BaseURL, "/")+"/models?limit=1000", nil)
	if err != nil {
		return domain.ProbeResult{Reason: "could not build the probe request"}
	}
	authorize(req, ep.Kind, secret)
	start := time.Now()
	resp, err := p.client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return domain.ProbeResult{LatencyMS: latency, Reason: transportReason(err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out := domain.ProbeResult{Status: resp.StatusCode, LatencyMS: latency}
	if resp.StatusCode != http.StatusOK {
		out.Reason = fmt.Sprintf("%d %s", resp.StatusCode, errorMessage(body))
		return out
	}
	var listing struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		out.Reason = "the provider's model listing could not be read"
		return out
	}
	for _, m := range listing.Data {
		out.Listed = append(out.Listed, m.ID)
	}
	for _, m := range listing.Models {
		out.Listed = append(out.Listed, strings.TrimPrefix(m.Name, "models/"))
	}
	out.OK = true
	out.AccountLabel = firstHeader(resp.Header, "Anthropic-Organization-Id", "Openai-Organization", "X-Account-Label")
	return out
}

// CheckModel implements domain.Prober.
func (p *Prober) CheckModel(ctx context.Context, ep domain.Endpoint, secret, upstream string) (string, string) {
	var req *http.Request
	var err error
	base := strings.TrimRight(ep.BaseURL, "/")
	switch ep.Kind {
	case domain.KindAnthropic:
		payload, _ := json.Marshal(map[string]any{
			"model":    upstream,
			"messages": []map[string]string{{"role": "user", "content": "ping"}},
		})
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/messages/count_tokens", bytes.NewReader(payload))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	default:
		// The id is owner-supplied: escaped, it can only ever name a model.
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/models/"+url.PathEscape(upstream), nil)
	}
	if err != nil {
		return domain.AccessUnknown, "could not build the check"
	}
	authorize(req, ep.Kind, secret)
	resp, err := p.client.Do(req)
	if err != nil {
		return domain.AccessUnknown, transportReason(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK:
		return domain.AccessVerified, ""
	case http.StatusForbidden, http.StatusNotFound:
		return domain.AccessDenied, fmt.Sprintf("%d %s", resp.StatusCode, errorMessage(body))
	default:
		return domain.AccessUnknown, fmt.Sprintf("%d %s", resp.StatusCode, errorMessage(body))
	}
}

func firstHeader(h http.Header, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(h.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

// errorMessage is the provider's own short reason, never more than a line.
func errorMessage(body []byte) string {
	var env struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil {
		for _, v := range []string{env.Error.Type, env.Error.Code} {
			if v != "" && v != "error" {
				return v
			}
		}
		if env.Error.Message != "" {
			return truncate(env.Error.Message, 120)
		}
	}
	return "error"
}

func transportReason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "the provider did not answer in time"
	}
	return "the provider could not be reached"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
