package runtime

import (
	"context"
	"errors"
	"maps"
	"testing"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/domain/tokenusage"
)

// storedProviders is a provider table: FindByFilter honours Active and Kind.
type storedProviders struct {
	model.ProviderRepository
	rows []*model.Provider
}

func (s *storedProviders) FindByFilter(_ context.Context, f model.ProviderFilter, _ *query.Pagination) ([]*model.Provider, error) {
	var out []*model.Provider
	for _, p := range s.rows {
		if f.Active != nil && p.Active != *f.Active {
			continue
		}
		if f.Kind != nil && p.Kind != *f.Kind {
			continue
		}
		c := *p
		c.Metadata = maps.Clone(p.Metadata)
		out = append(out, &c)
	}
	return out, nil
}

// noAdminConfig fails every admin config write; Install only logs that.
type noAdminConfig struct{ adminconfig.Repository }

func (noAdminConfig) RetireKeys(context.Context, []string) error {
	return errors.New("no admin config store in this test")
}

// loadConfig loads the process configuration from env, as boot does.
func loadConfig(t *testing.T, env map[string]string) {
	t.Helper()
	t.Setenv("DB_POSTGRESQL_WRITE_DSN", "postgres://test:test@localhost:5432/test")
	for k, v := range env {
		t.Setenv(k, v)
	}
	if _, err := config.Load(); err != nil {
		t.Fatal(err)
	}
}

func resetPricingHooks(t *testing.T) {
	t.Cleanup(func() {
		pricing.SetCacheInvalidator(nil)
		tokenusage.SetDefaultPriceLookup(nil)
	})
}

// After Install, the normal startup path, the offering price resolver reads
// the store on every resolve: it has no cache for a price write to clear,
// so a write on another replica, which runs no hook here, reaches the next
// request (it replaces the invalidation registration).
func TestInstallLeavesThePriceResolverUncached(t *testing.T) {
	resetPricingHooks(t)
	pricing.SetCacheInvalidator(nil)
	loadConfig(t, nil)

	prices := &countingPrices{}
	pms := model.NewProviderModelService(&fakeProviderModelRepo{}, nil)
	d := &DataInitializer{
		Provider:             model.NewProviderService(&storedProviders{}, pms, nil, nil),
		ProviderModelService: pms,
		AdminConfigService:   adminconfig.NewService(noAdminConfig{}),
		PricingSource:        pricing.NewDBSource(pms, 0),
		PriceResolver:        offeringprice.NewResolver(prices),
	}
	if err := d.Install(context.Background()); err != nil {
		t.Fatal(err)
	}

	catalogID := uint(3)
	pm := &model.ProviderModel{ID: 7, ModelCatalogID: &catalogID}
	ctx := context.Background()
	if _, err := d.PriceResolver.Resolve(ctx, pm); err != nil {
		t.Fatal(err)
	}
	warm := prices.reads.Load()
	if _, err := d.PriceResolver.Resolve(ctx, pm); err != nil {
		t.Fatal(err)
	}
	if got := prices.reads.Load(); got == warm {
		t.Fatal("the second resolve did not read the store: the resolver cached the first")
	}
}
