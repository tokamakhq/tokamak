package models

import (
	"context"

	domainmodel "tokamak/core/internal/domain/model"
)

// modelAliasSource is the narrow alias surface ModelRoute needs: the
// listing's rename map (already without shadowed aliases, see
// ModelAliasService.AliasesByModel) and the catalog route's alias → id lookup. Production
// injects *domainmodel.ModelAliasService; tests inject a fake or nil.
type modelAliasSource interface {
	AliasesByModel(ctx context.Context) (map[string]string, error)
	Resolve(ctx context.Context, requested string) (string, bool, error)
}

// applyModelAliases returns the listing rows with each aliased model's id
// replaced by its alias. The input rows are not mutated — the merged and the
// per-provider listings are built from the same provider models, and the
// X-PROVIDER-DATA rows are the handler's own pointers.
//
// Only the id changes. Display name, owner, pricing metadata and order all
// stay the target's, so an alias row is the same model under another name
// and clients that key on `id` (Claude Code's /model picker, tokamak-cli)
// hand the alias back on the next request, where resolution maps it home.
func applyModelAliases(models []*domainmodel.ProviderModel, aliases map[string]string) []*domainmodel.ProviderModel {
	if len(aliases) == 0 {
		return models
	}
	out := make([]*domainmodel.ProviderModel, 0, len(models))
	for _, pm := range models {
		if pm == nil {
			continue
		}
		alias, ok := aliases[pm.ModelPublicID]
		if !ok || alias == "" {
			out = append(out, pm)
			continue
		}
		renamed := *pm
		renamed.ModelPublicID = alias
		out = append(out, &renamed)
	}
	return out
}
