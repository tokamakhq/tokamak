package model

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"

	"tokamak/contract/utils/platformerrors"
)

// Web search providers serve POST /v1/web_search and POST /v1/web_fetch
// (handlers/websearch). They are ordinary provider rows in the
// ProviderCategoryWebSearch category: base URL and API key are stored as for
// any provider, and everything else an operator sets in the console lives in
// the provider's metadata under the keys below. Nothing about them is read
// from the environment.
const (
	ProviderCategoryWebSearch ProviderCategory = "web_search"

	ProviderSerper         ProviderKind = "serper"
	ProviderExa            ProviderKind = "exa"
	ProviderDeepSeekSearch ProviderKind = "deepseek_search"
)

// Metadata keys of a web search provider. Every value is a string, as for all
// provider metadata.
const (
	MetadataWebSearchSupportsSearch   = "web_search_supports_search"
	MetadataWebSearchSupportsFetch    = "web_search_supports_fetch"
	MetadataWebSearchMode             = "web_search_mode"
	MetadataWebSearchPricePer1KSearch = "web_search_price_per_1k_searches"
	MetadataWebSearchPricePer1KFetch  = "web_search_price_per_1k_fetches"
	MetadataWebSearchDefaultSearch    = "web_search_default_search"
	MetadataWebSearchDefaultFetch     = "web_search_default_fetch"
	MetadataWebSearchMaxResults       = "web_search_max_results"
	MetadataWebSearchMaxFetchChars    = "web_search_max_fetch_characters"
)

// Bounds of the per-provider limits.
const (
	WebSearchMaxResultsLimit   = 50
	WebSearchDefaultMaxResults = 10
	WebFetchMinCharacters      = 1000
	WebFetchMaxCharactersLimit = 1000000
	WebFetchDefaultCharacters  = 100000
)

// ExaSearchModes are the Exa search types an operator may pick. The mode is
// part of the provider, not of the request, because it sets the price.
var ExaSearchModes = []string{"auto", "lite", "deep-lite", "deep"}

// WebSearchKinds are the provider kinds that serve web search, each with the
// base URL the console prefills.
var WebSearchKinds = map[ProviderKind]string{
	ProviderSerper:         "https://google.serper.dev",
	ProviderExa:            "https://api.exa.ai",
	ProviderDeepSeekSearch: "https://api.deepseek.com",
}

// IsWebSearchKind reports whether kind is served by a web search adapter.
func IsWebSearchKind(kind ProviderKind) bool {
	_, ok := WebSearchKinds[kind]
	return ok
}

// WebCapability is one of the two things a web search provider can do.
type WebCapability string

const (
	WebCapabilitySearch WebCapability = "search"
	WebCapabilityFetch  WebCapability = "fetch"
)

// WebSearchSettings is a web search provider's metadata, parsed and checked.
type WebSearchSettings struct {
	SupportsSearch bool
	SupportsFetch  bool
	// Mode is the Exa search type; empty for the other kinds.
	Mode string
	// PricePerSearch and PricePerFetch are the price of ONE successful call in
	// micro-USD. Nil means the capability is not priced (it is not supported).
	PricePerSearch *MicroUSD
	PricePerFetch  *MicroUSD
	DefaultSearch  bool
	DefaultFetch   bool
	MaxResults     int
	MaxFetchChars  int
}

// Supports reports whether the provider offers capability.
func (s WebSearchSettings) Supports(capability WebCapability) bool {
	if capability == WebCapabilityFetch {
		return s.SupportsFetch
	}
	return s.SupportsSearch
}

// IsDefault reports whether the provider answers capability calls that name
// no provider.
func (s WebSearchSettings) IsDefault(capability WebCapability) bool {
	if capability == WebCapabilityFetch {
		return s.DefaultFetch
	}
	return s.DefaultSearch
}

