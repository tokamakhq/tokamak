package catalog

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

type listedProviders []*domainmodel.Provider

func (p listedProviders) FindAllActiveProviders(context.Context) ([]*domainmodel.Provider, error) {
	return p, nil
}

// The bot's readiness scenario on PostgreSQL: a live model key with a priced
// offering A and an unpriced one B on active providers. The routed guard
// lets A be paused because admission charges B the key's model-wide rate,
// A's price included. On restart the billing readiness check, over the real
// eligibility read, must judge B at that same rate: ready, nothing to
// deactivate, rather than a catalog it reads as never priced.
func TestReadinessPricesAnEligibleRowAtThePausedRowsRatePostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var p1, p2 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_ready_a','openai','A') RETURNING id`).Scan(&p1).Error)
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_ready_b','openai','B') RETURNING id`).Scan(&p2).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/ready", ModelDisplayName: "R"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	a := &domainmodel.ProviderModel{PublicID: "pmdl_ready_a", ProviderID: p1, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: "acme/ready", ModelDisplayName: "R", ProviderOriginalModelID: "r", Active: true,
		Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 3, Currency: "USD"},
			{Unit: domainmodel.Per1KCompletionTokens, Amount: 9, Currency: "USD"}}}}
	b := &domainmodel.ProviderModel{PublicID: "pmdl_ready_b", ProviderID: p2, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: "acme/ready", ModelDisplayName: "R", ProviderOriginalModelID: "r", Active: true}
	require.NoError(t, repos.Offerings.Create(ctx, a))
	require.NoError(t, repos.Offerings.Create(ctx, b))
	require.NoError(t, db.Exec(`UPDATE provider_models SET pricing = '{"lines":[]}'::jsonb WHERE id = ?`, b.ID).Error)

	paused := true
	_, err := svc.UpdateOffering(ctx, "", a.ID, catalogadmin.OfferingChange{Paused: &paused}, "maintenance")
	require.NoError(t, err, "B borrows A's price, so the guard allows the pause")

	providers := listedProviders{{ID: p1, Active: true}, {ID: p2, Active: true}}
	report, err := pricing.CheckReadiness(ctx, providers, domainmodel.NewProviderModelService(repos.Offerings, repos.Catalogs))
	require.NoError(t, err)
	require.Equal(t, 1, report.Checked, "the paused A is no routing candidate")
	require.True(t, report.Ready(), "B is priced at the key rate; report %+v", report)
	require.False(t, report.CatalogMissing())
	require.Empty(t, report.ToDeactivate)
}

// An image offering priced per image only, as the go-live guard and Images
// admission accept it, read back from PostgreSQL by the boot readiness
// check: priced in its own dialect (domainmodel.AdmissionBillable), so an
// AUTHORITY boot neither deactivates it nor, as the only priced offering,
// refuses to start.
func TestReadinessAcceptsAnImageOnlyTariffPostgres(t *testing.T) {
	_, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var p uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_ready_img','openai','I') RETURNING id`).Scan(&p).Error)
	model := &domainmodel.ModelCatalog{PublicID: "gpt-image-1", ModelDisplayName: "Image"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	img := &domainmodel.ProviderModel{PublicID: "pmdl_ready_img", ProviderID: p, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: "gpt-image-1", ModelDisplayName: "Image", ProviderOriginalModelID: "gpt-image-1",
		Active: true, Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.PerImage, Amount: 40000, Currency: "USD"}}}}
	require.NoError(t, repos.Offerings.Create(ctx, img))

	report, err := pricing.CheckReadiness(ctx, listedProviders{{ID: p, Active: true}}, domainmodel.NewProviderModelService(repos.Offerings, repos.Catalogs))
	require.NoError(t, err)
	require.Equal(t, 1, report.Checked)
	require.True(t, report.Ready(), "a per_image tariff prices an image offering; report %+v", report)
	require.False(t, report.CatalogMissing())
	require.Empty(t, report.ToDeactivate)
}
