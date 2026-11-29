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

// newInboxSyncPG is an inbox-mode sync service on db's real repositories.
func newInboxSyncPG(db *gorm.DB) *domainmodel.ProviderService {
	tdb := transaction.NewDatabase(db)
	providers := modelrepo.NewProviderGormRepository(tdb)
	offerings := modelrepo.NewProviderModelGormRepository(tdb)
	catalogs := modelrepo.NewModelCatalogGormRepository(tdb)
	return domainmodel.NewProviderServiceWithSync(providers,
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil,
		domainmodel.InboxSync{
			Mode: domainmodel.CatalogSyncInbox, Discovery: modelrepo.NewDiscoveryRepository(tdb), Prices: modelrepo.NewOfferingPriceRepository(tdb),
			Offerings: offerings, Catalogs: catalogs, Tx: NewSyncTx(tdb),
			Stamps: modelrepo.NewProviderSyncStamps(tdb), SyncInterval: time.Hour,
		})
}

// A listing whose one entry reports a price with U+0000 in a unit: the
// reported price, marshalled into its own jsonb column apart from the
// sanitized raw payload, would make PostgreSQL reject the whole batch, so
// sync drops that price alone. Both models are recorded, the valid one with
// its price.
func TestInboxSyncRecordsAListingWithAReportedPriceJSONBCannotStorePostgres(t *testing.T) {
	_, _, db := newCatalogAdmin(t)
	ctx := context.Background()
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_nul_price', 'custom', 'Nul', true) RETURNING id`).Scan(&providerID).Error)
	svc := newInboxSyncPG(db)
	provider, err := modelrepo.NewProviderGormRepository(transaction.NewDatabase(db)).FindByID(ctx, providerID)
	require.NoError(t, err)

	priced := func(id, unit string) chat.Model {
		return chat.Model{ID: id, Raw: map[string]any{"id": id, "pricing": map[string]any{
			"lines": []any{map[string]any{"unit": unit, "amount": 2.0}},
		}}}
	}
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), []chat.Model{
		priced("nul-unit", "per_1k_prompt\x00tokens"), priced("good-one", string(domainmodel.Per1KPromptTokens)),
	}, false)
	require.NoError(t, err)

	type row struct {
		UpstreamModelID string
		HasPrice        bool
	}
	var rows []row
	require.NoError(t, db.Raw(`SELECT upstream_model_id, reported_price IS NOT NULL AND reported_price::text <> 'null' AS has_price
		FROM provider_discovered_models WHERE provider_id = ? ORDER BY upstream_model_id`, providerID).Scan(&rows).Error)
	require.Equal(t, []row{{"good-one", true}, {"nul-unit", false}}, rows)
}

// cheapProvider is the provider of the shared key's cheap offering.
func cheapProvider(t *testing.T, k sharedKey) *domainmodel.Provider {
	t.Helper()
	var providerID uint
	require.NoError(t, k.db.Raw(`SELECT provider_id FROM provider_models WHERE id = ?`, k.cheap).Scan(&providerID).Error)
	provider, err := modelrepo.NewProviderGormRepository(transaction.NewDatabase(k.db)).FindByID(context.Background(), providerID)
	require.NoError(t, err)
	return provider
}

// syncCheap runs a full inbox sync of the cheap offering's provider listing
// another model, so cheap (missed once already) misses its second sync.
func syncCheap(ctx context.Context, k sharedKey, provider *domainmodel.Provider) error {
	svc := newInboxSyncPG(k.db)
	_, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), []chat.Model{{ID: "other", Raw: map[string]any{"id": "other"}}}, false)
	return err
}

func prepareSharedKeySync(t *testing.T, halfActive bool) sharedKey {
	t.Helper()
	k := newSharedKey(t, halfActive)
	require.NoError(t, k.db.Exec(`UPDATE providers SET active = true`).Error)
	require.NoError(t, k.db.Exec(`UPDATE provider_models SET missed_syncs = 1 WHERE id = ?`, k.cheap).Error)
	return k
}

