package modelresponses

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	domainmodel "tokamak/core/internal/domain/model"
)

func catalogModel() *domainmodel.ProviderModel {
	return &domainmodel.ProviderModel{
		ProviderID: 7, ModelPublicID: "tokamak-1-preview", Category: "Chat", CreatedAt: time.Unix(1787623109, 0),
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{
			// $2 per million prompt tokens is 2000 micro-USD per thousand.
			{Unit: domainmodel.Per1KPromptTokens, Amount: 2000, Currency: "USD"},
			// $12 per million completion tokens.
			{Unit: domainmodel.Per1KCompletionTokens, Amount: 12000, Currency: "USD"},
			// $0.20 per million cache reads: 200 micro per thousand.
			{Unit: domainmodel.Per1KCacheReadTokens, Amount: 200, Currency: "USD"},
			// 1.5 cents per request.
			{Unit: domainmodel.PerRequest, Amount: 15000, Currency: "USD"},
		}},
		TokenLimits:          &domainmodel.TokenLimits{ContextLength: 400000, MaxCompletionTokens: 128000},
		SupportsThinkingMode: true,
		ReasoningConfig:      &domainmodel.ReasoningConfig{EffortLevels: []string{"low", "medium", "high"}},
	}
}

// TestBuildModelResponseList_CarriesPricingAndLimits pins the additive block:
// prices as exact decimal strings in both units, the token limits, and the
// capabilities — and that the OpenAI fields are untouched.
func TestBuildModelResponseList_CarriesPricingAndLimits(t *testing.T) {
	pm := catalogModel()
	providers := map[uint]*domainmodel.Provider{7: {DisplayName: "Tokamak-1-Preview"}}
	items := BuildModelResponseList([]*domainmodel.ProviderModel{pm}, providers, nil)
	if len(items) != 1 {
		t.Fatalf("want 1 item, got %d", len(items))
	}
	m := items[0]
	if m.ID != "tokamak-1-preview" || m.Object != "model" || m.OwnedBy != "Tokamak-1-Preview" {
		t.Errorf("OpenAI fields changed: %+v", m)
	}
	if m.Pricing == nil {
		t.Fatal("pricing missing")
	}
	// Per token: 2000 micro per 1K = $0.000002 per token.
	if m.Pricing.Prompt != "0.000002" || m.Pricing.Completion != "0.000012" || m.Pricing.InputCacheRead != "0.0000002" {
		t.Errorf("per-token prices: %+v", *m.Pricing)
	}
	if m.Pricing.Request != "0.015" {
		t.Errorf("per-request price = %q, want 0.015", m.Pricing.Request)
	}
	if m.Pricing.PerMillionTokens == nil || m.Pricing.PerMillionTokens.Prompt != "2" || m.Pricing.PerMillionTokens.Completion != "12" || m.Pricing.PerMillionTokens.InputCacheRead != "0.2" {
		t.Errorf("per-million prices: %+v", m.Pricing.PerMillionTokens)
	}
	if m.Pricing.Currency != "USD" {
		t.Errorf("currency = %q", m.Pricing.Currency)
	}
	if m.ContextLength != 400000 || m.MaxCompletionTokens != 128000 || m.MaxInputTokens != 400000 {
		t.Errorf("limits: ctx=%d max=%d input=%d", m.ContextLength, m.MaxCompletionTokens, m.MaxInputTokens)
	}
	if m.Capabilities == nil || !m.Capabilities.ThinkingMode || len(m.Capabilities.ReasoningEfforts) != 3 {
		t.Errorf("capabilities: %+v", m.Capabilities)
	}

	// The provider-annotated shape carries the same block.
	withProvider := BuildModelResponseListWithProvider([]*domainmodel.ProviderModel{pm}, providers, nil)
	if withProvider[0].Pricing == nil || withProvider[0].ContextLength != 400000 {
		t.Errorf("provider-annotated list lost the metadata: %+v", withProvider[0])
	}
}

// TestBuildModelResponseList_OmitsWhatItDoesNotKnow pins that a model with no
// price lines, no limits and no flags serializes exactly as before: no
// pricing, context_length, max_completion_tokens or capabilities keys at all.
func TestBuildModelResponseList_OmitsWhatItDoesNotKnow(t *testing.T) {
	pm := &domainmodel.ProviderModel{ProviderID: 1, ModelPublicID: "bare", CreatedAt: time.Unix(1, 0)}
	items := BuildModelResponseList([]*domainmodel.ProviderModel{pm}, map[uint]*domainmodel.Provider{1: {DisplayName: "p"}}, nil)
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	for _, k := range []string{"pricing", "context_length", "max_input_tokens", "max_completion_tokens", "capabilities", "architecture"} {
		if _, present := keys[k]; present {
			t.Errorf("%s must be omitted when unknown, got %s", k, raw)
		}
	}
	for _, k := range []string{"id", "object", "created", "owned_by", "model_display_name", "category", "category_order_number", "model_order_number"} {
		if _, present := keys[k]; !present {
			t.Errorf("existing key %s disappeared: %s", k, raw)
		}
	}
}