// PriceLines is the catalog the credit gate prices one call of capability
// against: per_web_search for a search, per_request for a fetch. Nil when the
// capability carries no price.
func (s WebSearchSettings) PriceLines(capability WebCapability) []PriceLine {
	if capability == WebCapabilityFetch {
		if s.PricePerFetch == nil {
			return nil
		}
		return []PriceLine{{Unit: PerRequest, Amount: *s.PricePerFetch, Currency: "USD"}}
	}
	if s.PricePerSearch == nil {
		return nil
	}
	return []PriceLine{{Unit: PerWebSearch, Amount: *s.PricePerSearch, Currency: "USD"}}
}

// ParseWebSearchSettings reads and validates a web search provider's
// metadata. The error names the offending key and never echoes a value that
// could be a secret (none of these can be, but the habit is cheap).
func ParseWebSearchSettings(kind ProviderKind, metadata map[string]string) (WebSearchSettings, error) {
	get := func(key string) string { return strings.TrimSpace(metadata[key]) }
	s := WebSearchSettings{MaxResults: WebSearchDefaultMaxResults, MaxFetchChars: WebFetchDefaultCharacters}

	var err error
	if s.SupportsSearch, err = parseFlag(get(MetadataWebSearchSupportsSearch), true); err != nil {
		return s, fmt.Errorf("%s must be true or false", MetadataWebSearchSupportsSearch)
	}
	// Serper's page fetch has no public reference; it is off until an
	// operator turns it on.
	if s.SupportsFetch, err = parseFlag(get(MetadataWebSearchSupportsFetch), kind != ProviderSerper); err != nil {
		return s, fmt.Errorf("%s must be true or false", MetadataWebSearchSupportsFetch)
	}
	if !s.SupportsSearch && !s.SupportsFetch {
		return s, fmt.Errorf("a web search provider must support search, fetch, or both")
	}
	if s.DefaultSearch, err = parseFlag(get(MetadataWebSearchDefaultSearch), false); err != nil {
		return s, fmt.Errorf("%s must be true or false", MetadataWebSearchDefaultSearch)
	}
	if s.DefaultFetch, err = parseFlag(get(MetadataWebSearchDefaultFetch), false); err != nil {
		return s, fmt.Errorf("%s must be true or false", MetadataWebSearchDefaultFetch)
	}
	if s.DefaultSearch && !s.SupportsSearch {
		return s, fmt.Errorf("the default search provider must support search")
	}
	if s.DefaultFetch && !s.SupportsFetch {
		return s, fmt.Errorf("the default fetch provider must support fetch")
	}

	mode := get(MetadataWebSearchMode)
	if kind == ProviderExa {
		if mode == "" {
			mode = "auto"
		}
		if !containsString(ExaSearchModes, mode) {
			return s, fmt.Errorf("%s must be one of %s", MetadataWebSearchMode, strings.Join(ExaSearchModes, ", "))
		}
		s.Mode = mode
	} else if mode != "" {
		return s, fmt.Errorf("%s applies to Exa providers only", MetadataWebSearchMode)
	}

	if s.SupportsSearch {
		price, err := parsePricePer1K(get(MetadataWebSearchPricePer1KSearch))
		if err != nil {
			return s, fmt.Errorf("%s: %w", MetadataWebSearchPricePer1KSearch, err)
		}
		s.PricePerSearch = &price
	}
	if s.SupportsFetch {
		price, err := parsePricePer1K(get(MetadataWebSearchPricePer1KFetch))
		if err != nil {
			return s, fmt.Errorf("%s: %w", MetadataWebSearchPricePer1KFetch, err)
		}
		s.PricePerFetch = &price
	}

	if v := get(MetadataWebSearchMaxResults); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > WebSearchMaxResultsLimit {
			return s, fmt.Errorf("%s must be a whole number from 1 to %d", MetadataWebSearchMaxResults, WebSearchMaxResultsLimit)
		}
		s.MaxResults = n
	}
	// Exa bills every result above ten on top of the search price, which the
	// single per-search price cannot express; above ten the price would be a
	// guess.
	if kind == ProviderExa && s.MaxResults > 10 {
		return s, fmt.Errorf("%s must be at most 10 for Exa, which bills extra above ten results", MetadataWebSearchMaxResults)
	}
	if v := get(MetadataWebSearchMaxFetchChars); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < WebFetchMinCharacters || n > WebFetchMaxCharactersLimit {
			return s, fmt.Errorf("%s must be a whole number from %d to %d", MetadataWebSearchMaxFetchChars, WebFetchMinCharacters, WebFetchMaxCharactersLimit)
		}
		s.MaxFetchChars = n
	}
	return s, nil
}