// The bot's scenario on real repositories: cheap (1 per unit) misses its
// second sync; model one's billable sibling costs 9, but model two's
// prompt-only offering of the same key (5) is what inference would select
// without cheap, so sync leaves cheap running instead of pausing it.
func TestInboxSyncPauseChecksEveryCatalogServingTheKeyPostgres(t *testing.T) {
	k := prepareSharedKeySync(t, true)
	require.NoError(t, syncCheap(context.Background(), k, cheapProvider(t, k)))
	var missed int
	require.NoError(t, k.db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, k.cheap).Scan(&missed).Error)
	require.Equal(t, 2, missed)
	require.False(t, k.paused(t, k.cheap), "routing would select model two's prompt-only offering")
}

// Sync's group takes the lock of every model serving the key, ascending,
// before deciding: it waits for a transaction holding model two's lock that
// activates model two's prompt-only offering, and once that commits it sees
// the offering and leaves cheap running. Without the second lock sync reads
// the offering still inactive, pauses cheap (routing to the 9-rate sibling)
// and both commit, routing the key to an offering admission refuses.
func TestInboxSyncSerializesWithAWriteToAnotherModelOfTheKeyPostgres(t *testing.T) {
	k := prepareSharedKeySync(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	other, pid := holdModelLock(t, ctx, k.db, k.two)
	defer other.Rollback()

	provider := cheapProvider(t, k)
	done := make(chan error, 1)
	go func() { done <- syncCheap(ctx, k, provider) }()
	waitBlockedBy(t, ctx, k.db, pid, done, "the sync")

	require.NoError(t, other.Exec(`UPDATE provider_models SET active = true WHERE id = ?`, k.half).Error)
	require.NoError(t, other.Commit().Error)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the sync never finished")
	}
	require.False(t, k.paused(t, k.cheap), "after the activation routing would select model two's prompt-only offering")
}

// On real repositories: a listing naming cheap is fetched first but its
// response is processed after a newer listing that omits cheap paused it
// (its second miss). The delayed listing carries its fetch's start time
// (ListingStart, read before the fetch), so under the model lock it is
// older than the pause and neither resumes cheap nor resets its misses,
// although it is processed last.
func TestInboxSyncDelayedOlderListingDoesNotResumePostgres(t *testing.T) {
	k := prepareSharedKeySync(t, false)
	ctx := context.Background()
	provider := cheapProvider(t, k)
	svc := newInboxSyncPG(k.db)
	delayed := svc.ListingStart()

	other := []chat.Model{{ID: "other", Raw: map[string]any{"id": "other"}}}
	_, err := svc.SyncProviderModelsWithOptions(ctx, provider, delayed.Add(time.Second), other, false)
	require.NoError(t, err)
	require.True(t, k.paused(t, k.cheap), "the newer listing's second miss pauses cheap")

	listsCheap := append([]chat.Model{{ID: "m0", Raw: map[string]any{"id": "m0"}}}, other...)
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, delayed, listsCheap, false)
	require.NoError(t, err)
	var missed int
	require.NoError(t, k.db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, k.cheap).Scan(&missed).Error)
	require.Equal(t, 2, missed, "the older listing does not reset the newer misses")
	require.True(t, k.paused(t, k.cheap), "nor resume the pause")
}

