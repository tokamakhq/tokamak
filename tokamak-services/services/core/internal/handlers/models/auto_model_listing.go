package models

import (
	"context"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/modelrouter"
	modelresponses "tokamak/core/internal/responses/model"
)

// autoModelSource answers whether an organization may use `tokamak/auto`
// (*modelrouter.Router).
type autoModelSource interface {
	Enabled(ctx context.Context, organizationID uint) (*modelrouter.Policy, bool)
}

const (
	autoModelDisplayName = "Tokamak Auto"
	autoModelOwner       = "Tokamak"
)

// autoModelMetadata sizes the virtual model for clients that read limits from
// the listing (Claude Code auto-compacts at the listed context length): the
// SMALLEST window and completion cap among the candidates, because any of
// them may serve the next request. Unknown limits are left out.
func autoModelMetadata(policy *modelrouter.Policy, providerModels []*domainmodel.ProviderModel) modelresponses.ModelMetadata {
	candidates := map[string]bool{}
	for _, t := range policy.Tiers {
		for _, m := range t.Models {
			candidates[m] = true
		}
	}
	var md modelresponses.ModelMetadata
	for _, pm := range providerModels {
		if pm == nil || pm.TokenLimits == nil || !candidates[pm.ModelPublicID] {
			continue
		}
		if c := pm.TokenLimits.ContextLength; c > 0 && (md.ContextLength == 0 || c < md.ContextLength) {
			md.ContextLength = c
		}
		if c := pm.TokenLimits.MaxCompletionTokens; c > 0 && (md.MaxCompletionTokens == 0 || c < md.MaxCompletionTokens) {
			md.MaxCompletionTokens = c
		}
	}
	return md.WithInputWindow()
}

// autoModelRow is the merged-listing entry for `tokamak/auto`.
func autoModelRow(policy *modelrouter.Policy, providerModels []*domainmodel.ProviderModel) modelresponses.ModelResponse {
	return modelresponses.ModelResponse{
		ID:               modelrouter.VirtualModelID,
		Object:           "model",
		Created:          policy.CreatedAt.Unix(),
		OwnedBy:          autoModelOwner,
		ModelDisplayName: autoModelDisplayName,
		DisplayName:      autoModelDisplayName,
		ModelMetadata:    autoModelMetadata(policy, providerModels),
	}
}

// autoModelProviderRow is the X-PROVIDER-DATA entry: there is no single
// provider, so the router stands in for one.
func autoModelProviderRow(policy *modelrouter.Policy, providerModels []*domainmodel.ProviderModel) modelresponses.ModelResponseWithProvider {
	return modelresponses.ModelResponseWithProvider{
		ID:               modelrouter.VirtualModelID,
		Object:           "model",
		Created:          policy.CreatedAt.Unix(),
		OwnedBy:          autoModelOwner,
		ModelDisplayName: autoModelDisplayName,
		DisplayName:      autoModelDisplayName,
		ProviderID:       "tokamak",
		ProviderVendor:   "tokamak",
		ProviderName:     "Tokamak auto router",
		ModelMetadata:    autoModelMetadata(policy, providerModels),
	}
}