func parseFlag(v string, def bool) (bool, error) {
	if v == "" {
		return def, nil
	}
	return strconv.ParseBool(v)
}

// microPerUnitPer1K is how many micro-USD one call costs per USD of the
// per-thousand price: $1 per 1,000 calls is $0.001 a call, 1,000 micro-USD.
var microPerUnitPer1K = decimal.NewFromInt(1000)

// parsePricePer1K turns a USD-per-1,000-calls decimal into the micro-USD price
// of one call. It must be exact: a price that is not a whole number of
// micro-USD per call is refused rather than rounded.
func parsePricePer1K(v string) (MicroUSD, error) {
	if v == "" {
		return 0, fmt.Errorf("a price per 1,000 calls is required (0 for free)")
	}
	d, err := decimal.NewFromString(v)
	if err != nil {
		return 0, fmt.Errorf("must be a decimal number of USD")
	}
	if d.IsNegative() {
		return 0, fmt.Errorf("must not be negative")
	}
	micro := d.Mul(microPerUnitPer1K)
	if !micro.Equal(micro.Truncate(0)) {
		return 0, fmt.Errorf("must have at most 3 decimal places (one call is priced in whole micro-USD)")
	}
	if micro.GreaterThan(decimal.NewFromInt(1_000_000_000)) {
		return 0, fmt.Errorf("is too large")
	}
	return MicroUSD(micro.IntPart()), nil
}

// validateWebSearchProvider holds a provider's kind, category and metadata to
// the web search rules: a web search kind is always in the web search
// category, and a web search provider's settings must parse.
func validateWebSearchProvider(ctx context.Context, p *Provider) error {
	webKind := IsWebSearchKind(p.Kind)
	webCategory := p.Category == ProviderCategoryWebSearch
	if !webKind && !webCategory {
		return nil
	}
	if webKind != webCategory {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"web search providers use the web_search category with type serper, exa or deepseek_search", nil, "b1e0c5a2-6f4d-4b7e-9a31-0d8f2c7e5a14")
	}
	if _, err := ParseWebSearchSettings(p.Kind, p.Metadata); err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"invalid web search settings: "+err.Error(), nil, "4c8d2e6f-1a3b-4f5c-8e7d-9b0a1c2d3e4f")
	}
	return nil
}

// clearOtherWebSearchDefaults keeps each default flag on one provider: when p
// was saved as the default for a capability, every other web search provider
// loses that flag. Two defaults would make an unnamed call's provider (and so
// its price) depend on row order.
func (s *ProviderService) clearOtherWebSearchDefaults(ctx context.Context, p *Provider) error {
	if p.Category != ProviderCategoryWebSearch {
		return nil
	}
	settings, err := ParseWebSearchSettings(p.Kind, p.Metadata)
	if err != nil || (!settings.DefaultSearch && !settings.DefaultFetch) {
		return nil
	}
	category := ProviderCategoryWebSearch
	others, err := s.providerRepo.FindByFilter(ctx, ProviderFilter{Category: &category}, nil)
	if err != nil {
		return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to list web search providers")
	}
	for _, other := range others {
		if other == nil || other.ID == p.ID || other.Metadata == nil {
			continue
		}
		changed := false
		if settings.DefaultSearch && other.Metadata[MetadataWebSearchDefaultSearch] != "" {
			delete(other.Metadata, MetadataWebSearchDefaultSearch)
			changed = true
		}
		if settings.DefaultFetch && other.Metadata[MetadataWebSearchDefaultFetch] != "" {
			delete(other.Metadata, MetadataWebSearchDefaultFetch)
			changed = true
		}
		if !changed {
			continue
		}
		if err := s.providerRepo.Update(ctx, other); err != nil {
			return platformerrors.AsError(ctx, platformerrors.LayerDomain, err, "failed to clear the previous web search default")
		}
	}
	return nil
}