// The case on real repositories: a sync that plans
// cheap's second miss waits for model one's lock; meanwhile a newer listing
// records a row for cheap. Under the lock the freshness check reads the
// sightings (ListSightings) with exactly the presence rule's inputs
// (offeringListed): the trimmed stored upstream id, or, with no stored id,
// the raw model key as an upstream id or as a suggested key. A valid newer
// sighting voids the planned miss (missed_syncs stays 1); a same-key row of
// another upstream id is no sighting of a stored id (it records 2).
func TestInboxSyncNewerSightingByThePresenceRulePostgres(t *testing.T) {
	ref := func(s string) *string { return &s }
	for _, tc := range []struct {
		name      string
		stored    string  // cheap's provider_original_model_id
		key       string  // cheap's model_public_id
		upstream  string  // the newer row's upstream_model_id
		suggested *string // the newer row's suggested_model_public_id
		missed    int
	}{
		{"no stored id, the raw key is listed and normalizes to another", "", "acme/M", "acme/M", ref("acme/m"), 1},
		{"a stored id with surrounding spaces, no suggestion", " m0 ", "acme/m", "m0", nil, 1},
		{"the exact stored id", "m0", "acme/m", "m0", ref("acme/m"), 1},
		{"no stored id, the normalized key is suggested", "", "acme/m", "Acme/M", ref("acme/m"), 1},
		{"another upstream id under the same key", "m0", "acme/m", "m9", ref("acme/m"), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := prepareSharedKeySync(t, true)
			require.NoError(t, k.db.Exec(`UPDATE provider_models SET provider_original_model_id = ?, model_public_id = ? WHERE id = ?`,
				tc.stored, tc.key, k.cheap).Error)
			provider := cheapProvider(t, k)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			lock, pid := holdModelLock(t, ctx, k.db, k.one)
			defer lock.Rollback()

			done := make(chan error, 1)
			go func() { done <- syncCheap(ctx, k, provider) }()
			waitBlockedBy(t, ctx, k.db, pid, done, "the sync")

			// The newer listing's row, seen after the delayed sync's start.
			require.NoError(t, k.db.Exec(`INSERT INTO provider_discovered_models
				(provider_id, upstream_model_id, raw, suggested_model_public_id, first_seen_at, last_seen_at)
				VALUES (?, ?, '{}'::jsonb, ?, now() + interval '1 hour', now() + interval '1 hour')`,
				provider.ID, tc.upstream, tc.suggested).Error)
			require.NoError(t, lock.Rollback().Error)
			require.NoError(t, <-done)

			var missed int
			require.NoError(t, k.db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, k.cheap).Scan(&missed).Error)
			require.Equal(t, tc.missed, missed)
		})
	}
}

// An offering stored with spaces around its upstream id (" m0 ") that sync
// paused for two misses before any discovered row was mapped to it: the
// first full listing that names "m0" again links the new row to it (by the
// trimmed stored id, as the presence rule reads it), resets its misses and
// resumes the pause. The unpadded offering behaves the same.
func TestInboxSyncLinksAndResumesAPausedOfferingStoredWithSpacesPostgres(t *testing.T) {
	for name, stored := range map[string]string{"padded": " m0 ", "unpadded": "m0"} {
		t.Run(name, func(t *testing.T) {
			k := prepareSharedKeySync(t, false)
			require.NoError(t, k.db.Exec(`UPDATE provider_models SET provider_original_model_id = ? WHERE id = ?`, stored, k.cheap).Error)
			ctx := context.Background()
			provider := cheapProvider(t, k)
			require.NoError(t, syncCheap(ctx, k, provider))
			require.True(t, k.paused(t, k.cheap), "the second miss pauses cheap")
			var mapped int64
			require.NoError(t, k.db.Raw(`SELECT count(*) FROM provider_discovered_models WHERE provider_model_id = ?`, k.cheap).Scan(&mapped).Error)
			require.Zero(t, mapped, "no row was ever mapped to cheap")

			svc := newInboxSyncPG(k.db)
			listing := []chat.Model{{ID: "m0", Raw: map[string]any{"id": "m0"}}, {ID: "other", Raw: map[string]any{"id": "other"}}}
			_, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), listing, false)
			require.NoError(t, err)

			var linked *uint
			require.NoError(t, k.db.Raw(`SELECT provider_model_id FROM provider_discovered_models WHERE provider_id = ? AND upstream_model_id = 'm0'`, provider.ID).Scan(&linked).Error)
			require.NotNil(t, linked, "the m0 row is linked")
			require.Equal(t, k.cheap, *linked)
			var missed int
			require.NoError(t, k.db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, k.cheap).Scan(&missed).Error)
			require.Zero(t, missed, "the listing resets the misses")
			require.False(t, k.paused(t, k.cheap), "the listing resumes the missed-syncs pause")
		})
	}
}
