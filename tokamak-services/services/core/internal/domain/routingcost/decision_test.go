package routingcost

import (
	"context"
	"testing"
	"tokamak/core/internal/domain/model"
)

func TestRequestQuoteObservesUntilWorkloadApproval(t *testing.T) {
	// The legacy minimum rate prefers a; the request mix makes b cheaper overall.
	a := &model.ProviderModel{ID: 1, ModelPublicID: "m", Pricing: model.Pricing{Lines: []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: 1}, {Unit: model.Per1KCompletionTokens, Amount: 100}}}}
	b := &model.ProviderModel{ID: 2, ModelPublicID: "m", Pricing: model.Pricing{Lines: []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: 10}, {Unit: model.Per1KCompletionTokens, Amount: 10}}}}
	for _, candidates := range [][]*model.ProviderModel{{nil, b, a}, {a, b}} {
		ctx := WithRequest(context.Background(), []byte(`{"model":"m"}`))
		if Select(ctx, candidates) != a || FromContext(ctx).Chosen != 1 || FromContext(ctx).Recommended != 2 {
			t.Fatal("observation changed legacy routing or lost recommendation")
		}
		ctx = WithApprovedModels(ctx, []string{"m"})
		if Select(ctx, candidates) != b {
			t.Fatal("approved quote not selected")
		}
		b.ModelPublicID = "different"
		if Select(ctx, candidates) != a {
			t.Fatal("approval crossed model boundary")
		}
		b.ModelPublicID = "m"
	}
}

func TestLegacyProviderTieAndMissingPrices(t *testing.T) {
	for _, priced := range []bool{false, true} {
		a := &model.ProviderModel{ID: 1, ModelPublicID: "m"}
		b := &model.ProviderModel{ID: 2, ModelPublicID: "m", Kind: model.ProviderJan}
		if priced {
			a.Pricing = model.Pricing{Lines: []model.PriceLine{{Unit: model.PerRequest, Amount: 10}}}
			b.Pricing = a.Pricing
		}
		for _, candidates := range [][]*model.ProviderModel{{a, b}, {b, a}} {
			if Select(context.Background(), candidates) != b || Select(WithRequest(context.Background(), nil), candidates) != b {
				t.Fatal("Jan preference lost")
			}
		}
	}
	if Select(WithRequest(context.Background(), nil), []*model.ProviderModel{nil}) != nil {
		t.Fatal("empty candidates")
	}
}

func TestDecisionEvidenceIsBoundedWithoutLimitingSelection(t *testing.T) {
	candidates := make([]*model.ProviderModel, MaxRecordedCandidates+10)
	for i := range candidates {
		candidates[i] = &model.ProviderModel{ID: uint(i + 1), ModelPublicID: "m", Pricing: model.Pricing{Lines: []model.PriceLine{{Unit: model.PerRequest, Amount: model.MicroUSD(len(candidates) - i)}}}}
	}
	ctx := WithApprovedModels(WithRequest(context.Background(), nil), []string{"m"})
	chosen := Select(ctx, candidates)
	d := FromContext(ctx)
	if chosen.ID != uint(len(candidates)) || d.CandidateCount != len(candidates) || len(d.Candidates) != MaxRecordedCandidates || !d.CandidatesTruncated {
		t.Fatal("bounded evidence limited selection or omitted truncation")
	}
	Select(ctx, candidates[:1])
	if d.CandidatesTruncated || d.CandidateCount != 1 {
		t.Fatal("stale evidence reused")
	}
}
