package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// PricingHash content-addresses a price-line list: the lines are sorted by
// unit, amount and currency, an empty currency reads as USD, and the result is
// the first 8 bytes of the SHA-256 of their JSON, in hex. Order and an omitted
// USD currency therefore never change it; any change of a price does.
//
// It lives here so that sync can compare a reported price with a stored one
// without importing billingceiling, which imports this package.
// billingceiling.PricingVersionOf is "pv1-" + PricingHash and must keep that
// output byte for byte: every billing attempt records it.
func PricingHash(lines []PriceLine) string {
	raw, err := json.Marshal(canonicalPriceLines(lines))
	if err != nil {
		// Unreachable: canonicalPriceLines is a slice of plain structs.
		return "unmarshalable"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// canonicalPriceLine is the hashed form of one price line. Its field order and
// JSON names are part of the hash; do not change them.
type canonicalPriceLine struct {
	Unit     string `json:"unit"`
	Amount   int64  `json:"amount_micro_usd"`
	Currency string `json:"currency"`
}

func canonicalPriceLines(lines []PriceLine) []canonicalPriceLine {
	out := make([]canonicalPriceLine, 0, len(lines))
	for _, l := range lines {
		cur := l.Currency
		if cur == "" {
			cur = "USD"
		}
		out = append(out, canonicalPriceLine{Unit: string(l.Unit), Amount: int64(l.Amount), Currency: cur})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Unit != out[j].Unit {
			return out[i].Unit < out[j].Unit
		}
		if out[i].Amount != out[j].Amount {
			return out[i].Amount < out[j].Amount
		}
		return out[i].Currency < out[j].Currency
	})
	return out
}
