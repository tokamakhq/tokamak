// Package routingcost compares rates only after converting them to request costs.
package routingcost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"

	"github.com/shopspring/decimal"
	"tokamak/core/internal/domain/model"
)

type Units map[model.PriceUnit]int64

type Quote struct {
	Amount       decimal.Decimal   `json:"amount_usd"`
	Currency     string            `json:"currency"`
	Version      string            `json:"rate_version"`
	Completeness string            `json:"completeness"`
	Missing      []model.PriceUnit `json:"missing_dimensions"`
}

// Calculate preserves unknown rates and explicit zero prices. The caller owns
// unit estimates; output limits are ceilings and must not be passed as forecasts.
func Calculate(pricing model.Pricing, units Units) Quote {
	raw, _ := json.Marshal(pricing)
	hash := sha256.Sum256(raw)
	q := Quote{Currency: "USD", Version: hex.EncodeToString(hash[:]), Completeness: "complete", Missing: []model.PriceUnit{}}
	rates := map[model.PriceUnit]model.MicroUSD{}
	invalid := false
	for _, line := range pricing.Lines {
		switch line.Unit {
		case model.Per1KPromptTokens, model.Per1KCompletionTokens, model.Per1KCacheReadTokens, model.Per1KCacheCreationTokens,
			model.Per1KCacheCreation1hTokens,
			model.Per1KAudioInputTokens, model.Per1KAudioOutputTokens, model.Per1KAudioCacheReadTokens,
			model.Per1KImageInputTokens, model.Per1KImageCacheReadTokens, model.Per1KAudioInputSeconds,
			model.PerRequest, model.PerImage, model.PerWebSearch, model.PerInternalReasoning:
		default:
			invalid = true
			continue
		}
		if (line.Currency != "" && !strings.EqualFold(line.Currency, "USD")) || line.Amount < 0 {
			invalid = true
			continue
		}
		if _, exists := rates[line.Unit]; exists {
			invalid = true
		}
		rates[line.Unit] = line.Amount
	}
	for unit, count := range units {
		if count < 0 {
			invalid = true
			continue
		}
		if count == 0 {
			continue
		}
		rate, exists := rates[unit]
		if !exists {
			q.Missing = append(q.Missing, unit)
			continue
		}
		amount := decimal.NewFromInt(int64(rate)).Mul(decimal.NewFromInt(count)).Shift(-6)
		switch unit {
		case model.Per1KPromptTokens, model.Per1KCompletionTokens, model.Per1KCacheReadTokens, model.Per1KCacheCreationTokens,
			model.Per1KCacheCreation1hTokens,
			model.Per1KAudioInputTokens, model.Per1KAudioOutputTokens, model.Per1KAudioCacheReadTokens,
			model.Per1KImageInputTokens, model.Per1KImageCacheReadTokens, model.Per1KAudioInputSeconds:
			amount = amount.Shift(-3)
		case model.PerRequest, model.PerImage, model.PerWebSearch, model.PerInternalReasoning:
		default:
			invalid = true
		}
		q.Amount = q.Amount.Add(amount)
	}
	sort.Slice(q.Missing, func(i, j int) bool { return q.Missing[i] < q.Missing[j] })
	if len(q.Missing) > 0 {
		q.Completeness = "partial"
	}
	if len(rates) == 0 || invalid {
		q.Completeness = "unknown"
	}
	return q
}
