package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/utils/httpclients/chat"
)

// legacyRemoval is a legacy-mode sync service and a custom provider with one
// active offering, gone, of key acme/old-key forwarding upstream id old-id.
type legacyRemoval struct {
	db       *gorm.DB
	sync     *domainmodel.ProviderService
	provider *domainmodel.Provider
	model    uint
	gone     uint
}

func newLegacyRemoval(t *testing.T) legacyRemoval {
	t.Helper()
	_, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	tdb := transaction.NewDatabase(db)
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_legacy_rm', 'custom', 'Legacy', true) RETURNING id`).Scan(&providerID).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/old-key", ModelDisplayName: "Old"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	gone := &domainmodel.ProviderModel{
		PublicID: "pmdl_legacy_gone", ProviderID: providerID, Kind: domainmodel.ProviderCustom,
		ModelCatalogID: &model.ID, ModelPublicID: "acme/old-key", ModelDisplayName: "Old", ProviderOriginalModelID: "old-id",
		Active: true,
	}
	require.NoError(t, repos.Offerings.Create(ctx, gone))
	offerings := modelrepo.NewProviderModelGormRepository(tdb)
	catalogs := modelrepo.NewModelCatalogGormRepository(tdb)
	providers := modelrepo.NewProviderGormRepository(tdb)
	svc := domainmodel.NewProviderService(providers,
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil)
	provider, err := providers.FindByID(ctx, providerID)
	require.NoError(t, err)
	return legacyRemoval{db: db, sync: svc, provider: provider, model: model.ID, gone: gone.ID}
}

func (l legacyRemoval) listing(ids ...string) []chat.Model {
	out := []chat.Model{}
	for _, id := range ids {
		out = append(out, chat.Model{ID: id, Raw: map[string]any{"id": id}})
	}
	return out
}

func (l legacyRemoval) active(t *testing.T, id uint) bool {
	t.Helper()
	var active bool
	require.NoError(t, l.db.Raw(`SELECT active FROM provider_models WHERE id = ?`, id).Scan(&active).Error)
	return active
}

// Legacy sync reads gone with upstream id old-id, which the listing omits,
// while an administrator's remap of gone to the listed replacement new-id
// holds the row. The deactivation is conditional on the upstream id the
// sync judged missing: it waits for the remap's row lock, then finds the
// row no longer forwarding old-id and leaves it running. A key-wide update
// would disable the remapped offering although new-id is listed.
func TestLegacySyncDoesNotDeactivateAnOfferingRemappedAfterItsReadPostgres(t *testing.T) {
	l := newLegacyRemoval(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	remap := l.db.WithContext(ctx).Begin()
	require.NoError(t, remap.Error)
	defer remap.Rollback()
	require.NoError(t, remap.Exec(`UPDATE provider_models SET provider_original_model_id = 'new-id' WHERE id = ?`, l.gone).Error)
	var pid int64
	require.NoError(t, remap.Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error)

	done := make(chan error, 1)
	go func() {
		_, err := l.sync.SyncProviderModelsWithOptions(ctx, l.provider, l.sync.ListingStart(), l.listing("new-id"), false)
		done <- err
	}()
	waitBlockedBy(t, ctx, l.db, pid, done, "the legacy sync's deactivation")
	require.NoError(t, remap.Commit().Error)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the sync never finished")
	}
	require.True(t, l.active(t, l.gone), "remapped to the listed new-id after the sync read it: still served")
}

// The offering of key acme/old-key forwards upstream id old-id, which the
// listing no longer has, while another listing entry normalizes to its key.
// The creation loop skips that existing key, so nothing replaces old-id:
// presence is judged on the stored upstream id alone, and the sync turns the
// offering off instead of leaving requests forwarded to a missing model.
func TestLegacySyncDeactivatesARemappedOfferingWhoseUpstreamIDIsGoneAlthoughItsKeyIsListedPostgres(t *testing.T) {
	l := newLegacyRemoval(t)
	ctx := context.Background()
	require.Equal(t, "acme/old-key", domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, "acme/old-key"))

	_, err := l.sync.SyncProviderModelsWithOptions(ctx, l.provider, l.sync.ListingStart(), l.listing("acme/old-key"), false)
	require.NoError(t, err)
	require.False(t, l.active(t, l.gone), "old-id is unlisted: the offering forwarding it is no longer served")

	var rows int64
	require.NoError(t, l.db.Raw(`SELECT count(*) FROM provider_models WHERE provider_id = ? AND model_public_id = 'acme/old-key'`, l.provider.ID).Scan(&rows).Error)
	require.EqualValues(t, 1, rows, "the listed key's existing row is skipped, not duplicated")
}
