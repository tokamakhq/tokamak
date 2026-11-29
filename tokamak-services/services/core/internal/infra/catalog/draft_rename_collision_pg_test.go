package catalog

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

// draftWithOffering creates a draft model publicID and one offering of it
// under providerID keyed key.
func draftWithOffering(t *testing.T, repos catalogadmin.Repos, providerID uint, publicID, key, offeringID string) (*domainmodel.ModelCatalog, *domainmodel.ProviderModel) {
	t.Helper()
	ctx := context.Background()
	m := &domainmodel.ModelCatalog{PublicID: publicID, ModelDisplayName: "Draft"}
	require.NoError(t, repos.Catalogs.Create(ctx, m))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleDraft))
	return m, addOffering(t, repos, providerID, m.ID, key, offeringID)
}

func addOffering(t *testing.T, repos catalogadmin.Repos, providerID, modelID uint, key, offeringID string) *domainmodel.ProviderModel {
	t.Helper()
	pm := &domainmodel.ProviderModel{
		PublicID: offeringID, ProviderID: providerID, Kind: domainmodel.ProviderOpenAI, ModelCatalogID: &modelID,
		ModelPublicID: key, ModelDisplayName: "Draft", ProviderOriginalModelID: key, Active: true,
	}
	require.NoError(t, repos.Offerings.Create(context.Background(), pm))
	return pm
}

func requireKeys(t *testing.T, db *gorm.DB, want map[uint]string) {
	t.Helper()
	for id, key := range want {
		var got string
		require.NoError(t, db.Raw(`SELECT model_public_id FROM provider_models WHERE id = ?`, id).Scan(&got).Error)
		require.Equal(t, key, got, "offering %d", id)
	}
}

// Legacy sync linked two upstream ids of one provider, keyed differently,
// to one draft. A rename would give both (provider_id, new id), which
// ux_provider_model_public_id refuses: the rename is a 409 naming both
// offerings and writes nothing.
func TestDraftRenameRefusesTwoOfferingsOfOneProviderPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_collide','openai','A') RETURNING id`).Scan(&providerID).Error)
	m, a := draftWithOffering(t, repos, providerID, "acme/draft", "acme/draft", "pmdl_collide_1")
	b := addOffering(t, repos, providerID, m.ID, "draft-legacy", "pmdl_collide_2")

	newID := "acme/renamed"
	_, err := svc.UpdateModel(ctx, "", m.ID, catalogadmin.ModelAttributes{PublicID: &newID}, "rename")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "error %v; want 409", err)
	require.Contains(t, err.Error(), "delete one of them")
	requireKeys(t, db, map[uint]string{a.ID: "acme/draft", b.ID: "draft-legacy"})
	var stored string
	require.NoError(t, db.Raw(`SELECT public_id FROM model_catalogs WHERE id = ?`, m.ID).Scan(&stored).Error)
	require.Equal(t, "acme/draft", stored)
}

// A soft-deleted offering still holds its (provider_id, model_public_id) in
// ux_provider_model_public_id, and the name checks read live rows only: a
// rename onto its key is the unique violation itself, answered as a 409, not
// a 500.
func TestDraftRenameOntoADeletedOfferingsKeyIsAConflictPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_deleted','openai','A') RETURNING id`).Scan(&providerID).Error)
	m, a := draftWithOffering(t, repos, providerID, "acme/draft", "acme/draft", "pmdl_deleted_1")
	_, gone := draftWithOffering(t, repos, providerID, "acme/old", "acme/renamed", "pmdl_deleted_2")
	require.NoError(t, db.Exec(`UPDATE provider_models SET deleted_at = now() WHERE id = ?`, gone.ID).Error)

	newID := "acme/renamed"
	_, err := svc.UpdateModel(ctx, "", m.ID, catalogadmin.ModelAttributes{PublicID: &newID}, "rename")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "error %v; want 409", err)
	requireKeys(t, db, map[uint]string{a.ID: "acme/draft"})
}
