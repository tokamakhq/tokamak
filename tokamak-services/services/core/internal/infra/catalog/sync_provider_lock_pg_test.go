package catalog

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/utils/httpclients/chat"
)

// hookedProviders runs aroundActiveRead once, with the sync's transaction
// context, when inbox sync reads its siblings' provider state under the
// model lock: before the read when before is set, else right after it,
// before the pause decision.
type hookedProviders struct {
	domainmodel.ProviderRepository
	mu               sync.Mutex
	before           bool
	aroundActiveRead func(ctx context.Context)
}

func (r *hookedProviders) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	r.mu.Lock()
	hook := r.aroundActiveRead
	r.aroundActiveRead = nil
	r.mu.Unlock()
	if hook != nil && r.before {
		hook(ctx)
	}
	active, err := r.ProviderRepository.ActiveForShare(ctx, ids)
	if hook != nil && !r.before {
		hook(ctx)
	}
	return active, err
}

// providerRace is one model key, acme/race, served by two active, billable
// offerings: gone, the cheaper, on the provider being synced, missed once
// already, and backup on a second provider. A sync that misses gone again
// may pause it only while backup's provider is active.
type providerRace struct {
	db        *gorm.DB
	sync      *domainmodel.ProviderService
	providers *hookedProviders
	synced    *domainmodel.Provider
	backup    *domainmodel.Provider
	goneID    uint
}

func newProviderRace(t *testing.T) *providerRace {
	t.Helper()
	_, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	tdb := transaction.NewDatabase(db)

	var p1, p2 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_race_synced', 'custom', 'Synced', true) RETURNING id`).Scan(&p1).Error)
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_race_backup', 'custom', 'Backup', true) RETURNING id`).Scan(&p2).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/race", ModelDisplayName: "Race"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	complete := func(amount domainmodel.MicroUSD) domainmodel.Pricing {
		return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: amount, Currency: "USD"},
			{Unit: domainmodel.Per1KCompletionTokens, Amount: amount, Currency: "USD"}}}
	}
	ids := []uint{}
	for i, tc := range []struct {
		provider uint
		upstream string
		price    domainmodel.MicroUSD
	}{{p1, "m-gone", 1}, {p2, "m-backup", 5}} {
		pm := &domainmodel.ProviderModel{
			PublicID: fmt.Sprintf("pmdl_race_%d", i), ProviderID: tc.provider, Kind: domainmodel.ProviderCustom,
			ModelCatalogID: &model.ID, ModelPublicID: "acme/race", ModelDisplayName: "Race", ProviderOriginalModelID: tc.upstream,
			Active: true, Pricing: complete(tc.price),
		}
		require.NoError(t, repos.Offerings.Create(ctx, pm))
		ids = append(ids, pm.ID)
	}
	require.NoError(t, db.Exec(`UPDATE provider_models SET missed_syncs = 1 WHERE id = ?`, ids[0]).Error)

	providerRepo := &hookedProviders{ProviderRepository: modelrepo.NewProviderGormRepository(tdb)}
	offerings := modelrepo.NewProviderModelGormRepository(tdb)
	catalogs := modelrepo.NewModelCatalogGormRepository(tdb)
	syncSvc := domainmodel.NewProviderServiceWithSync(providerRepo,
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil,
		domainmodel.InboxSync{
			Mode: domainmodel.CatalogSyncInbox, Discovery: modelrepo.NewDiscoveryRepository(tdb), Prices: modelrepo.NewOfferingPriceRepository(tdb),
			Offerings: offerings, Catalogs: catalogs, Tx: NewSyncTx(tdb),
			Stamps: modelrepo.NewProviderSyncStamps(tdb), SyncInterval: time.Hour,
		})
	synced, err := providerRepo.FindByID(ctx, p1)
	require.NoError(t, err)
	backup, err := providerRepo.FindByID(ctx, p2)
	require.NoError(t, err)
	return &providerRace{db: db, sync: syncSvc, providers: providerRepo, synced: synced, backup: backup, goneID: ids[0]}
}

// syncWithoutGone runs a full sync of the synced provider that lists
// another model, so gone misses its second sync.
func (r *providerRace) syncWithoutGone(t *testing.T) {
	t.Helper()
	_, err := r.sync.SyncProviderModelsWithOptions(context.Background(), r.synced, r.sync.ListingStart(), []chat.Model{{ID: "other", Raw: map[string]any{"id": "other"}}}, false)
	require.NoError(t, err)
}

// disableBackup disables the backup provider through the provider update
// path an administrator uses (it also deactivates the provider's offerings).
func (r *providerRace) disableBackup() error {
	off := false
	_, err := r.sync.UpdateProvider(context.Background(), r.backup, domainmodel.UpdateProviderInput{Active: &off})
	return err
}

