package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/config"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	"tokamak/core/internal/infra/inference"
)

// remoteUpstream is the provider bootstrap's upstream: it lists the one
// model id "boot" and counts the listings it served.
func remoteUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var listings atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listings.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"boot","object":"model"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &listings
}

// bootCatalog is a live model served by one offering of the configured
// bootstrap provider ("Remote LLM Provider"), which is INACTIVE: the
// offering is not routable, and it has a sell version but no cost version,
// so it is unpriced for PRICE_SOURCE=offerings once it becomes routable.
func bootCatalog(t *testing.T, h *pgInstall) (providerID uint, offeringPublicID string) {
	t.Helper()
	ctx := context.Background()
	providerID = h.provider(t, "prov_remote", model.ProviderCustom, "Remote LLM Provider", `{}`)
	require.NoError(t, h.db.Exec(`UPDATE providers SET active = false WHERE id = ?`, providerID).Error)
	m := &model.ModelCatalog{PublicID: "acme/boot", ModelDisplayName: "Boot"}
	require.NoError(t, h.repos.Catalogs.Create(ctx, m))
	require.NoError(t, h.repos.Catalogs.SetLifecycle(ctx, m.ID, model.LifecycleLive))
	sell := model.Pricing{Lines: []model.PriceLine{usd(model.Per1KPromptTokens, 3000), usd(model.Per1KCompletionTokens, 15000)}}
	pm := &model.ProviderModel{PublicID: "pmdl_boot_order", ProviderID: providerID, Kind: model.ProviderCustom, ModelCatalogID: &m.ID,
		ModelPublicID: "acme/boot", ModelDisplayName: "Boot", ProviderOriginalModelID: "boot", Active: true, Pricing: sell}
	require.NoError(t, h.repos.Offerings.Create(ctx, pm))
	_, err := h.repos.Prices.AppendSell(ctx, model.SellPriceVersion{ModelCatalogID: m.ID, Price: sell, Reason: "launch"})
	require.NoError(t, err)
	return providerID, pm.PublicID
}

func (h *pgInstall) providerActive(t *testing.T, id uint) bool {
	t.Helper()
	var active bool
	require.NoError(t, h.db.Raw(`SELECT active FROM providers WHERE id = ?`, id).Scan(&active).Error)
	return active
}

// TestInstallPreflightSeesWhatABootTimeWriterPublishedPostgres: the provider bootstrap, a boot-time writer,
// re-activates the configured provider and so makes its unpriced offering
// routable; the PRICE_SOURCE=offerings preflight runs after it, sees that
// offering and refuses boot naming it. A preflight run before the writers
// would have passed (nothing was routable yet).
func TestInstallPreflightSeesWhatABootTimeWriterPublishedPostgres(t *testing.T) {
	resetPricingHooks(t)
	t.Cleanup(func() { pricesource.Install(nil) })
	srv, listings := remoteUpstream(t)
	loadConfig(t, map[string]string{"PRICE_SOURCE": "offerings", "CATALOG_SYNC_MODE": "inbox", "REMOTE_LLM_PROVIDER_URL": srv.URL})
	h := newPGInstall(t)
	providerID, offering := bootCatalog(t, h)

	d := h.initializer(offeringprice.NewResolver(h.repos.Prices)).withOfferings(h)
	d.InferenceProvider = inference.NewInferenceProvider(config.GetGlobal())
	err := d.Install(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), offering, "the preflight judged the offering the bootstrap made routable")
	require.Contains(t, err.Error(), pricesource.ProblemNoCost)
	require.True(t, h.providerActive(t, providerID), "the writer ran first")
	require.Positive(t, listings.Load(), "and synced its listing")
	require.Equal(t, pricesource.Legacy, pricesource.Current().Mode(), "a refused boot installs nothing")
}

// TestInstallRefusesAnInvalidPriceSourceBeforeAnyWriterPostgres: PRICE_SOURCE=offerings with legacy catalog sync is refused
// before any boot-time writer runs, so the refused boot leaves the catalog
// as it was: the provider bootstrap neither re-activated its provider nor
// fetched a listing.
func TestInstallRefusesAnInvalidPriceSourceBeforeAnyWriterPostgres(t *testing.T) {
	resetPricingHooks(t)
	t.Cleanup(func() { pricesource.Install(nil) })
	srv, listings := remoteUpstream(t)
	loadConfig(t, map[string]string{"PRICE_SOURCE": "offerings", "CATALOG_SYNC_MODE": "legacy", "REMOTE_LLM_PROVIDER_URL": srv.URL})
	h := newPGInstall(t)
	providerID, _ := bootCatalog(t, h)

	d := h.initializer(offeringprice.NewResolver(h.repos.Prices)).withOfferings(h)
	d.InferenceProvider = inference.NewInferenceProvider(config.GetGlobal())
	err := d.Install(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "CATALOG_SYNC_MODE=inbox")
	require.False(t, h.providerActive(t, providerID), "no writer ran")
	require.Zero(t, listings.Load(), "no listing was fetched")
}
