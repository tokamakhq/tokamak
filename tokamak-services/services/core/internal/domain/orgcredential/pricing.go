package orgcredential

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/shopspring/decimal"

	domainmodel "tokamak/core/internal/domain/model"
)

// Internal prices use the catalog's own representation — integer micro-USD per
// THOUSAND tokens on the four token lines — so a BYOK row is priced by exactly
// the arithmetic every other row is, and the API speaks the per-million
// figures people actually read on a provider's price page.
//
// One micro-USD per thousand tokens is $0.001 per million: a per-million
// figure with more than three decimals cannot be represented and is rounded
// half-up to it, which the editor shows before saving.

// Price is the four token lines per million tokens, as decimal strings.
type Price struct {
	InputPerM      string `json:"input_per_m"`
	OutputPerM     string `json:"output_per_m"`
	CacheWritePerM string `json:"cache_write_per_m"`
	CacheReadPerM  string `json:"cache_read_per_m"`
}

var priceUnits = []domainmodel.PriceUnit{
	domainmodel.Per1KPromptTokens,
	domainmodel.Per1KCompletionTokens,
	domainmodel.Per1KCacheCreationTokens,
	domainmodel.Per1KCacheReadTokens,
}

var thousand = decimal.NewFromInt(1000)

func lineAmount(p domainmodel.Pricing, unit domainmodel.PriceUnit) (domainmodel.MicroUSD, bool) {
	for _, l := range p.Lines {
		if l.Unit == unit {
			return l.Amount, true
		}
	}
	return 0, false
}

func perM(micro domainmodel.MicroUSD) string {
	return decimal.NewFromInt(int64(micro)).Div(thousand).String()
}

// PriceOf projects catalog lines onto the per-million API shape. A missing
// line reads "0" only when the pricing has other token lines; nil means the
// model carries no token price at all.
func PriceOf(p *domainmodel.Pricing) *Price {
	if p == nil {
		return nil
	}
	found := false
	vals := make([]string, len(priceUnits))
	for i, u := range priceUnits {
		a, ok := lineAmount(*p, u)
		found = found || ok
		vals[i] = perM(a)
	}
	if !found {
		return nil
	}
	return &Price{InputPerM: vals[0], OutputPerM: vals[1], CacheWritePerM: vals[2], CacheReadPerM: vals[3]}
}

func parsePerM(field, v string) (domainmodel.MicroUSD, error) {
	if v == "" {
		return 0, nil
	}
	d, err := decimal.NewFromString(v)
	if err != nil || d.IsNegative() {
		return 0, invalid(field + " must be a non-negative decimal")
	}
	micro := d.Mul(thousand).Round(0)
	if micro.GreaterThan(decimal.NewFromInt(1_000_000_000)) {
		return 0, invalid(field + " is out of range")
	}
	return domainmodel.MicroUSD(micro.IntPart()), nil
}

// LinesFromPrice builds catalog lines from per-million figures (custom prices).
func LinesFromPrice(p Price) (domainmodel.Pricing, error) {
	vals := []string{p.InputPerM, p.OutputPerM, p.CacheWritePerM, p.CacheReadPerM}
	names := []string{"input_per_m", "output_per_m", "cache_write_per_m", "cache_read_per_m"}
	out := domainmodel.Pricing{}
	for i, u := range priceUnits {
		a, err := parsePerM(names[i], vals[i])
		if err != nil {
			return domainmodel.Pricing{}, err
		}
		out.Lines = append(out.Lines, domainmodel.PriceLine{Unit: u, Amount: a, Currency: "USD"})
	}
	return out, nil
}

// DiscountLines applies a basis-point discount to every line of the list
// price, rounding each line half-up to a whole micro-USD per thousand tokens.
// The result is stored as explicit lines, so a later change to the list price
// does not move an existing internal price.
func DiscountLines(list domainmodel.Pricing, bps int) (domainmodel.Pricing, error) {
	if bps < 0 || bps > 10000 {
		return domainmodel.Pricing{}, invalid("discount_bps must be between 0 and 10000")
	}
	keep := decimal.NewFromInt(int64(10000 - bps)).Div(decimal.NewFromInt(10000))
	out := domainmodel.Pricing{}
	for _, l := range list.Lines {
		a := decimal.NewFromInt(int64(l.Amount)).Mul(keep).Round(0)
		out.Lines = append(out.Lines, domainmodel.PriceLine{Unit: l.Unit, Amount: domainmodel.MicroUSD(a.IntPart()), Currency: l.Currency})
	}
	return out, nil
}

// PricingVersion names a set of lines: org-v1-… for an owner's price,
// list-v1-… for the list price a BYOK row fell back to. It lands on the usage
// row so history is never re-priced.
func PricingVersion(prefix string, p domainmodel.Pricing) string {
	raw, _ := json.Marshal(p.Lines)
	return fmt.Sprintf("%s-v1-%x", prefix, sha256.Sum256(raw))[:len(prefix)+4+12]
}

// CostOf prices token counts against lines — the same integer arithmetic the
// catalog uses (micro × tokens / 1000 / 1e6), exact to twelve decimals.
func CostOf(p *domainmodel.Pricing, input, output, cacheWrite, cacheRead int64) decimal.Decimal {
	if p == nil {
		return decimal.Zero
	}
	counts := map[domainmodel.PriceUnit]int64{
		domainmodel.Per1KPromptTokens:        input,
		domainmodel.Per1KCompletionTokens:    output,
		domainmodel.Per1KCacheCreationTokens: cacheWrite,
		domainmodel.Per1KCacheReadTokens:     cacheRead,
	}
	total := decimal.Zero
	for _, l := range p.Lines {
		n, ok := counts[l.Unit]
		if !ok || n == 0 {
			continue
		}
		total = total.Add(decimal.NewFromInt(int64(l.Amount)).Mul(decimal.NewFromInt(n)))
	}
	return total.Div(decimal.NewFromInt(1_000_000_000))
}