// disableBackupRecordingPID is disableBackup in a transaction of its own,
// so the backend that runs its UPDATE is known: it stores that backend's
// PID in pid before the update.
func (r *providerRace) disableBackupRecordingPID(pid *atomic.Int64) error {
	tx := r.db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	var p int64
	if err := tx.Raw(`SELECT pg_backend_pid()`).Scan(&p).Error; err != nil {
		tx.Rollback()
		return err
	}
	pid.Store(p)
	off := false
	if _, err := r.sync.UpdateProvider(transaction.WithTx(context.Background(), tx), r.backup, domainmodel.UpdateProviderInput{Active: &off}); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

func (r *providerRace) gonePaused(t *testing.T) bool {
	t.Helper()
	var paused int64
	require.NoError(t, r.db.Raw(`SELECT count(*) FROM provider_models WHERE id = ? AND paused_at IS NOT NULL`, r.goneID).Scan(&paused).Error)
	return paused == 1
}

// The backup provider is disabled after the sync planned its misses and
// took the model lock but before it read the providers: the read, under the
// lock, sees the disable, routing would have no offering left for the key,
// and the sync leaves gone running instead of pausing it.
func TestInboxPauseSeesAProviderDisabledBeforeItsReadPostgres(t *testing.T) {
	r := newProviderRace(t)
	r.providers.before = true
	r.providers.aroundActiveRead = func(context.Context) {
		if err := r.disableBackup(); err != nil {
			t.Errorf("disable the backup provider: %v", err)
		}
	}
	r.syncWithoutGone(t)
	require.False(t, r.gonePaused(t), "with the backup provider disabled, pausing gone would leave the key unserved")
}

// The backup provider is disabled while the sync decides, right after it
// read the providers: the provider update must wait for the sync's
// transaction (its FOR SHARE read blocks the UPDATE), so the pause is
// decided on a provider state no disable has overtaken. Without the lock the
// disable commits first and the sync pauses gone on the stale state that
// backup still serves the key.
func TestInboxPauseHoldsOffAConcurrentProviderDisablePostgres(t *testing.T) {
	r := newProviderRace(t)
	disabled := make(chan error, 1)
	waiterDone := make(chan struct{})
	var disablePID atomic.Int64
	var committedFirst, waited bool
	r.providers.aroundActiveRead = func(ctx context.Context) {
		tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB)
		if !ok {
			t.Errorf("the provider read ran outside the sync's transaction")
			close(waiterDone)
			return
		}
		var syncPID int64
		if err := tx.Raw(`SELECT pg_backend_pid()`).Scan(&syncPID).Error; err != nil {
			t.Errorf("read the sync's backend: %v", err)
			close(waiterDone)
			return
		}
		// An unrelated backend waits for an advisory lock the sync's backend
		// holds, so a check for any backend the sync blocks would pass
		// without the disable waiting. It waits on another
		// lock than the provider row: a second waiter on that row would
		// queue ahead of the disable and become its blocker instead.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(667)`).Error; err != nil {
			t.Errorf("take the advisory lock: %v", err)
			close(waiterDone)
			return
		}
		go func() {
			defer close(waiterDone)
			if err := r.db.Exec(`SELECT pg_advisory_lock(667), pg_advisory_unlock(667)`).Error; err != nil {
				t.Errorf("the unrelated waiter: %v", err)
			}
		}()
		go func() { disabled <- r.disableBackupRecordingPID(&disablePID) }()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			select {
			case err := <-disabled:
				disabled <- err
				committedFirst = true
				return
			default:
			}
			// Only the disabling backend, blocked by the sync's backend,
			// counts; the unrelated waiter does not.
			pid := disablePID.Load()
			if pid == 0 {
				continue
			}
			var blocked bool
			if err := r.db.Raw(`SELECT ?::int = ANY(pg_blocking_pids(?::int))`, syncPID, pid).Scan(&blocked).Error; err != nil {
				t.Errorf("read the disabling backend's blockers: %v", err)
				return
			}
			if blocked {
				waited = true
				return
			}
		}
	}
	r.syncWithoutGone(t)
	select {
	case <-waiterDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the unrelated waiter did not finish after the sync committed")
	}

	select {
	case err := <-disabled:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the provider disable never finished")
	}
	require.False(t, committedFirst, "the provider disable committed while the sync was deciding on the provider state it had read")
	require.True(t, waited, "the provider disable did not wait for the sync's transaction")
	// Decided while backup's provider was active, the pause was safe then;
	// the disable, ordered after it, is the administrator's own change.
	require.True(t, r.gonePaused(t))
	var active bool
	require.NoError(t, r.db.Raw(`SELECT active FROM providers WHERE id = ?`, r.backup.ID).Scan(&active).Error)
	require.False(t, active)
}
