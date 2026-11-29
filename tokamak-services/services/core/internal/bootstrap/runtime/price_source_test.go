package runtime

import (
	"context"
	"strings"
	"testing"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
)

// versionRepo serves the two reads the preflight and the resolver make.
type versionRepo struct {
	model.OfferingPriceRepository
	sells map[uint][]model.SellPriceVersion
	costs map[uint][]model.CostVersion
}

func (v versionRepo) OpenSells(_ context.Context, ids []uint) (map[uint][]model.SellPriceVersion, error) {
	out := map[uint][]model.SellPriceVersion{}
	for _, id := range ids {
		if s, ok := v.sells[id]; ok {
			out[id] = s
		}
	}
	return out, nil
}

func (v versionRepo) OpenCosts(_ context.Context, ids []uint) (map[uint][]model.CostVersion, error) {
	out := map[uint][]model.CostVersion{}
	for _, id := range ids {
		if c, ok := v.costs[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

func linkedRow(id, modelID uint, name string) *model.ProviderModel {
	row := pricedRow(id, name)
	row.ModelCatalogID = &modelID
	return row
}

func priceSourceInitializer(prices versionRepo, rows ...*model.ProviderModel) *DataInitializer {
	d := initializerOver(&fakeProviderModelRepo{rows: rows})
	d.OfferingPrices = prices
	d.PriceResolver = offeringprice.NewResolver(prices)
	d.PricingSource = pricing.NewDBSource(d.ProviderModelService, 0)
	return d
}

// TestPriceSourceOfferingsIsRefusedUntilEveryRoutableOfferingIsPriced is the
// cutover's boot guard: PRICE_SOURCE=offerings fails boot while a
// routable offering lacks a sell or cost version, and installs once none
// does. Shadow boots either way and only reports.
func TestPriceSourceOfferingsIsRefusedUntilEveryRoutableOfferingIsPriced(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	ctx := context.Background()
	unversioned := priceSourceInitializer(versionRepo{}, linkedRow(1, 100, "vendor/a"))

	err := unversioned.installPriceSource(ctx, &config.Config{PriceSource: "offerings", CatalogSyncMode: "inbox"})
	if err == nil || !strings.Contains(err.Error(), "PRICE_SOURCE=offerings refused") || !strings.Contains(err.Error(), "pm-vendor/a") {
		t.Fatalf("offerings over an unversioned catalog: err = %v; want the refusal naming the offering", err)
	}
	if pricesource.Current().Mode() != pricesource.Legacy {
		t.Fatalf("a refused cutover installs nothing; mode = %s", pricesource.Current().Mode())
	}

	if err := unversioned.installPriceSource(ctx, &config.Config{PriceSource: "shadow"}); err != nil {
		t.Fatalf("shadow over an unversioned catalog boots: %v", err)
	}
	if pricesource.Current().Mode() != pricesource.Shadow {
		t.Fatalf("mode = %s; want shadow", pricesource.Current().Mode())
	}

	sell := model.Pricing{Lines: []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: 3000}, {Unit: model.Per1KCompletionTokens, Amount: 15000}}}
	// A row priced only by its versions: provider_models.pricing is empty,
	// which the legacy readiness check would deactivate under AUTHORITY.
	row := linkedRow(1, 100, "vendor/a")
	row.Pricing = model.Pricing{}
	repo := &fakeProviderModelRepo{rows: []*model.ProviderModel{row}}
	versioned := initializerOver(repo)
	prices := versionRepo{
		sells: map[uint][]model.SellPriceVersion{100: {{ID: 5, ModelCatalogID: 100, Price: sell}}},
		costs: map[uint][]model.CostVersion{1: {{ID: 6, ProviderModelID: 1, Price: sell, Source: model.CostSourceLegacy}}},
	}
	versioned.OfferingPrices = prices
	versioned.PriceResolver = offeringprice.NewResolver(prices)
	versioned.PricingSource = pricing.NewDBSource(versioned.ProviderModelService, 0)
	if err := versioned.installPriceSource(ctx, &config.Config{PriceSource: "offerings", CatalogSyncMode: "inbox"}); err != nil {
		t.Fatalf("offerings over a versioned catalog: %v", err)
	}
	if !pricesource.Current().Authoritative() {
		t.Fatalf("mode = %s; want offerings", pricesource.Current().Mode())
	}
	cat, ok, err := versioned.PricingSource.LookupCatalog("vendor/a")
	if err != nil || !ok {
		t.Fatalf("LookupCatalog: %v %v", ok, err)
	}
	for _, l := range cat.Lines {
		if l.Unit == model.Per1KPromptTokens && l.Amount != 3000 {
			t.Fatalf("the admission catalog reads the sell price (3000), got %d", l.Amount)
		}
	}
	// The legacy readiness check no longer judges provider_models.pricing.
	if err := versioned.checkPricingReadiness(ctx, &config.Config{BillingMode: config.BillingModeAuthority, PriceSource: "offerings"}); err != nil {
		t.Fatalf("readiness under offerings: %v", err)
	}
	if len(repo.writes) != 0 || !row.Active {
		t.Fatalf("readiness under offerings must not deactivate a row priced by its versions: writes=%v active=%v", repo.writes, row.Active)
	}
}

func TestPriceSourceUnknownOrUnsetRunsLegacy(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	d := priceSourceInitializer(versionRepo{}, linkedRow(1, 100, "vendor/a"))
	for _, value := range []string{"", "legacy", "offering"} {
		if err := d.installPriceSource(context.Background(), &config.Config{PriceSource: value}); err != nil {
			t.Fatalf("%q: %v", value, err)
		}
		if pricesource.Current().Mode() != pricesource.Legacy {
			t.Fatalf("%q: mode = %s; want legacy", value, pricesource.Current().Mode())
		}
	}
	bare := &DataInitializer{}
	if err := bare.installPriceSource(context.Background(), &config.Config{PriceSource: "offerings", CatalogSyncMode: "inbox"}); err == nil {
		t.Fatal("offerings without the resolver and repositories wired must fail boot")
	}
}

// TestPriceSourceOfferingsNeedsInboxSync: legacy
// provider sync could publish a routable offering with no price versions
// after the preflight passed, so PRICE_SOURCE=offerings refuses to boot
// unless sync runs in inbox mode, however ready the catalog is.
func TestPriceSourceOfferingsNeedsInboxSync(t *testing.T) {
	t.Cleanup(func() { pricesource.Install(nil) })
	sell := model.Pricing{Lines: []model.PriceLine{{Unit: model.Per1KPromptTokens, Amount: 3000}, {Unit: model.Per1KCompletionTokens, Amount: 15000}}}
	prices := versionRepo{
		sells: map[uint][]model.SellPriceVersion{100: {{ID: 5, ModelCatalogID: 100, Price: sell}}},
		costs: map[uint][]model.CostVersion{1: {{ID: 6, ProviderModelID: 1, Price: sell, Source: model.CostSourceLegacy}}},
	}
	ready := priceSourceInitializer(prices, linkedRow(1, 100, "vendor/a"))
	for _, mode := range []string{"", "legacy"} {
		err := ready.installPriceSource(context.Background(), &config.Config{PriceSource: "offerings", CatalogSyncMode: mode})
		if err == nil || !strings.Contains(err.Error(), "CATALOG_SYNC_MODE=inbox") {
			t.Fatalf("sync mode %q: err = %v; want the inbox refusal", mode, err)
		}
		if pricesource.Current().Mode() != pricesource.Legacy {
			t.Fatalf("sync mode %q installed %s", mode, pricesource.Current().Mode())
		}
	}
	if err := ready.installPriceSource(context.Background(), &config.Config{PriceSource: "shadow"}); err != nil {
		t.Fatalf("shadow does not need inbox sync: %v", err)
	}
	if err := ready.installPriceSource(context.Background(), &config.Config{PriceSource: "offerings", CatalogSyncMode: "inbox"}); err != nil {
		t.Fatalf("offerings with inbox sync over a ready catalog: %v", err)
	}
}
