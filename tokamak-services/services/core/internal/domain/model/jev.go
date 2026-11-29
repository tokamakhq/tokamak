package model

import (
	"strings"

	"tokamak/core/internal/utils/httpclients/chat"
)

// Jev (TypeSafe, https://docs.typesafe.ai) is a "System One" model: it does
// not generate text. One POST /systemone takes a state plus a map of typed
// questions (noul, choice, score) and answers each with a probability, a
// choice or a score. Tokamak forwards that dialect byte-for-byte on
// POST /v1/systemone (handlers/systemone) to a provider of kind ProviderJev.
//
// What differs from an OpenAI-compatible upstream, and is handled here:
//
//   - GET /models answers {"models":[{name, description, release_date}]} —
//     see chat.ModelsResponse for the decoder — and lists only aliases.
//   - The list carries no pricing or limits. The published list price and the
//     documented context budget are applied as defaults when absent, so a
//     synced Jev model does not land unpriced (the AUTHORITY billing gate
//     refuses to boot on an unpriced servable model).
const (
	// JevDefaultBaseURL is the API root, with the /v1 suffix the router expects.
	JevDefaultBaseURL = "https://api.typesafe.ai/v1"
	// JevSystemOnePath is the dialect suffix appended to the selected endpoint.
	JevSystemOnePath = "/systemone"

	// jevInputMicroUSDPer1K is the published input price: $42 per billion
	// tokens = $0.042 per million = 42 micro-USD per 1K tokens
	// (docs.typesafe.ai/models, "Current models"). Output tokens are free.
	jevInputMicroUSDPer1K MicroUSD = 42
	// jevContextLength is the documented per-request budget of 64k tokens
	// covering the state plus every question.
	jevContextLength = 65536
)

// JevDefaultPricing is the list price applied to a Jev model whose upstream
// row carries none. Both token classes are declared so the row reads as priced
// and the free output class is an explicit zero rather than a missing line.
func JevDefaultPricing() Pricing {
	return Pricing{Lines: []PriceLine{
		{Unit: Per1KPromptTokens, Amount: jevInputMicroUSDPer1K, Currency: "USD"},
		{Unit: Per1KCompletionTokens, Amount: 0, Currency: "USD"},
	}}
}

// ApplyProviderKindDefaults fills in what a provider kind's model listing is
// known not to carry. It is applied before a sync or preview reads the rows;
// anything the upstream did state is left alone.
func ApplyProviderKindDefaults(provider *Provider, models []chat.Model) []chat.Model {
	if provider == nil || provider.Kind != ProviderJev {
		return models
	}
	out := make([]chat.Model, 0, len(models))
	for _, m := range models {
		out = append(out, applyJevModelDefaults(m))
	}
	return out
}

func applyJevModelDefaults(m chat.Model) chat.Model {
	raw := copyMap(m.Raw)
	if raw == nil {
		raw = map[string]any{}
	}
	if _, ok := raw["pricing"]; !ok {
		raw["pricing"] = JevDefaultPricing()
	}
	if _, ok := raw["context_length"]; !ok {
		raw["context_length"] = jevContextLength
	}
	if _, ok := raw["description"]; !ok {
		raw["description"] = "TypeSafe Jev System One model: typed choice, score and noul answers"
	}
	// The catalog reads modalities from architecture; declare text so the
	// image/audio/video capability flags stay false for the right reason.
	if _, ok := raw["architecture"]; !ok {
		raw["architecture"] = map[string]any{
			"input_modalities":  []any{"text"},
			"output_modalities": []any{"text"},
		}
	}
	// Jev has no sampling parameters at all; an explicit empty list keeps the
	// catalog from advertising temperature/top_p it would not honour.
	if _, ok := raw["supported_parameters"]; !ok {
		raw["supported_parameters"] = []any{}
	}
	m.Raw = raw
	if strings.TrimSpace(m.DisplayName) == "" {
		m.DisplayName = m.ID
	}
	return m
}
