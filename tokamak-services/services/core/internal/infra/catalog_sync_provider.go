package infrastructure

import (
	"context"
	"time"

	"github.com/google/wire"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/infra/catalog"
	"tokamak/core/internal/infra/database/repository/modelrepo"
)

// CatalogSyncProvider wires inbox-mode provider sync.
var CatalogSyncProvider = wire.NewSet(
	catalog.NewSyncTx,
	wire.Bind(new(model.CatalogTx), new(*catalog.SyncTx)),
	modelrepo.NewProviderSyncStamps,
	wire.Bind(new(model.SyncStamps), new(*modelrepo.ProviderSyncStamps)),
	ProvideInboxSync,
)

// ProvideInboxSync reads TOKAMAK_CORE_CATALOG_SYNC_MODE once, at startup,
// and gathers what inbox-mode sync writes through.
func ProvideInboxSync(
	cfg *config.Config,
	tx model.CatalogTx,
	stamps model.SyncStamps,
	discovery model.DiscoveryRepository,
	prices model.OfferingPriceRepository,
	offerings model.ProviderModelRepository,
	catalogs model.ModelCatalogRepository,
) model.InboxSync {
	mode := model.CatalogSyncLegacy
	var interval time.Duration
	if cfg != nil {
		mode = model.ParseCatalogSyncMode(cfg.CatalogSyncMode)
		interval = time.Duration(cfg.ModelSyncIntervalMinutes) * time.Minute
	}
	return model.InboxSync{
		Mode:      mode,
		Discovery: discovery,
		Prices:    prices,
		Offerings: offerings,
		Catalogs:  catalogs,
		Tx:        tx,
		Stamps:    stamps,
		// Overlapping syncs within half this interval count one miss.
		SyncInterval: interval,
		// Read at call time: boot registers the callback after wiring.
		Invalidate: func() {
			if fn := pricing.OnPricingUpdated; fn != nil {
				fn()
			}
		},
		// PRICE_SOURCE=offerings's rule for the resume and pause decisions,
		// read at call time (boot installs the price source after wiring):
		// the offering's versions, read in the sync's transaction.
		OfferingProblems: func(ctx context.Context, rows []*model.ProviderModel) (map[uint][]string, bool, error) {
			if !pricesource.Current().Authoritative() {
				return nil, false, nil
			}
			resolved, err := offeringprice.Load(ctx, prices, rows)
			if err != nil {
				return nil, true, err
			}
			out := make(map[uint][]string, len(rows))
			for _, pm := range rows {
				if pm == nil {
					continue
				}
				// No problem is pricesource.Priced: a sell version (which
				// needs a model) billing the dialect and a cost version.
				if problems := pricesource.Problems(pm, resolved[pm.ID]); len(problems) > 0 {
					out[pm.ID] = problems
				}
			}
			return out, true, nil
		},
	}
}
