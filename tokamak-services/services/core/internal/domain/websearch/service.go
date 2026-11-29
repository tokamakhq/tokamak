package websearch

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/rs/zerolog/log"

	domainmodel "tokamak/core/internal/domain/model"
)

// ProviderSource lists the active web search providers and resolves their
// keys. domainmodel.ProviderService implements it.
type ProviderSource interface {
	FindAllActiveProvidersByCategory(ctx context.Context, category domainmodel.ProviderCategory) ([]*domainmodel.Provider, error)
	DecryptProviderAPIKey(ctx context.Context, p *domainmodel.Provider) (string, error)
}

// Service selects the provider for a call.
type Service struct {
	providers ProviderSource
	clients   Clients
}

// NewService is the DI constructor.
func NewService(providers ProviderSource, clients Clients) *Service {
	return &Service{providers: providers, clients: clients}
}

// Selected is the provider one call goes to, with everything the call needs.
type Selected struct {
	Provider *domainmodel.Provider
	Settings domainmodel.WebSearchSettings
	Endpoint Endpoint
	Client   Client
}

// PublicName is what the response's `provider` field says: the provider's
// public id, which is also what a caller passes to choose it.
func (s *Selected) PublicName() string { return s.Provider.PublicID }

// ModelKey is the usage and billing key of a call: the engine and what was
// done, e.g. "exa/web_search". It is not a catalog model.
func (s *Selected) ModelKey(capability domainmodel.WebCapability) string {
	return KindSlug(s.Provider.Kind) + "/web_" + string(capability)
}

// KindSlug is the short engine name of a provider kind, which a caller may
// also pass as `provider` when exactly one such provider exists.
func KindSlug(kind domainmodel.ProviderKind) string {
	if kind == domainmodel.ProviderDeepSeekSearch {
		return "deepseek"
	}
	return string(kind)
}

// Select picks the provider for capability. name is the caller's `provider`
// field: empty takes the default; otherwise a provider public id, or an engine
// name (serper, exa, deepseek) when exactly one active provider of that
// engine supports the capability. There is no fallback: a named provider that
// cannot serve the call is an error, never a silent switch to another.
func (s *Service) Select(ctx context.Context, capability domainmodel.WebCapability, name string) (*Selected, error) {
	providers, err := s.providers.FindAllActiveProvidersByCategory(ctx, domainmodel.ProviderCategoryWebSearch)
	if err != nil {
		return nil, fmt.Errorf("list web search providers: %w", err)
	}
	type candidate struct {
		p *domainmodel.Provider
		s domainmodel.WebSearchSettings
	}
	var usable []candidate
	for _, p := range providers {
		if p == nil || !p.Active || !domainmodel.IsWebSearchKind(p.Kind) {
			continue
		}
		settings, err := domainmodel.ParseWebSearchSettings(p.Kind, p.Metadata)
		if err != nil {
			// Saved settings are validated, so this is a row edited outside the
			// console. It cannot be priced, so it is never served.
			log.Warn().Err(err).Str("provider", p.PublicID).Msg("[websearch] skipping a provider whose settings do not parse")
			continue
		}
		if !settings.Supports(capability) {
			continue
		}
		usable = append(usable, candidate{p: p, s: settings})
	}

	name = strings.TrimSpace(name)
	var pick *candidate
	switch name {
	case "":
		for i := range usable {
			if usable[i].s.IsDefault(capability) {
				pick = &usable[i]
				break
			}
		}
		if pick == nil {
			return nil, ErrUnavailable
		}
	default:
		for i := range usable {
			if usable[i].p.PublicID == name {
				pick = &usable[i]
				break
			}
		}
		if pick == nil {
			var matches []int
			lower := strings.ToLower(name)
			for i := range usable {
				if KindSlug(usable[i].p.Kind) == lower || string(usable[i].p.Kind) == lower {
					matches = append(matches, i)
				}
			}
			switch len(matches) {
			case 0:
				return nil, &ProviderError{Message: fmt.Sprintf(
					"provider %q is not an active web search provider that supports %s", name, capability)}
			case 1:
				pick = &usable[matches[0]]
			default:
				ids := make([]string, 0, len(matches))
				for _, i := range matches {
					ids = append(ids, usable[i].p.PublicID)
				}
				sort.Strings(ids)
				return nil, &ProviderError{Message: fmt.Sprintf(
					"provider %q matches more than one web search provider; name one by id: %s", name, strings.Join(ids, ", "))}
			}
		}
	}

	client, ok := s.clients.ClientFor(pick.p.Kind)
	if !ok {
		return nil, fmt.Errorf("no web search adapter for provider kind %q", pick.p.Kind)
	}
	key, err := s.providers.DecryptProviderAPIKey(ctx, pick.p)
	if err != nil {
		return nil, fmt.Errorf("resolve the web search provider's key: %w", err)
	}
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("web search provider %s has no API key", pick.p.PublicID)
	}
	return &Selected{
		Provider: pick.p,
		Settings: pick.s,
		Endpoint: Endpoint{Kind: pick.p.Kind, BaseURL: strings.TrimRight(pick.p.BaseURL, "/"), APIKey: key},
		Client:   client,
	}, nil
}