func TestDecimalString_IsExactAndTrimmed(t *testing.T) {
	for _, tc := range []struct {
		value int64
		scale int
		want  string
	}{
		{2000, 9, "0.000002"},
		{15000, 9, "0.000015"},
		{1, 9, "0.000000001"},
		{2000, 3, "2"},
		{12000, 3, "12"},
		{200, 3, "0.2"},
		{2500, 3, "2.5"},
		{15000, 6, "0.015"},
		{1000000, 6, "1"},
		{0, 9, "0"},
	} {
		if got := decimalString(tc.value, tc.scale); got != tc.want {
			t.Errorf("decimalString(%d,%d) = %q, want %q", tc.value, tc.scale, got, tc.want)
		}
	}
}

// The catalog is free-form: two lines may name one unit, and lines may carry
// different currencies. The rule is pinned so an operator editing pricing can
// predict the response — the LAST line for a unit wins, and the response's
// currency is the FIRST non-empty one, upper-cased.
func TestBuildPricing_DuplicateUnitLastWinsAndFirstCurrencyKept(t *testing.T) {
	p := buildPricing(domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 1000, Currency: "usd"},
		{Unit: domainmodel.Per1KPromptTokens, Amount: 3000, Currency: "eur"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 2000},
	}})
	if p == nil {
		t.Fatal("nil pricing")
	}
	if p.Currency != "USD" {
		t.Errorf("currency = %q, want the first line's, upper-cased", p.Currency)
	}
	if p.Prompt != perTokenUSD(3000) {
		t.Errorf("prompt = %q, want the last line's %q", p.Prompt, perTokenUSD(3000))
	}
	if p.Completion != perTokenUSD(2000) {
		t.Errorf("completion = %q", p.Completion)
	}
}

// TestBuildModelResponseList_PublishesDisplayNameUnderBothKeys pins the alias
// OpenAI-compatible discovery clients need. The Claude Code model picker reads
// `display_name` off /v1/models and otherwise formats the raw id, so a catalog
// that only published `model_display_name` rendered as ids. Both keys carry the
// same value, including the fallback to the public id.
func TestBuildModelResponseList_PublishesDisplayNameUnderBothKeys(t *testing.T) {
	pm := catalogModel()
	pm.ModelDisplayName = "Tokamak 1 Preview"
	providers := map[uint]*domainmodel.Provider{7: {DisplayName: "Tokamak-1-Preview"}}

	items := BuildModelResponseList([]*domainmodel.ProviderModel{pm}, providers, nil)
	if items[0].DisplayName != "Tokamak 1 Preview" || items[0].ModelDisplayName != "Tokamak 1 Preview" {
		t.Errorf("display names: %q / %q", items[0].DisplayName, items[0].ModelDisplayName)
	}
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	if keys["display_name"] != "Tokamak 1 Preview" || keys["model_display_name"] != "Tokamak 1 Preview" {
		t.Errorf("serialized keys: %s", raw)
	}

	withProvider := BuildModelResponseListWithProvider([]*domainmodel.ProviderModel{pm}, providers, nil)
	if withProvider[0].DisplayName != "Tokamak 1 Preview" {
		t.Errorf("provider-annotated list lost display_name: %+v", withProvider[0])
	}

	// No display name stored: both keys fall back to the public id rather than
	// leaving the picker to invent a label.
	bare := catalogModel()
	bare.ModelDisplayName = ""
	fallback := BuildModelResponseList([]*domainmodel.ProviderModel{bare}, providers, nil)
	if fallback[0].DisplayName != "tokamak-1-preview" {
		t.Errorf("fallback display_name = %q", fallback[0].DisplayName)
	}
}

func TestOneMillionContextIsPublishedAsMaxInputTokens(t *testing.T) {
	pm := &domainmodel.ProviderModel{ProviderID: 1, ModelPublicID: "anthropic/claude-opus-5[1m]", CreatedAt: time.Unix(1, 0),
		TokenLimits: &domainmodel.TokenLimits{ContextLength: 1000000, MaxCompletionTokens: 128000}}
	items := BuildModelResponseList([]*domainmodel.ProviderModel{pm}, map[uint]*domainmodel.Provider{1: {DisplayName: "p"}}, nil)
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	// Claude Desktop's gateway discovery treats max_input_tokens >= 1e6 as 1M.
	if keys["max_input_tokens"] != float64(1000000) || keys["context_length"] != float64(1000000) {
		t.Fatalf("1M window: %s", raw)
	}
	if got := (ModelMetadata{ContextLength: 200000}).WithInputWindow(); got.MaxInputTokens != 200000 {
		t.Fatalf("WithInputWindow: %+v", got)
	}
}

