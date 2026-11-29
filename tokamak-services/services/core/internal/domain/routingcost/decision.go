package routingcost

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"tokamak/core/internal/domain/model"
)

const MaxRecordedCandidates = 32

type Candidate struct {
	ID    uint  `json:"provider_model_id"`
	Quote Quote `json:"quote"`
}
type Decision struct {
	CandidateCount      int         `json:"candidate_count"`
	CandidatesTruncated bool        `json:"candidates_truncated"`
	Recommended         uint        `json:"recommended_provider_model_id"`
	Policy              string      `json:"policy_version"`
	Assumptions         string      `json:"assumptions"`
	Units               Units       `json:"units"`
	Chosen              uint        `json:"chosen_provider_model_id"`
	Reason              string      `json:"reason"`
	Candidates          []Candidate `json:"candidates"`
	// ModelRoute is the `tokamak/auto` decision (domain/modelrouter) when the
	// request named the virtual model: which catalog model served it and why.
	// Absent on every other request.
	ModelRoute json.RawMessage `json:"model_route,omitempty"`
}
type decisionKey struct{}
type approvalKey struct{}

// Detached returns ctx without the request's routing record, for lookups that
// resolve models the request will not be dispatched to — the auto router's
// candidate checks. Resolution records its provider choice on the context's
// decision; checking a candidate must not overwrite the record of the model
// actually served.
func Detached(ctx context.Context) context.Context {
	return context.WithValue(ctx, decisionKey{}, (*Decision)(nil))
}

// WithApprovedModels is set only by a server-approved workload experiment.
func WithApprovedModels(ctx context.Context, models []string) context.Context {
	return context.WithValue(ctx, approvalKey{}, models)
}

// WithRequest captures an explicitly assumed profile, never a token usage claim.
// Tokenizer-independent input length is a conservative proxy for comparison.
func WithRequest(ctx context.Context, raw []byte) context.Context {
	output := int64(1000)
	if n, err := strconv.ParseInt(os.Getenv("TOKAMAK_ROUTING_EXPECTED_OUTPUT_TOKENS"), 10, 64); err == nil && n > 0 && n <= 1000000 {
		output = n
	}
	d := &Decision{Policy: "request-quote-v1", Assumptions: "input JSON bytes / 4; configured expected output (default 1000); no cache assumed", Units: Units{model.Per1KPromptTokens: int64((len(raw) + 3) / 4), model.Per1KCompletionTokens: output}}
	return context.WithValue(ctx, decisionKey{}, d)
}
func FromContext(ctx context.Context) *Decision {
	d, _ := ctx.Value(decisionKey{}).(*Decision)
	return d
}
func JSON(ctx context.Context) *string {
	if d := FromContext(ctx); d != nil {
		raw, _ := json.Marshal(d)
		s := string(raw)
		return &s
	}
	return nil
}

func ForRequest(pricing model.Pricing, units Units) Quote {
	requestOnly := len(pricing.Lines) > 0
	copied := Units{}
	for k, v := range units {
		copied[k] = v
	}
	for _, line := range pricing.Lines {
		if line.Unit != model.PerRequest {
			requestOnly = false
		}
		if line.Unit == model.PerRequest {
			copied[model.PerRequest] = 1
		}
	}
	if requestOnly {
		copied = Units{model.PerRequest: 1}
	}
	return Calculate(pricing, copied)
}

// LegacySelect preserves the pre-experiment routing policy: lowest pricing line,
// then the Jan provider on ties or absent pricing, then existing order. The
// policy is model.LegacySelect, kept there so the catalog's routed-offering
// checks (model.RoutedOffering) apply the very same selection.
func LegacySelect(candidates []*model.ProviderModel) *model.ProviderModel {
	return model.LegacySelect(candidates)
}

// Select records complete USD quotes; only approved workloads apply the ranking.
func Select(ctx context.Context, candidates []*model.ProviderModel) *model.ProviderModel {
	d := FromContext(ctx)
	if d == nil {
		return LegacySelect(candidates)
	}
	units := d.Units
	d.Candidates = nil
	d.CandidateCount = 0
	d.CandidatesTruncated = false
	var best *model.ProviderModel
	var bestQuote Quote
	for _, pm := range candidates {
		if pm == nil {
			continue
		}
		q := ForRequest(pm.Pricing, units)
		d.CandidateCount++
		if len(d.Candidates) < MaxRecordedCandidates {
			d.Candidates = append(d.Candidates, Candidate{ID: pm.ID, Quote: q})
		} else {
			d.CandidatesTruncated = true
		}
		if best == nil || (q.Completeness == "complete" && (bestQuote.Completeness != "complete" || q.Amount.LessThan(bestQuote.Amount) || (q.Amount.Equal(bestQuote.Amount) && pm.Kind == model.ProviderJan && best.Kind != model.ProviderJan))) {
			best = pm
			bestQuote = q
		}
	}
	if best != nil {
		d.Chosen = best.ID
		d.Reason = "smallest_complete_quote"
		if bestQuote.Completeness != "complete" {
			d.Reason = "cost_comparison_unavailable"
		}
	}

	if best != nil {
		d.Recommended = best.ID
		allowed, _ := ctx.Value(approvalKey{}).([]string)
		approved := false
		for _, name := range allowed {
			if name != "" && name == best.ModelPublicID {
				approved = true
			}
		}
		for _, pm := range candidates {
			if pm != nil && pm.ModelPublicID != best.ModelPublicID {
				approved = false
			}
		}
		if !approved {
			best = LegacySelect(candidates)
			d.Chosen = best.ID
			d.Reason = "observation_only_pending_workload_approval"
		}
	}
	return best
}
