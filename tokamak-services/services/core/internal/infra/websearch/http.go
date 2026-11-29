// Package websearch holds one adapter per web search provider kind (Serper,
// Exa, DeepSeek) behind domain/websearch.Client, and the DNS half of the fetch
// URL check.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	domainmodel "tokamak/core/internal/domain/model"
	domain "tokamak/core/internal/domain/websearch"
)

const (
	// searchTimeout and fetchTimeout bound one provider call. A live crawl
	// is slower than a search.
	searchTimeout = 30 * time.Second
	fetchTimeout  = 60 * time.Second
	// maxResponseBytes bounds what is read from a provider.
	maxResponseBytes = 16 << 20
)

// Registry maps provider kinds to adapters.
type Registry struct {
	clients map[domainmodel.ProviderKind]domain.Client
}

// NewRegistry builds the three adapters on one HTTP client.
func NewRegistry() *Registry {
	h := &http.Client{}
	return &Registry{clients: map[domainmodel.ProviderKind]domain.Client{
		domainmodel.ProviderSerper:         &Serper{http: h},
		domainmodel.ProviderExa:            &Exa{http: h},
		domainmodel.ProviderDeepSeekSearch: &DeepSeek{http: h},
	}}
}

// ClientFor implements domain.Clients.
func (r *Registry) ClientFor(kind domainmodel.ProviderKind) (domain.Client, bool) {
	c, ok := r.clients[kind]
	return c, ok
}

// postJSON sends body to url and returns the status and the response bytes.
// A transport failure is an upstream error; the status is the caller's to
// classify.
func postJSON(ctx context.Context, client *http.Client, timeout time.Duration, url string, headers map[string]string, body any) (int, []byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, domain.Errorf(domain.KindUpstream, 0, "could not encode the provider request")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, domain.Errorf(domain.KindUpstream, 0, "the provider URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, nil, domain.Errorf(domain.KindUpstream, 0, "the provider did not answer within %s", timeout)
		}
		return 0, nil, domain.Errorf(domain.KindUpstream, 0, "the provider could not be reached")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, domain.Errorf(domain.KindUpstream, resp.StatusCode, "the provider's answer could not be read")
	}
	if len(raw) > maxResponseBytes {
		return resp.StatusCode, nil, domain.Errorf(domain.KindUpstream, resp.StatusCode, "the provider's answer is too large")
	}
	return resp.StatusCode, raw, nil
}

// providerMessage pulls a human message out of a provider error body, in the
// shapes the three providers use: {"error":{"message"}}, {"error":"..."} and
// {"message":"..."}. It is bounded and never includes the request.
func providerMessage(raw []byte) string {
	var shapes struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	msg := ""
	if json.Unmarshal(raw, &shapes) == nil {
		var nested struct {
			Message string `json:"message"`
		}
		var flat string
		switch {
		case len(shapes.Error) > 0 && json.Unmarshal(shapes.Error, &nested) == nil && nested.Message != "":
			msg = nested.Message
		case len(shapes.Error) > 0 && json.Unmarshal(shapes.Error, &flat) == nil && flat != "":
			msg = flat
		default:
			msg = shapes.Message
		}
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "no message"
	}
	return truncateRunes(msg, 300)
}

// classifyStatus turns a non-2xx provider answer into a domain error. fetch
// says whether the call was a page fetch, where a 403/404/422 is about the
// page rather than about us.
func classifyStatus(status int, raw []byte, fetch bool) *domain.Error {
	msg := providerMessage(raw)
	switch {
	case status == http.StatusTooManyRequests:
		return domain.Errorf(domain.KindRateLimited, status, "the provider is rate limiting: %s", msg)
	case fetch && (status == http.StatusNotFound || status == http.StatusForbidden || status == http.StatusUnprocessableEntity):
		return domain.Errorf(domain.KindFetchFailed, status, "the page could not be fetched: %s", msg)
	case status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden:
		return domain.Errorf(domain.KindUpstream, status, "the provider refused Tokamak's credentials or balance: %s", msg)
	case status == http.StatusBadRequest:
		return domain.Errorf(domain.KindInvalidRequest, status, "the provider refused the request: %s", msg)
	default:
		return domain.Errorf(domain.KindUpstream, status, "the provider failed: %s", msg)
	}
}

// truncateRunes cuts s to at most n characters on a rune boundary.
func truncateRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// clip cuts a page to max characters and reports whether it did.
func clip(content string, max int) (string, bool) {
	out := truncateRunes(content, max)
	return out, len(out) < len(content)
}

// options checks provider_options against the keys an adapter accepts.
func options(in map[string]any, allowed ...string) error {
	for k := range in {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			if len(allowed) == 0 {
				return domain.Errorf(domain.KindInvalidRequest, 0, "provider_options.%s is not supported by this provider (it accepts none)", k)
			}
			return domain.Errorf(domain.KindInvalidRequest, 0, "provider_options.%s is not supported by this provider (accepted: %s)", k, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func stringOption(in map[string]any, key string) (string, bool, error) {
	v, ok := in[key]
	if !ok {
		return "", false, nil
	}
	s, isString := v.(string)
	if !isString {
		return "", false, domain.Errorf(domain.KindInvalidRequest, 0, "provider_options.%s must be a string", key)
	}
	return s, true, nil
}

// siteOperators renders include/exclude domains as search operators, for the
// providers that take them inside the query (Serper, DeepSeek).
func siteOperators(include, exclude []string) string {
	var b strings.Builder
	for i, d := range include {
		if i == 0 {
			b.WriteString(" (")
		} else {
			b.WriteString(" OR ")
		}
		b.WriteString("site:" + d)
		if i == len(include)-1 {
			b.WriteString(")")
		}
	}
	for _, d := range exclude {
		b.WriteString(" -site:" + d)
	}
	return b.String()
}

func decode(raw []byte, out any, provider string) error {
	if err := json.Unmarshal(raw, out); err != nil {
		return domain.Errorf(domain.KindUpstream, 0, "%s answered with a body Tokamak could not read", provider)
	}
	return nil
}

func endpoint(base, path string) string {
	return strings.TrimRight(base, "/") + path
}
