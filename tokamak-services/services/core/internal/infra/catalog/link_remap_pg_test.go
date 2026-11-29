package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/utils/httpclients/chat"
)

// hookedOfferings runs afterProviderRead once, right after inbox sync reads
// the provider's offerings and before it links discovered rows to them: the
// window an admin remap can commit in.
type hookedOfferings struct {
	domainmodel.ProviderModelRepository
	mu                sync.Mutex
	afterProviderRead func()
}

func (r *hookedOfferings) FindByFilter(ctx context.Context, f domainmodel.ProviderModelFilter, p *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	rows, err := r.ProviderModelRepository.FindByFilter(ctx, f, p)
	if err != nil || f.ProviderID == nil || f.IDs != nil {
		return rows, err
	}
	r.mu.Lock()
	hook := r.afterProviderRead
	r.afterProviderRead = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return rows, err
}

// hookedDiscovery runs afterList once, right after inbox sync reads the
// provider's discovered rows and before it reads the provider's offerings:
// the window in which an admin remap leaves the two reads naming different
// upstream ids for one offering.
type hookedDiscovery struct {
	domainmodel.DiscoveryRepository
	mu        sync.Mutex
	afterList func()
}

func (r *hookedDiscovery) ListByProvider(ctx context.Context, providerID uint) ([]domainmodel.DiscoveredModel, error) {
	rows, err := r.DiscoveryRepository.ListByProvider(ctx, providerID)
	if err != nil {
		return rows, err
	}
	r.mu.Lock()
	hook := r.afterList
	r.afterList = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
	return rows, err
}

// pidCatalogs records the backend PID of the transaction that takes a model
// lock, just before it takes it: the link's backend, for a test that checks
// that this backend, not just any, waits for a lock.
type pidCatalogs struct {
	domainmodel.ModelCatalogRepository
	tdb *transaction.Database
	pid atomic.Int64
}

func (c *pidCatalogs) LockForUpdate(ctx context.Context, id uint) error {
	var pid int64
	if err := c.tdb.GetTx(ctx).Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error; err != nil {
		return err
	}
	c.pid.Store(pid)
	return c.ModelCatalogRepository.LockForUpdate(ctx, id)
}

// linkRace is one offering, forwarding m-v1, of a model on an active custom
// provider, with two open discovered rows: m-v1, which sync will link to the
// offering, and m-v2, the id an admin remaps the offering to.
type linkRace struct {
	db        *gorm.DB
	sync      *domainmodel.ProviderService
	offerings *hookedOfferings
	discovery *hookedDiscovery
	locks     *pidCatalogs
	provider  *domainmodel.Provider
	modelID   uint
	pmID      uint
	rows      map[string]uint
}

func newLinkRace(t *testing.T) (*linkRace, func(ctx context.Context) error) {
	t.Helper()
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()
	tdb := transaction.NewDatabase(db)

	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_link', 'custom', 'Link', true) RETURNING id`).Scan(&providerID).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/link", ModelDisplayName: "Link"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Discovery.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: providerID, UpstreamModelID: "m-v1"}, {ProviderID: providerID, UpstreamModelID: "m-v2"},
	}))
	found, err := repos.Discovery.ListByProvider(ctx, providerID)
	require.NoError(t, err)
	rows := map[string]uint{}
	for _, d := range found {
		rows[d.UpstreamModelID] = d.ID
	}
	pm, err := svc.MapDiscovered(ctx, "", model.ID, rows["m-v1"], false, "add")
	require.NoError(t, err)
	// The offering predates discovery: its row is open, for sync to link.
	require.NoError(t, db.Exec(`UPDATE provider_discovered_models SET provider_model_id = NULL WHERE id = ?`, rows["m-v1"]).Error)

	offerings := &hookedOfferings{ProviderModelRepository: modelrepo.NewProviderModelGormRepository(tdb)}
	catalogs := modelrepo.NewModelCatalogGormRepository(tdb)
	locks := &pidCatalogs{ModelCatalogRepository: catalogs, tdb: tdb}
	discovery := &hookedDiscovery{DiscoveryRepository: modelrepo.NewDiscoveryRepository(tdb)}
	syncSvc := domainmodel.NewProviderServiceWithSync(modelrepo.NewProviderGormRepository(tdb),
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil,
		domainmodel.InboxSync{
			Mode: domainmodel.CatalogSyncInbox, Discovery: discovery, Prices: modelrepo.NewOfferingPriceRepository(tdb),
			Offerings: offerings, Catalogs: locks, Tx: NewSyncTx(tdb),
			Stamps: modelrepo.NewProviderSyncStamps(tdb), SyncInterval: time.Hour,
		})
	provider, err := modelrepo.NewProviderGormRepository(tdb).FindByID(ctx, providerID)
	require.NoError(t, err)
	r := &linkRace{db: db, sync: syncSvc, offerings: offerings, discovery: discovery, locks: locks, provider: provider, modelID: model.ID, pmID: pm.ID, rows: rows}
	remap := func(ctx context.Context) error {
		_, err := svc.RemapDiscovered(ctx, "", model.ID, rows["m-v2"], pm.ID, "renamed")
		return err
	}
	return r, remap
}

