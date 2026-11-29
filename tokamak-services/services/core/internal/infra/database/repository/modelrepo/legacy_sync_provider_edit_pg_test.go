package modelrepo

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/utils/httpclients/chat"
)

// pausingOfferings holds the legacy sync at its first provider-scoped read of
// the provider's offerings, after the caller has read the provider, until
// release is closed.
type pausingOfferings struct {
	domainmodel.ProviderModelRepository
	once    sync.Once
	paused  chan struct{}
	release chan struct{}
}

func (p *pausingOfferings) FindByFilter(ctx context.Context, filter domainmodel.ProviderModelFilter, pagination *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	if filter.ProviderID != nil && filter.Active == nil {
		p.once.Do(func() {
			close(p.paused)
			<-p.release
		})
	}
	return p.ProviderModelRepository.FindByFilter(ctx, filter, pagination)
}

// An operator's auto-enable edit, committed through the provider update path
// while a legacy sync that read the provider earlier is still running,
// survives the sync: legacy sync records last_synced_at alone and never
// writes back the provider it read.
func TestLegacySyncKeepsAProviderEditCommittedDuringTheSyncPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET kind = 'custom', active = true,
	    metadata = '{"auto_enable_new_models":"true"}'::jsonb WHERE id = ?`, providerID).Error)

	catalogs := NewModelCatalogGormRepository(tx)
	hooked := &pausingOfferings{ProviderModelRepository: NewProviderModelGormRepository(tx),
		paused: make(chan struct{}), release: make(chan struct{})}
	providers := NewProviderGormRepository(tx)
	syncSvc := domainmodel.NewProviderServiceWithSync(providers,
		domainmodel.NewProviderModelService(hooked, catalogs), domainmodel.NewModelCatalogService(catalogs), nil,
		domainmodel.InboxSync{Mode: domainmodel.CatalogSyncLegacy, Stamps: NewProviderSyncStamps(tx)})
	editSvc := domainmodel.NewProviderService(providers,
		domainmodel.NewProviderModelService(NewProviderModelGormRepository(tx), catalogs), domainmodel.NewModelCatalogService(catalogs), nil)

	stale, err := providers.FindByID(ctx, providerID)
	require.NoError(t, err)
	require.Equal(t, "true", stale.Metadata["auto_enable_new_models"])

	synced := make(chan error, 1)
	go func() {
		_, err := syncSvc.SyncProviderModelsWithOptions(ctx, stale, syncSvc.ListingStart(),
			[]chat.Model{{ID: "legacy-one", Raw: map[string]any{"id": "legacy-one"}}}, false)
		synced <- err
	}()
	select {
	case <-hooked.paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the legacy sync never reached its offerings read")
	}

	fresh, err := providers.FindByID(ctx, providerID)
	require.NoError(t, err)
	_, err = editSvc.UpdateProvider(ctx, fresh, domainmodel.UpdateProviderInput{
		Metadata: &map[string]string{"auto_enable_new_models": "false"}})
	require.NoError(t, err)

	close(hooked.release)
	select {
	case err := <-synced:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the legacy sync did not finish after it was released")
	}

	var row struct {
		AutoEnable string
		Recent     bool
	}
	require.NoError(t, db.Raw(`SELECT metadata->>'auto_enable_new_models' AS auto_enable,
	    last_synced_at > now() - interval '1 minute' AS recent FROM providers WHERE id = ?`, providerID).Scan(&row).Error)
	require.Equal(t, "false", row.AutoEnable, "the sync must not write back the provider it read")
	require.True(t, row.Recent, "the sync still records last_synced_at")
}
