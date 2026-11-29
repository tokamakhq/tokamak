package catalog

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
)

// Legacy sync reads a filled draft by its public id, an admin renames the
// draft, and the sync then refreshes the row from the struct it read, by
// numeric id, as UpsertCatalog does. The refresh never writes public_id, so
// the committed rename stands beside the offerings it re-keyed; the
// refreshed columns are still written.
func TestLegacyRefreshCannotRestoreARenamedDraftsIDPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	m := &domainmodel.ModelCatalog{PublicID: "acme/stale", ModelDisplayName: "M", Status: domainmodel.ModelCatalogStatusFilled}
	require.NoError(t, repos.Catalogs.Create(ctx, m))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleDraft))
	var provider uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_stale', 'openai', 'P') RETURNING id`).Scan(&provider).Error)
	model := m.ID
	pm := &domainmodel.ProviderModel{
		PublicID: "pmdl_stale", ProviderID: provider, Kind: domainmodel.ProviderOpenAI, ModelCatalogID: &model,
		ModelPublicID: m.PublicID, ModelDisplayName: "M", ProviderOriginalModelID: "stale", Active: true,
	}
	require.NoError(t, repos.Offerings.Create(ctx, pm))

	stale, err := repos.Catalogs.FindByPublicID(ctx, "acme/stale")
	require.NoError(t, err)
	require.Equal(t, domainmodel.ModelCatalogStatusFilled, stale.Status)

	newID := "acme/fresh"
	_, err = svc.UpdateModel(ctx, "", m.ID, catalogadmin.ModelAttributes{PublicID: &newID}, "rename")
	require.NoError(t, err)

	synced := time.Now().UTC().Truncate(time.Second)
	stale.LastSyncedAt = &synced
	stale.ModelDisplayName = "Refreshed by sync"
	require.NoError(t, repos.Catalogs.Update(ctx, stale))

	var row struct {
		PublicID         string
		ModelDisplayName string
	}
	require.NoError(t, db.Raw(`SELECT public_id, model_display_name FROM model_catalogs WHERE id = ?`, m.ID).Scan(&row).Error)
	require.Equal(t, newID, row.PublicID, "the stale refresh restored the old id")
	require.Equal(t, "Refreshed by sync", row.ModelDisplayName, "the refresh no longer writes its own columns")
	var key string
	require.NoError(t, db.Raw(`SELECT model_public_id FROM provider_models WHERE id = ?`, pm.ID).Scan(&key).Error)
	require.Equal(t, newID, key)
	found, err := repos.Catalogs.FindByPublicID(ctx, newID)
	require.NoError(t, err)
	require.Equal(t, m.ID, found.ID, fmt.Sprintf("%q resolves to model %d", newID, found.ID))
}
