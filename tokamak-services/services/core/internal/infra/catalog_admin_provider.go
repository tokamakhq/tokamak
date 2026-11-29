package infrastructure

import (
	"github.com/google/wire"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/catalogadmin"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/infra/catalog"
	"tokamak/core/internal/infra/database/repository/tokenusagerepo"
)

// CatalogAdminProvider wires the catalog admin area: the offering
// price resolver, the admin service and its ports.
var CatalogAdminProvider = wire.NewSet(
	ProvideOfferingPriceResolver,
	ProvideCatalogRepos,
	catalog.NewUnitOfWork,
	wire.Bind(new(catalogadmin.UnitOfWork), new(*catalog.UnitOfWork)),
	catalog.NewAuditSink,
	wire.Bind(new(catalogadmin.AuditSink), new(*catalog.AuditSink)),
	tokenusagerepo.NewOfferingUsageReader,
	wire.Bind(new(offeringprice.UsageReader), new(*tokenusagerepo.OfferingUsageReader)),
	offeringprice.NewPreviewer,
	ProvideCatalogAdminService,
)

// ProvideOfferingPriceResolver returns a resolver reading the price
// versions from the database on every call. It keeps no cache, so instances need not be shared between injectors.
func ProvideOfferingPriceResolver(prices model.OfferingPriceRepository) *offeringprice.Resolver {
	return offeringprice.NewResolver(prices)
}

// ProvideCatalogRepos groups the repositories a catalog admin write uses.
func ProvideCatalogRepos(
	offerings model.ProviderModelRepository,
	prices model.OfferingPriceRepository,
	discovery model.DiscoveryRepository,
	catalogs model.ModelCatalogRepository,
) catalogadmin.Repos {
	return catalogadmin.Repos{Offerings: offerings, Prices: prices, Discovery: discovery, Catalogs: catalogs}
}

// ProvideCatalogAdminService builds the catalog admin service. Cost edits
// are allowed only once prices come from offerings (PRICE_SOURCE=offerings,
// read at call time from the installed price source: boot installs it after
// wiring); until then every sell write also keeps the legacy cost equal to
// the price, as the legacy readers see it.
func ProvideCatalogAdminService(
	repos catalogadmin.Repos,
	uow catalogadmin.UnitOfWork,
	auditSink catalogadmin.AuditSink,
	providers *model.ProviderService,
	aliases *model.ModelAliasService,
	previewer *offeringprice.Previewer,
) *catalogadmin.Service {
	return catalogadmin.NewService(catalogadmin.Deps{
		Repos:      repos,
		UnitOfWork: uow,
		Audit:      auditSink,
		// Read at call time: boot registers the callbacks after wiring.
		Invalidate: func() {
			if fn := pricing.OnPricingUpdated; fn != nil {
				fn()
			}
		},
		Providers: providers,
		Aliases:   aliases,
		Previewer: previewer,
		CostEditsAllowed: func() bool {
			return pricesource.Current().Authoritative()
		},
	})
}
