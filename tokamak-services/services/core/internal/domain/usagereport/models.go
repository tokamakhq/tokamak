package usagereport

import (
	"regexp"
	"sort"
	"strings"

	"github.com/shopspring/decimal"
)

// vendorPrefix is the single provider/vendor segment a routed model id carries
// ("anthropic/claude-opus-5", "openai/gpt-6-sol"). The same public model
// recorded through a direct provider has no prefix ("claude-opus-5").
var vendorPrefix = regexp.MustCompile(`^[a-z][a-z0-9-]*/`)

// PublicModelName folds a recorded model id onto its public name by dropping
// one vendor prefix, so a model served through several providers is one row.
// An id that is only a prefix is returned unchanged.
func PublicModelName(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if rest := vendorPrefix.ReplaceAllString(m, ""); rest != "" {
		return rest
	}
	return m
}

// mergeModels folds recorded ids onto public names, sorted by cost then
// requests then name, with each row's share of total.
func mergeModels(rows []ModelUsage, total decimal.Decimal) []ModelRow {
	byName := map[string]*ModelRow{}
	providers := map[string]map[string]bool{}
	for _, r := range rows {
		name := PublicModelName(r.Model)
		row, ok := byName[name]
		if !ok {
			row = &ModelRow{Model: name, CostUSD: decimal.Zero}
			byName[name] = row
			providers[name] = map[string]bool{}
		}
		row.IDs = append(row.IDs, r.Model)
		row.Requests += r.Requests
		row.InputTokens += r.InputTokens
		row.OutputTokens += r.OutputTokens
		row.CacheReadTokens += r.CacheReadTokens
		row.CacheWriteTokens += r.CacheWriteTokens
		row.CostUSD = row.CostUSD.Add(r.CostUSD)
		for _, p := range r.Providers {
			if p != "" {
				providers[name][p] = true
			}
		}
	}
	out := make([]ModelRow, 0, len(byName))
	for name, row := range byName {
		for p := range providers[name] {
			row.Providers = append(row.Providers, p)
		}
		sort.Strings(row.Providers)
		sort.Strings(row.IDs)
		row.Share = share(row.CostUSD, total)
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool {
		if c := out[i].CostUSD.Cmp(out[j].CostUSD); c != 0 {
			return c > 0
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// share is part/total as a fraction, 0 when total is zero.
func share(part, total decimal.Decimal) float64 {
	if total.IsZero() {
		return 0
	}
	f, _ := part.Div(total).Float64()
	return f
}
