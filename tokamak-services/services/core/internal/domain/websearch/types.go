// Package websearch serves POST /v1/web_search and POST /v1/web_fetch: one
// Tokamak request shape, answered by whichever web search provider (Serper,
// Exa, DeepSeek) the caller names or the console marks as the default.
//
// These are standalone API calls a client makes on purpose. Nothing here
// touches a model request: Anthropic's web_search / web_fetch server tools on
// /v1/messages are still forwarded to the provider as declared, and Tokamak
// runs no tool loop of its own (docs/plans/web-search-fetch.md §2).
//
// The domain owns the request and response shapes, provider selection and
// the URL rules; infra/websearch owns one adapter per provider kind.
package websearch

import (
	"context"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

// SearchRequest is a search after validation, in the provider-neutral shape.
type SearchRequest struct {
	Query           string
	MaxResults      int
	IncludeDomains  []string
	ExcludeDomains  []string
	PublishedAfter  *time.Time
	PublishedBefore *time.Time
	IncludeContent  bool
	// ProviderOptions is passed to the one adapter that serves the call; each
	// adapter refuses keys it does not know.
	ProviderOptions map[string]any
	// Mode is the provider's configured search mode (Exa's type). It is set
	// from the provider's settings, never from the caller, because it sets the
	// price.
	Mode string
}

// Result is one search hit.
type Result struct {
	Title       string     `json:"title"`
	URL         string     `json:"url"`
	Snippet     string     `json:"snippet"`
	Content     *string    `json:"content"`
	PublishedAt *time.Time `json:"published_at"`
	SiteName    string     `json:"site_name,omitempty"`
}

// SearchResponse is what an adapter found.
type SearchResponse struct {
	Results []Result
}

// FetchRequest is a fetch after validation.
type FetchRequest struct {
	URL           string
	MaxCharacters int
}

// FetchResponse is one fetched page, as Markdown or plain text.
type FetchResponse struct {
	URL       string
	Title     string
	Content   string
	Truncated bool
}

// Endpoint is where and how to reach one configured provider.
type Endpoint struct {
	Kind    domainmodel.ProviderKind
	BaseURL string
	APIKey  string
}

// Client is one provider kind's adapter.
type Client interface {
	Search(ctx context.Context, ep Endpoint, req SearchRequest) (*SearchResponse, error)
	Fetch(ctx context.Context, ep Endpoint, req FetchRequest) (*FetchResponse, error)
}

// Clients finds the adapter of a provider kind.
type Clients interface {
	ClientFor(kind domainmodel.ProviderKind) (Client, bool)
}

// HostGuard decides whether a fetch may name a host: it refuses hosts that
// resolve to private, loopback, link-local or otherwise internal addresses.
// The provider does the fetching, but a fetch must not become a way to probe
// internal names through it.
type HostGuard interface {
	CheckHost(ctx context.Context, host string) error
}
