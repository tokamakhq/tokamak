package routingcost

import (
	"testing"
	"tokamak/core/internal/domain/model"
)

func TestRequestMixInvertsLowestLine(t *testing.T) {
	prices := func(input, output model.MicroUSD) model.Pricing {
		return model.Pricing{Lines: []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: input}, {Unit: model.Per1KCompletionTokens, Amount: output}}}
	}
	units := Units{model.Per1KPromptTokens: 1000, model.Per1KCompletionTokens: 1000}
	a, b := Calculate(prices(1000, 100000), units), Calculate(prices(2000, 3000), units)
	if a.Amount.String() != "0.101" || b.Amount.String() != "0.005" || !b.Amount.LessThan(a.Amount) {
		t.Fatalf("quotes: %+v %+v", a, b)
	}
}

func TestCompletenessAndCurrency(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prices []model.PriceLine
		want   string
	}{
		{"missing output", []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: 1}}, "partial"},
		{"explicit zero", []model.PriceLine{{Unit: model.Per1KPromptTokens}, {Unit: model.Per1KCompletionTokens}}, "complete"},
		{"foreign currency", []model.PriceLine{{Unit: model.Per1KPromptTokens, Currency: "EUR"}}, "unknown"},
		{"absent", nil, "unknown"},
		{"unsupported unused tariff", []model.PriceLine{{Unit: model.Per1KPromptTokens}, {Unit: model.Per1KCompletionTokens}, {Unit: model.PriceUnit("future-unit"), Amount: 1}}, "unknown"},
		{"duplicate", []model.PriceLine{{Unit: model.Per1KPromptTokens}, {Unit: model.Per1KPromptTokens}}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := Calculate(model.Pricing{Lines: tc.prices}, Units{model.Per1KPromptTokens: 1000, model.Per1KCompletionTokens: 1000})
			if q.Completeness != tc.want {
				t.Fatalf("%+v", q)
			}
		})
	}
}

func TestUnsupportedTariffIsUnknownEvenForZeroUsage(t *testing.T) {
	q := Calculate(model.Pricing{Lines: []model.PriceLine{{Unit: model.PriceUnit("future-unit")}}}, Units{})
	if q.Completeness != "unknown" {
		t.Fatalf("unsupported zero-use quote: %+v", q)
	}
}
