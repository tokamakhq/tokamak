package model

import (
	"context"
	"strings"
	"testing"
)

func TestParseWebSearchSettings_Defaults(t *testing.T) {
	s, err := ParseWebSearchSettings(ProviderDeepSeekSearch, map[string]string{
		MetadataWebSearchPricePer1KSearch: "0.75",
		MetadataWebSearchPricePer1KFetch:  "0.75",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !s.SupportsSearch || !s.SupportsFetch {
		t.Fatalf("search and fetch should default on for DeepSeek: %+v", s)
	}
	if s.MaxResults != WebSearchDefaultMaxResults || s.MaxFetchChars != WebFetchDefaultCharacters {
		t.Fatalf("limits should take their defaults: %+v", s)
	}
	if s.PricePerSearch == nil || *s.PricePerSearch != 750 {
		t.Fatalf("$0.75 per 1,000 searches is 750 micro-USD a search, got %v", s.PricePerSearch)
	}
	if s.Mode != "" {
		t.Fatalf("only Exa has a mode, got %q", s.Mode)
	}
}

func TestParseWebSearchSettings_SerperFetchOffByDefault(t *testing.T) {
	s, err := ParseWebSearchSettings(ProviderSerper, map[string]string{MetadataWebSearchPricePer1KSearch: "1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.SupportsFetch {
		t.Fatal("Serper fetch must be off until an operator turns it on")
	}
	if s.PricePerFetch != nil {
		t.Fatal("an unsupported capability carries no price")
	}
}

func TestParseWebSearchSettings_ExaMode(t *testing.T) {
	s, err := ParseWebSearchSettings(ProviderExa, map[string]string{
		MetadataWebSearchPricePer1KSearch: "7",
		MetadataWebSearchPricePer1KFetch:  "1",
	})
	if err != nil || s.Mode != "auto" {
		t.Fatalf("Exa defaults to auto: %+v %v", s, err)
	}
	s, err = ParseWebSearchSettings(ProviderExa, map[string]string{
		MetadataWebSearchMode:             "deep",
		MetadataWebSearchPricePer1KSearch: "12",
		MetadataWebSearchSupportsFetch:    "false",
	})
	if err != nil || s.Mode != "deep" {
		t.Fatalf("deep should be accepted: %+v %v", s, err)
	}
}

func TestParseWebSearchSettings_Refusals(t *testing.T) {
	cases := []struct {
		name string
		kind ProviderKind
		meta map[string]string
		want string
	}{
		{"missing search price", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchPricePer1KFetch: "1"}, MetadataWebSearchPricePer1KSearch},
		{"negative price", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchPricePer1KSearch: "-1", MetadataWebSearchPricePer1KFetch: "1"}, "negative"},
		{"too precise", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchPricePer1KSearch: "0.7505", MetadataWebSearchPricePer1KFetch: "1"}, "3 decimal places"},
		{"not a number", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchPricePer1KSearch: "cheap", MetadataWebSearchPricePer1KFetch: "1"}, "decimal"},
		{"neither capability", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchSupportsSearch: "false", MetadataWebSearchSupportsFetch: "false"}, "search, fetch, or both"},
		{"bad flag", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchSupportsSearch: "maybe"}, MetadataWebSearchSupportsSearch},
		{"default without support", ProviderSerper, map[string]string{MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchDefaultFetch: "true"}, "default fetch provider"},
		{"mode on non-Exa", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchMode: "deep", MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}, "Exa providers only"},
		{"unknown Exa mode", ProviderExa, map[string]string{MetadataWebSearchMode: "turbo", MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}, MetadataWebSearchMode},
		{"max results too high", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchMaxResults: "51", MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}, MetadataWebSearchMaxResults},
		{"Exa above ten", ProviderExa, map[string]string{MetadataWebSearchMaxResults: "11", MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}, "at most 10 for Exa"},
		{"fetch size too small", ProviderDeepSeekSearch, map[string]string{MetadataWebSearchMaxFetchChars: "10", MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}, MetadataWebSearchMaxFetchChars},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseWebSearchSettings(tc.kind, tc.meta)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestWebSearchSettings_PriceLines(t *testing.T) {
	s, err := ParseWebSearchSettings(ProviderDeepSeekSearch, map[string]string{
		MetadataWebSearchPricePer1KSearch: "0.75",
		MetadataWebSearchPricePer1KFetch:  "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	search := s.PriceLines(WebCapabilitySearch)
	if len(search) != 1 || search[0].Unit != PerWebSearch || search[0].Amount != 750 {
		t.Fatalf("search is priced per_web_search: %+v", search)
	}
	fetch := s.PriceLines(WebCapabilityFetch)
	if len(fetch) != 1 || fetch[0].Unit != PerRequest || fetch[0].Amount != 0 {
		t.Fatalf("a free fetch is an explicit zero per_request line: %+v", fetch)
	}
}

func TestValidateWebSearchProvider(t *testing.T) {
	ctx := context.Background()
	valid := map[string]string{MetadataWebSearchPricePer1KSearch: "1", MetadataWebSearchPricePer1KFetch: "1"}
	if err := validateWebSearchProvider(ctx, &Provider{Kind: ProviderExa, Category: ProviderCategoryWebSearch, Metadata: valid}); err != nil {
		t.Fatalf("a valid Exa provider was refused: %v", err)
	}
	if err := validateWebSearchProvider(ctx, &Provider{Kind: ProviderExa, Category: ProviderCategoryLLM, Metadata: valid}); err == nil {
		t.Fatal("a web search kind outside the web_search category must be refused")
	}
	if err := validateWebSearchProvider(ctx, &Provider{Kind: ProviderOpenAI, Category: ProviderCategoryWebSearch, Metadata: valid}); err == nil {
		t.Fatal("an LLM kind in the web_search category must be refused")
	}
	if err := validateWebSearchProvider(ctx, &Provider{Kind: ProviderOpenAI, Category: ProviderCategoryLLM}); err != nil {
		t.Fatalf("an ordinary LLM provider is not this check's business: %v", err)
	}
}

func TestProviderKindFromVendor_WebSearch(t *testing.T) {
	for vendor, want := range map[string]ProviderKind{
		"serper": ProviderSerper, "exa": ProviderExa, "deepseek_search": ProviderDeepSeekSearch, "deepseek": ProviderCustom,
	} {
		if got := ProviderKindFromVendor(vendor); got != want {
			t.Errorf("vendor %q: got %q want %q", vendor, got, want)
		}
	}
	if got := defaultProviderCategory("", ProviderExa); got != ProviderCategoryWebSearch {
		t.Fatalf("a web search kind defaults to the web_search category, got %q", got)
	}
}