// TestBuildModelResponseList_PublishesCatalogCapabilities pins that the
// catalog's Capabilities checkboxes reach the list: vision, tools and
// reasoning as flags, and the input modalities with the flag-implied ones
// merged in, so a client configuring per-model modalities can allow images.
func TestBuildModelResponseList_PublishesCatalogCapabilities(t *testing.T) {
	catalogID := uint(9)
	pm := &domainmodel.ProviderModel{ProviderID: 1, ModelPublicID: "openai/gpt-6-astra", ModelCatalogID: &catalogID, CreatedAt: time.Unix(1, 0)}
	providers := map[uint]*domainmodel.Provider{1: {DisplayName: "p"}}
	catalogs := map[uint]*domainmodel.ModelCatalog{catalogID: {
		ID: catalogID, SupportsImages: true, SupportsTools: true, SupportsReasoning: true,
		Architecture: domainmodel.Architecture{OutputModalities: []string{"text"}},
	}}

	for name, md := range map[string]ModelMetadata{
		"merged":        BuildModelResponseList([]*domainmodel.ProviderModel{pm}, providers, catalogs)[0].ModelMetadata,
		"with-provider": BuildModelResponseListWithProvider([]*domainmodel.ProviderModel{pm}, providers, catalogs)[0].ModelMetadata,
	} {
		if md.Capabilities == nil || !md.Capabilities.Vision || !md.Capabilities.Tools || !md.Capabilities.Reasoning {
			t.Errorf("%s: capabilities = %+v", name, md.Capabilities)
		}
		if md.Architecture == nil || !slices.Equal(md.Architecture.InputModalities, []string{"text", "image"}) ||
			!slices.Equal(md.Architecture.OutputModalities, []string{"text"}) {
			t.Errorf("%s: architecture = %+v", name, md.Architecture)
		}
	}
}

func TestBuildArchitecture(t *testing.T) {
	for _, tc := range []struct {
		name    string
		catalog domainmodel.ModelCatalog
		want    *ModelArchitectureResponse
	}{
		// Prod catalogs were never filled in; that must stay "unknown", not
		// become a text-only declaration clients enforce.
		{"unfilled", domainmodel.ModelCatalog{}, nil},
		{"declared text only", domainmodel.ModelCatalog{Architecture: domainmodel.Architecture{InputModalities: []string{"text"}}},
			&ModelArchitectureResponse{InputModalities: []string{"text"}}},
		{"flag adds image once", domainmodel.ModelCatalog{SupportsImages: true, Architecture: domainmodel.Architecture{InputModalities: []string{"text", "image"}}},
			&ModelArchitectureResponse{InputModalities: []string{"text", "image"}}},
		{"flags only", domainmodel.ModelCatalog{SupportsImages: true, SupportsAudio: true, SupportsVideo: true},
			&ModelArchitectureResponse{InputModalities: []string{"text", "image", "audio", "video"}}},
		// Declared lists are published as written: no `text` added to a
		// speech or image-only model, and the stored order kept.
		{"declared audio only", domainmodel.ModelCatalog{Architecture: domainmodel.Architecture{InputModalities: []string{"audio"}}},
			&ModelArchitectureResponse{InputModalities: []string{"audio"}}},
		{"declared order kept", domainmodel.ModelCatalog{Architecture: domainmodel.Architecture{InputModalities: []string{"image", "text"}}},
			&ModelArchitectureResponse{InputModalities: []string{"image", "text"}}},
		{"flag extends a declared list without text", domainmodel.ModelCatalog{SupportsImages: true, Architecture: domainmodel.Architecture{InputModalities: []string{"audio"}}},
			&ModelArchitectureResponse{InputModalities: []string{"audio", "image"}}},
		{"output only", domainmodel.ModelCatalog{Architecture: domainmodel.Architecture{OutputModalities: []string{"image"}}},
			&ModelArchitectureResponse{OutputModalities: []string{"image"}}},
	} {
		got := buildArchitecture(&tc.catalog)
		if (got == nil) != (tc.want == nil) || (got != nil &&
			(!slices.Equal(got.InputModalities, tc.want.InputModalities) || !slices.Equal(got.OutputModalities, tc.want.OutputModalities))) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}
