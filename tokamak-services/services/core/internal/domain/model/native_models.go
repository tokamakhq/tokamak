package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/shopspring/decimal"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/claudepool"
	"tokamak/core/internal/utils/httpclients/chat"
)

const NativeModelsMetadata = "claude_native_models"

// NativeModelsConfig is platform-admin provider configuration. OrganizationID
// selects the shared discovery pool only; inference still uses the caller's org.
type NativeModelsConfig struct {
	OrganizationID uint   `json:"organization_id"`
	PricingURL     string `json:"pricing_url"`
}

func NativeModelsEnabled(p *Provider) bool {
	return p != nil && p.Kind == ProviderAnthropic && p.Metadata != nil && p.Metadata[NativeModelsMetadata] != ""
}

func ParseNativeModelsConfig(p *Provider) (NativeModelsConfig, error) {
	var cfg NativeModelsConfig
	if !NativeModelsEnabled(p) {
		return cfg, fmt.Errorf("native model sync is not configured")
	}
	if err := json.Unmarshal([]byte(p.Metadata[NativeModelsMetadata]), &cfg); err != nil || cfg.OrganizationID == 0 || cfg.PricingURL == "" {
		return cfg, fmt.Errorf("invalid claude_native_models provider metadata")
	}
	return cfg, nil
}

func validateNativeProviderMetadata(ctx context.Context, p *Provider) error {
	if p.Metadata == nil || p.Metadata[NativeModelsMetadata] == "" {
		return nil
	}
	cfg, err := ParseNativeModelsConfig(p)
	u, urlErr := url.Parse(cfg.PricingURL)
	if err != nil || urlErr != nil || u == nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || p.Category != ProviderCategoryLLM {
		return platformerrors.NewError(ctx, platformerrors.LayerDomain, platformerrors.ErrorTypeValidation,
			"claude_native_models requires an Anthropic LLM provider, a discovery organization and a credential-free HTTPS pricing URL", nil, "2e01e56b-4d94-4ec7-9343-2ebd2a0b25fc")
	}
	return nil
}

// NativePriceDocument is an operator-approved, exact-decimal price feed.
// Discovery is not a price source. Missing fields never imply free usage.
type NativePriceDocument struct {
	Version string        `json:"version"`
	Models  []NativePrice `json:"models"`
}

type NativePrice struct {
	ID                  string `json:"id"`
	Input               string `json:"input_usd_per_million"`
	Output              string `json:"output_usd_per_million"`
	CacheRead           string `json:"cache_read_usd_per_million"`
	CacheWrite          string `json:"cache_write_usd_per_million"`
	ContextLength       int    `json:"context_length"`
	MaxCompletionTokens int    `json:"max_completion_tokens"`
}

var nativeModelID = regexp.MustCompile(`^claude-[a-z0-9][a-z0-9._-]{0,180}$`)

func (p NativePrice) pricing() (Pricing, error) {
	out := Pricing{}
	if !nativeModelID.MatchString(p.ID) || p.ContextLength < 0 || p.MaxCompletionTokens < 0 {
		return out, fmt.Errorf("native price entry requires an exact model id and nonnegative limits")
	}
	for _, item := range []struct {
		unit   PriceUnit
		amount string
	}{
		{Per1KPromptTokens, p.Input}, {Per1KCompletionTokens, p.Output},
		{Per1KCacheReadTokens, p.CacheRead}, {Per1KCacheCreationTokens, p.CacheWrite},
	} {
		value, err := decimal.NewFromString(item.amount)
		if err != nil || value.IsNegative() {
			return Pricing{}, fmt.Errorf("invalid native price for %s", p.ID)
		}
		// USD per million -> micro-USD per thousand, without rounding.
		micro := value.Mul(decimal.NewFromInt(1000))
		if !micro.Equal(micro.Truncate(0)) || micro.GreaterThan(decimal.NewFromInt(9223372036854775807)) {
			return Pricing{}, fmt.Errorf("native price for %s cannot be represented exactly", p.ID)
		}
		out.Lines = append(out.Lines, PriceLine{Unit: item.unit, Amount: MicroUSD(micro.IntPart()), Currency: "USD"})
	}
	return out, nil
}

// PricedNativeModels intersects the complete upstream inventory and verified
// pricing by exact ID. No family guessing, alias rewriting or Haiku fallback.
func PricedNativeModels(native []claudepool.NativeModel, doc NativePriceDocument) ([]chat.Model, error) {
	if strings.TrimSpace(doc.Version) == "" || len(doc.Models) == 0 || len(doc.Models) > 2000 {
		return nil, fmt.Errorf("native price feed requires a version and model entries")
	}
	prices := map[string]NativePrice{}
	lines := map[string]Pricing{}
	for _, entry := range doc.Models {
		if _, exists := prices[entry.ID]; exists {
			return nil, fmt.Errorf("duplicate native price id")
		}
		p, err := entry.pricing()
		if err != nil {
			return nil, err
		}
		prices[entry.ID], lines[entry.ID] = entry, p
	}
	out := []chat.Model{}
	for _, n := range native {
		p, ok := prices[n.ID]
		if !ok {
			continue
		}
		contextLength, maxTokens := p.ContextLength, p.MaxCompletionTokens
		if n.MaxInputTokens > 0 {
			contextLength = n.MaxInputTokens
		}
		if n.MaxTokens > 0 {
			maxTokens = n.MaxTokens
		}
		if contextLength <= 0 || maxTokens <= 0 {
			continue
		}
		out = append(out, chat.Model{ID: n.ID, DisplayName: n.DisplayName, Raw: map[string]any{
			"pricing":               lines[n.ID],
			"context_length":        contextLength,
			"max_completion_tokens": maxTokens,
		}})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no discovered Claude model has verified pricing; existing routes retained")
	}
	return out, nil
}

// Native sync is additive and refreshes prices of active exact-ID routes (in
// legacy sync mode; inbox mode records the inventory instead). It
// never re-enables an operator-disabled row, changes an alias, or removes routes
// because a discovery credential/price feed has a smaller inventory.
func (s *ProviderService) syncNativeModels(ctx context.Context, p *Provider, listedAt time.Time, models []chat.Model, activate bool, selected *[]string) ([]*ProviderModel, error) {
	models = filterModelsForSelection(p.Kind, models, selected)
	for _, m := range models {
		price, ok := m.Raw["pricing"].(Pricing)
		if !nativeModelID.MatchString(m.ID) || !ok || len(price.Lines) != 4 || extractTokenLimits(m.Raw) == nil {
			return nil, fmt.Errorf("native sync requires verified discovery and pricing")
		}
	}
	if s.CatalogSyncMode() == CatalogSyncInbox {
		// The verified price feed becomes each row's reported price and, for
		// a mapped row, a synced cost; nothing is published. Absence
		// counts no missed syncs: the list is the inventory narrowed by the
		// price feed, and a model dropped from the feed is still upstream.
		return s.syncToInbox(ctx, p, listedAt, models, selected, false)
	}
	catalogs, _, err := s.modelCatalogService.BatchUpsertCatalogs(ctx, p, models)
	if err != nil {
		return nil, err
	}
	out := make([]*ProviderModel, 0, len(models))
	for _, m := range models {
		// Upsert preserves Active on existing rows, including manual disables.
		pm, err := s.providerModelService.UpsertProviderModelWithOptions(ctx, p, catalogs[catalogPublicID(p.Kind, m.ID, m.CanonicalSlug)], m, activate)
		if err != nil {
			return nil, err
		}
		out = append(out, pm)
	}
	return out, nil
}