// listing lists m-v1 with a reported price, m-v2 without one.
func (r *linkRace) listing() []chat.Model {
	return []chat.Model{
		{ID: "m-v1", Raw: map[string]any{"id": "m-v1", "pricing": map[string]any{
			"lines": []any{map[string]any{"unit": string(domainmodel.Per1KPromptTokens), "amount": 3.0}},
		}}},
		{ID: "m-v2", Raw: map[string]any{"id": "m-v2"}},
	}
}

// requireOnlyTheRemap checks the offering forwards m-v2, only the m-v2 row
// maps to it, and no synced cost was appended to it.
func (r *linkRace) requireOnlyTheRemap(t *testing.T) {
	t.Helper()
	var upstream string
	require.NoError(t, r.db.Raw(`SELECT provider_original_model_id FROM provider_models WHERE id = ?`, r.pmID).Scan(&upstream).Error)
	require.Equal(t, "m-v2", upstream)
	var mapped []uint
	require.NoError(t, r.db.Raw(`SELECT id FROM provider_discovered_models WHERE provider_model_id = ? ORDER BY id`, r.pmID).Scan(&mapped).Error)
	require.Equal(t, []uint{r.rows["m-v2"]}, mapped, "no second row maps to the remapped offering")
	var costs int64
	require.NoError(t, r.db.Raw(`SELECT count(*) FROM offering_costs WHERE provider_model_id = ? AND source = ?`, r.pmID, string(domainmodel.CostSourceSynced)).Scan(&costs).Error)
	require.Zero(t, costs, "m-v1's reported price is not recorded for the remapped offering")
}

// An admin remap commits after inbox sync read the provider's offerings and
// before it links the m-v1 row to the offering that then forwarded m-v1. The
// link rereads the offering under the model's lock and skips it, so the
// remapped offering keeps exactly one row, m-v2's, and a later sync that
// lists m-v1 with a price appends no cost to it.
func TestInboxLinkSkipsAnOfferingRemappedAfterTheReadPostgres(t *testing.T) {
	r, remap := newLinkRace(t)
	ctx := context.Background()
	r.offerings.afterProviderRead = func() { require.NoError(t, remap(ctx)) }

	_, err := r.sync.SyncProviderModelsWithOptions(ctx, r.provider, r.sync.ListingStart(), r.listing(), false)
	require.NoError(t, err)
	r.requireOnlyTheRemap(t)

	_, err = r.sync.SyncProviderModelsWithOptions(ctx, r.provider, r.sync.ListingStart(), r.listing(), false)
	require.NoError(t, err)
	r.requireOnlyTheRemap(t)
}

