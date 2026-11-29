package infrastructure

import (
	"context"

	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/orgcredential"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/domain/routingcost"
)

// ModelKeyRows reads the active rows serving a model key
// (model.ProviderModelService.FindActiveByModelKey).
type ModelKeyRows interface {
	FindActiveByModelKey(ctx context.Context, modelPublicID string) ([]*model.ProviderModel, error)
}

// ProvidersByID reads providers by id (model.ProviderService.GetByIDs).
type ProvidersByID interface {
	GetByIDs(ctx context.Context, ids []uint) (map[uint]*model.Provider, error)
}

// offeringListPrices is bring your own key's repository with its list
// price read from the price source. The list price is the
// default internal price an organization's own key is metered at.
// Until PRICE_SOURCE=offerings it is provider_models.pricing, as the
// repository reads it; from then on it is the sell price of the offering
// the router would serve the model from: the key's eligible rows through
// the process's selector (pricesource.Source.Select, the admins' route
// order), priced at their resolved sell version. The rows are inference's
// candidates: eligible, on an active provider (model.ServableRows), so the
// list price is never that of an offering inference cannot route to. A model none of whose offerings has a sell price has no
// list price, as an unpriced model had none before.
type offeringListPrices struct {
	orgcredential.Repository
	models    ModelKeyRows
	providers ProvidersByID
}

// listPricesRepository is the repository ProvideOrgCredentialService hands
// bring your own key: repo with its list price read from the price source,
// over the inference candidates of models and providers.
func listPricesRepository(repo orgcredential.Repository, models ModelKeyRows, providers ProvidersByID) orgcredential.Repository {
	return offeringListPrices{Repository: repo, models: models, providers: providers}
}

func (r offeringListPrices) ListPrices(ctx context.Context, ids []string) (map[string]orgcredential.ListPrice, error) {
	src := pricesource.Current()
	if !src.Authoritative() || r.models == nil {
		return r.Repository.ListPrices(ctx, ids)
	}
	out := map[string]orgcredential.ListPrice{}
	for _, id := range ids {
		if _, done := out[id]; done {
			continue
		}
		rows, err := r.models.FindActiveByModelKey(ctx, id)
		if err != nil {
			return nil, err
		}
		eligible := make([]*model.ProviderModel, 0, len(rows))
		providerIDs := []uint{}
		for _, pm := range rows {
			if pm != nil && pm.Eligible() {
				eligible = append(eligible, pm)
				providerIDs = append(providerIDs, pm.ProviderID)
			}
		}
		if len(eligible) == 0 {
			continue
		}
		providers, err := r.providers.GetByIDs(ctx, providerIDs)
		if err != nil {
			return nil, err
		}
		eligible = model.ServableRows(eligible, providers)
		if len(eligible) == 0 {
			continue
		}
		// Detached: this lookup prices a list, it routes no request.
		pm, err := src.Select(routingcost.Detached(ctx), eligible)
		if err != nil {
			return nil, err
		}
		if pm == nil || len(pm.Pricing.Lines) == 0 {
			continue
		}
		out[id] = orgcredential.ListPrice{ModelPublicID: id, Pricing: pm.Pricing, TokenLimits: pm.TokenLimits}
	}
	return out, nil
}