// An admin remap holds the model's lock, uncommitted, when inbox sync links
// the m-v1 row: the link waits for the lock (the link transaction's backend
// blocked by the remap's, per pg_blocking_pids) instead of
// reading the offering's old upstream id from the remap's uncommitted state,
// and once the remap commits it sees m-v2 and skips the row.
func TestInboxLinkWaitsForAnInFlightRemapPostgres(t *testing.T) {
	r, _ := newLinkRace(t)
	ctx := context.Background()

	// The remap's writes, as RemapDiscovered makes them, in a transaction the
	// test commits once the link is seen waiting.
	admin := r.db.Begin()
	require.NoError(t, admin.Error)
	committed := false
	t.Cleanup(func() {
		if !committed {
			admin.Rollback()
		}
	})
	var adminPID int64
	require.NoError(t, admin.Raw(`SELECT pg_backend_pid()`).Scan(&adminPID).Error)
	// An unrelated backend waits for an advisory lock the remap's backend
	// also holds, so a check for any backend the remap blocks would pass
	// without the link waiting. It waits on another lock than
	// the model row: a second waiter on that row would queue ahead of the
	// link and become the link's blocker instead of the remap.
	waiterDone := make(chan struct{})
	startWaiter := func() {
		defer close(waiterDone)
		if err := r.db.Exec(`SELECT pg_advisory_lock(666), pg_advisory_unlock(666)`).Error; err != nil {
			t.Errorf("the unrelated waiter: %v", err)
		}
	}
	// It runs on the sync's goroutine, so it reports with t.Errorf.
	r.offerings.afterProviderRead = func() {
		var locked []uint
		if err := admin.Raw(`SELECT id FROM model_catalogs WHERE id = ? FOR UPDATE`, r.modelID).Scan(&locked).Error; err != nil {
			t.Errorf("lock the model: %v", err)
		}
		if err := admin.Exec(`SELECT pg_advisory_xact_lock(666)`).Error; err != nil {
			t.Errorf("take the advisory lock: %v", err)
		}
		go startWaiter()
		if err := admin.Exec(`UPDATE provider_models SET provider_original_model_id = 'm-v2' WHERE id = ?`, r.pmID).Error; err != nil {
			t.Errorf("remap the offering: %v", err)
		}
		if err := admin.Exec(`UPDATE provider_discovered_models SET provider_model_id = ? WHERE id = ?`, r.pmID, r.rows["m-v2"]).Error; err != nil {
			t.Errorf("map the m-v2 row: %v", err)
		}
	}

	done := make(chan error, 1)
	go func() {
		_, err := r.sync.SyncProviderModelsWithOptions(ctx, r.provider, r.sync.ListingStart(), r.listing(), false)
		done <- err
	}()

	deadline := time.After(30 * time.Second)
	for waiting := false; !waiting; {
		select {
		case err := <-done:
			t.Fatalf("the link finished (err %v) while the remap held the model lock: it did not wait for it", err)
		case <-deadline:
			t.Fatal("the link never waited for the remap's model lock")
		case <-time.After(20 * time.Millisecond):
			// Only the link's own backend, blocked by the remap's backend,
			// counts; the unrelated waiter does not.
			linkPID := r.locks.pid.Load()
			if linkPID == 0 {
				continue
			}
			require.NoError(t, r.db.Raw(`SELECT ?::int = ANY(pg_blocking_pids(?::int))`, adminPID, linkPID).Scan(&waiting).Error)
		}
	}
	require.NoError(t, admin.Commit().Error)
	committed = true
	select {
	case <-waiterDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the unrelated waiter did not finish after the remap committed")
	}

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the link did not finish after the remap committed")
	}
	r.requireOnlyTheRemap(t)
}

// The offering forwards m-v1 and the m-v1 row maps to it. An admin remap to
// m-v2 commits after inbox sync read the discovered rows and before it read
// the offerings, so sync's older read still maps the m-v1 row to an offering
// its newer read shows forwarding m-v2. The plan drops that row's evidence:
// m-v1's reported price is not appended as the offering's synced cost (the
// locked recheck alone would pass, the offering still forwarding m-v2), and
// a full sync that lists m-v2 but not m-v1 counts no miss for it.
func TestInboxSyncDropsARowRemappedBetweenTheReadsPostgres(t *testing.T) {
	for name, tc := range map[string]struct {
		listing func(r *linkRace) []chat.Model
	}{
		"m-v1 listed with a price": {listing: (*linkRace).listing},
		"m-v1 no longer listed": {listing: func(*linkRace) []chat.Model {
			return []chat.Model{{ID: "m-v2", Raw: map[string]any{"id": "m-v2"}}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r, remap := newLinkRace(t)
			ctx := context.Background()
			// The offering's m-v1 row is mapped, as MapDiscovered left it.
			require.NoError(t, r.db.Exec(`UPDATE provider_discovered_models SET provider_model_id = ? WHERE id = ?`, r.pmID, r.rows["m-v1"]).Error)
			remapped := false
			r.discovery.afterList = func() {
				require.NoError(t, remap(ctx))
				remapped = true
			}

			_, err := r.sync.SyncProviderModelsWithOptions(ctx, r.provider, r.sync.ListingStart(), tc.listing(r), false)
			require.NoError(t, err)
			require.True(t, remapped, "the remap ran between the two reads")
			r.requireOnlyTheRemap(t)
			var missed int
			require.NoError(t, r.db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, r.pmID).Scan(&missed).Error)
			require.Zero(t, missed, "m-v1's absence is no miss of an offering forwarding the listed m-v2")
		})
	}
}
