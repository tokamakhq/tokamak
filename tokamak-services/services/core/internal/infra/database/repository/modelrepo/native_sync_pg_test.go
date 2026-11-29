package modelrepo

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/claudepool"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/transaction"
	"tokamak/core/internal/utils/httpclients/chat"
)

func TestNativeDiscoveryPreservesConcurrentAdminOrderingPostgres(t *testing.T) {
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "models_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, closeErr := db.DB(); closeErr == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_sync_test', 'anthropic', 'Synthetic') RETURNING id`).Scan(&providerID).Error)
	repo := &ProviderModelGormRepository{db: transaction.NewDatabase(db)}
	ctx := context.Background()
	row := &domainmodel.ProviderModel{
		PublicID: "pmdl_sync_test", ProviderID: providerID, Kind: domainmodel.ProviderAnthropic,
		ModelPublicID: "anthropic/synthetic", ProviderOriginalModelID: "synthetic",
		Category: "initial", CategoryOrderNumber: 4, ModelOrderNumber: 5, Active: true,
	}
	require.NoError(t, repo.Create(ctx, row))
	stale := *row
	require.NoError(t, db.Exec(`UPDATE provider_models SET category = 'admin', category_order_number = 17, model_order_number = 23, active = false WHERE id = ?`, row.ID).Error)
	stale.Pricing = domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.PerRequest, Amount: 123, Currency: "USD"}}}
	require.NoError(t, repo.UpdateDiscovered(ctx, &stale))
	stored, err := repo.FindByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, "admin", stored.Category)
	require.Equal(t, 17, stored.CategoryOrderNumber)
	require.Equal(t, 23, stored.ModelOrderNumber)
	require.False(t, stored.Active)
	require.Equal(t, stale.Pricing, stored.Pricing)
	require.Equal(t, "synthetic", stored.ProviderOriginalModelID)
}

// newSyncRepo builds a repository on a throwaway schema with one provider.
func newSyncRepo(t *testing.T) (*ProviderModelGormRepository, *gorm.DB, uint) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "models_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 2, MaxIdle: 1})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, closeErr := db.DB(); closeErr == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_price_test', 'anthropic', 'Synthetic') RETURNING id`).Scan(&providerID).Error)
	return &ProviderModelGormRepository{db: transaction.NewDatabase(db)}, db, providerID
}

func priceOf(amount domainmodel.MicroUSD) domainmodel.Pricing {
	return domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.PerRequest, Amount: amount, Currency: "USD"}}}
}

func createPricedRow(t *testing.T, repo *ProviderModelGormRepository, providerID uint, source domainmodel.PricingSource) *domainmodel.ProviderModel {
	t.Helper()
	row := &domainmodel.ProviderModel{
		PublicID: "pmdl_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20], ProviderID: providerID, Kind: domainmodel.ProviderAnthropic,
		ModelPublicID: "anthropic/priced", ModelDisplayName: "Old name", ProviderOriginalModelID: "priced",
		Pricing: priceOf(100), PricingSource: source, Active: true,
		TokenLimits: &domainmodel.TokenLimits{ContextLength: 1000, MaxCompletionTokens: 100},
	}
	require.NoError(t, repo.Create(context.Background(), row))
	return row
}

func discoveredFrom(row *domainmodel.ProviderModel) *domainmodel.ProviderModel {
	d := *row
	d.Pricing = priceOf(555)
	d.ModelDisplayName = "New name"
	d.TokenLimits = &domainmodel.TokenLimits{ContextLength: 2000, MaxCompletionTokens: 200}
	return &d
}

func TestNativeSyncLeavesManualPriceAlonePostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	ctx := context.Background()
	row := createPricedRow(t, repo, providerID, domainmodel.PricingSourceManual)

	require.NoError(t, repo.UpdateDiscovered(ctx, discoveredFrom(row)))

	stored, err := repo.FindByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(100), stored.Pricing)
	require.Equal(t, domainmodel.PricingSourceManual, stored.PricingSource)
}

func TestNativeSyncStillRefreshesLimitsAndNameOnManualRowPostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	ctx := context.Background()
	row := createPricedRow(t, repo, providerID, domainmodel.PricingSourceManual)

	require.NoError(t, repo.UpdateDiscovered(ctx, discoveredFrom(row)))

	stored, err := repo.FindByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, "New name", stored.ModelDisplayName)
	require.Equal(t, 2000, stored.TokenLimits.ContextLength)
	require.Equal(t, 200, stored.TokenLimits.MaxCompletionTokens)
}

func TestNativeSyncRewritesSyncedPricePostgres(t *testing.T) {
	repo, _, providerID := newSyncRepo(t)
	ctx := context.Background()
	row := createPricedRow(t, repo, providerID, domainmodel.PricingSourceSynced)

	require.NoError(t, repo.UpdateDiscovered(ctx, discoveredFrom(row)))

	stored, err := repo.FindByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(555), stored.Pricing)
	require.Equal(t, domainmodel.PricingSourceSynced, stored.PricingSource)
}

// A PATCH that lands between sync's read and its write must keep the price: the
// source is tested in the write statement, not taken from sync's snapshot.
func TestNativeSyncKeepsPriceOfPatchBetweenReadAndWritePostgres(t *testing.T) {
	repo, db, providerID := newSyncRepo(t)
	ctx := context.Background()
	row := createPricedRow(t, repo, providerID, domainmodel.PricingSourceSynced)
	snapshot := discoveredFrom(row) // sync read the row while it was still synced

	require.NoError(t, db.Exec(`UPDATE provider_models SET pricing_source = 'manual', pricing = ? WHERE id = ?`,
		`{"lines":[{"unit":"per_request","amount_micro_usd":777,"currency":"USD"}]}`, row.ID).Error)
	require.NoError(t, repo.UpdateDiscovered(ctx, snapshot))

	stored, err := repo.FindByID(ctx, row.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(777), stored.Pricing)
	require.Equal(t, domainmodel.PricingSourceManual, stored.PricingSource)
	require.Equal(t, "New name", stored.ModelDisplayName)
}

// inboxTx runs a sync's per-model writes in one transaction, as the wired
// catalog.SyncTx does.
type inboxTx struct{ db *transaction.Database }

func (t inboxTx) Do(ctx context.Context, fn func(context.Context) error) error {
	return t.db.WithinTransaction(ctx, fn)
}

// newInboxService wires a ProviderService in inbox mode on the fixture's
// schema, as ProvideInboxSync does.
func newInboxService(tx *transaction.Database) *domainmodel.ProviderService {
	offerings := NewProviderModelGormRepository(tx)
	catalogs := NewModelCatalogGormRepository(tx)
	return domainmodel.NewProviderServiceWithSync(NewProviderGormRepository(tx),
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil,
		domainmodel.InboxSync{
			Mode: domainmodel.CatalogSyncInbox, Discovery: NewDiscoveryRepository(tx), Prices: NewOfferingPriceRepository(tx),
			Offerings: offerings, Catalogs: catalogs, Tx: inboxTx{db: tx},
			Stamps: NewProviderSyncStamps(tx), SyncInterval: time.Hour,
		})
}

// backdate makes the provider's last sync an hour old, so the next full sync
// counts misses again.
func backdate(t *testing.T, db *gorm.DB, providerID uint) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE providers SET last_synced_at = now() - interval '1 hour',
	    misses_counted_at = now() - interval '1 hour' WHERE id = ?`, providerID).Error)
}

func nativePrice(id, output string) domainmodel.NativePrice {
	return domainmodel.NativePrice{ID: id, Input: "5", Output: output, CacheRead: "0.5", CacheWrite: "6.25", ContextLength: 200000, MaxCompletionTokens: 32000}
}

func nativeListing(t *testing.T, prices ...domainmodel.NativePrice) []chat.Model {
	t.Helper()
	natives := []claudepool.NativeModel{}
	for _, p := range prices {
		natives = append(natives, claudepool.NativeModel{ID: p.ID})
	}
	models, err := domainmodel.PricedNativeModels(natives, domainmodel.NativePriceDocument{Version: "v1", Models: prices})
	require.NoError(t, err)
	return models
}

// Native sync in inbox mode: the feed becomes reported prices and synced
// costs, nothing is published, and absence counts no missed syncs.
func TestNativeInboxSyncPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, metadata = '{"claude_native_models":"configured"}' WHERE id = ?`, providerID).Error)
	var otherID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_other', 'openai', 'Other', true) RETURNING id`).Scan(&otherID).Error)

	catalogs := NewModelCatalogGormRepository(tx)
	key := "anthropic/claude-pgtest"
	model := &domainmodel.ModelCatalog{PublicID: key, ModelDisplayName: "PG test", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, model))
	require.NoError(t, catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	offerings := NewProviderModelGormRepository(tx)
	other := &domainmodel.ProviderModel{PublicID: "pmdl_other_pgtest", ProviderID: otherID, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: key, ModelDisplayName: "PG test", ProviderOriginalModelID: "claude-pgtest", Active: false}
	require.NoError(t, offerings.Create(ctx, other))

	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	sync := func(prices ...domainmodel.NativePrice) []*domainmodel.ProviderModel {
		t.Helper()
		out, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), nativeListing(t, prices...), true)
		require.NoError(t, err)
		return out
	}
	count := func(q string, args ...any) int64 {
		var n int64
		require.NoError(t, db.Raw(q, args...).Scan(&n).Error)
		return n
	}

	created := sync(nativePrice("claude-pgtest", "25"), nativePrice("claude-pgnew", "25"))
	require.Len(t, created, 1, "only the exact match gets an offering")
	pm, err := offerings.FindByID(ctx, created[0].ID)
	require.NoError(t, err)
	require.False(t, pm.Active, "auto-enable is ignored: the offering is inactive")
	require.Nil(t, pm.RoutePosition)
	require.Empty(t, pm.Pricing.Lines, "sync never writes provider_models.pricing")
	require.EqualValues(t, 1, count(`SELECT count(*) FROM model_catalogs`), "sync creates no model")
	require.EqualValues(t, 0, count(`SELECT count(*) FROM model_sell_prices`), "sync writes no sell price")
	require.EqualValues(t, 2, count(`SELECT count(*) FROM provider_discovered_models WHERE provider_id = ? AND reported_price IS NOT NULL`, providerID))
	require.EqualValues(t, 1, count(`SELECT count(*) FROM provider_discovered_models WHERE provider_model_id = ?`, pm.ID))
	require.EqualValues(t, 1, count(`SELECT count(*) FROM offering_costs WHERE provider_model_id = ? AND source = 'synced'`, pm.ID))

	// A feed change appends a synced cost; the same feed appends nothing.
	sync(nativePrice("claude-pgtest", "30"), nativePrice("claude-pgnew", "25"))
	sync(nativePrice("claude-pgtest", "30"), nativePrice("claude-pgnew", "25"))
	require.EqualValues(t, 2, count(`SELECT count(*) FROM offering_costs WHERE provider_model_id = ? AND source = 'synced'`, pm.ID))
	require.EqualValues(t, 1, count(`SELECT count(*) FROM offering_costs WHERE provider_model_id = ? AND superseded_at IS NULL`, pm.ID))

	// A model dropped from the price feed is still upstream: native sync
	// counts no missed syncs.
	require.NoError(t, db.Exec(`UPDATE provider_models SET active = true WHERE id IN (?, ?)`, pm.ID, other.ID).Error)
	for i := 0; i < 3; i++ {
		backdate(t, db, providerID)
		sync(nativePrice("claude-pgnew", "25"))
	}
	pm, err = offerings.FindByID(ctx, pm.ID)
	require.NoError(t, err)
	require.Zero(t, pm.MissedSyncs)
	require.Nil(t, pm.PausedAt)
}

// A listed id that fits upstream_model_id but whose suggestion exceeds
// suggested_model_public_id is stored without a suggestion, and an id too
// long for its own column is skipped; neither fails the batch.
func TestInboxSyncOmitsValuesTooLongForTheDiscoveryColumnsPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)

	long := strings.Repeat("m", 200)    // fits 255, its key exceeds 128
	tooLong := strings.Repeat("x", 256) // exceeds 255
	require.Greater(t, len(domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, long)), 128)
	models := []chat.Model{}
	for _, id := range []string{long, tooLong, "short-model"} {
		models = append(models, chat.Model{ID: id, Raw: map[string]any{"id": id}})
	}
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), models, false)
	require.NoError(t, err)

	type row struct {
		UpstreamModelID        string
		SuggestedModelPublicID *string
	}
	var rows []row
	require.NoError(t, db.Raw(`SELECT upstream_model_id, suggested_model_public_id FROM provider_discovered_models
		WHERE provider_id = ? ORDER BY upstream_model_id`, providerID).Scan(&rows).Error)
	require.Len(t, rows, 2, "the id too long for its column is skipped")
	require.Equal(t, long, rows[0].UpstreamModelID)
	require.Nil(t, rows[0].SuggestedModelPublicID, "the oversized suggestion is omitted, not truncated")
	require.Equal(t, "short-model", rows[1].UpstreamModelID)
	require.NotNil(t, rows[1].SuggestedModelPublicID)
}

// A generic provider in inbox mode: misses count only once per gap, pause at
// two, never the last eligible offering; listing resumes a missed-sync pause
// but never an admin one.
func TestInboxSyncMissedSyncsPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	var otherID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_other', 'custom', 'Other', true) RETURNING id`).Scan(&otherID).Error)
	catalogs := NewModelCatalogGormRepository(tx)
	key := domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, "gone-model")
	model := &domainmodel.ModelCatalog{PublicID: key, ModelDisplayName: "Gone", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, model))
	require.NoError(t, catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	offerings := NewProviderModelGormRepository(tx)
	mk := func(provider uint, publicID string, active bool) *domainmodel.ProviderModel {
		pm := &domainmodel.ProviderModel{PublicID: publicID, ProviderID: provider, Kind: domainmodel.ProviderCustom,
			ModelCatalogID: &model.ID, ModelPublicID: key, ModelDisplayName: "Gone", ProviderOriginalModelID: "gone-model", Active: active}
		require.NoError(t, offerings.Create(ctx, pm))
		return pm
	}
	pm := mk(providerID, "pmdl_gone_pgtest", true)
	other := mk(otherID, "pmdl_gone_other", false)

	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	sync := func(ids ...string) {
		t.Helper()
		models := []chat.Model{}
		for _, id := range ids {
			models = append(models, chat.Model{ID: id, Raw: map[string]any{"id": id}})
		}
		_, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), models, false)
		require.NoError(t, err)
	}
	read := func() *domainmodel.ProviderModel {
		t.Helper()
		row, err := offerings.FindByID(ctx, pm.ID)
		require.NoError(t, err)
		return row
	}
	sync("gone-model", "kept") // links the offering

	// Two back-to-back full syncs count one miss.
	backdate(t, db, providerID)
	sync("kept")
	sync("kept")
	require.Equal(t, 1, read().MissedSyncs)

	// The second miss: the last eligible offering is not paused.
	backdate(t, db, providerID)
	sync("kept")
	require.Equal(t, 2, read().MissedSyncs)
	require.Nil(t, read().PausedAt, "the last eligible offering is not paused")

	// An eligible offering with no legacy price is no replacement: admission
	// would have no rate for it.
	require.NoError(t, db.Exec(`UPDATE provider_models SET active = true WHERE id = ?`, other.ID).Error)
	backdate(t, db, providerID)
	sync("kept")
	require.Nil(t, read().PausedAt, "an unpriced sibling does not replace it")

	// A sibling priced per request only is no replacement for a text
	// model either: text admission needs a completion-token rate.
	require.NoError(t, offerings.SetPricingMirror(ctx, other.ID, priceOf(5)))
	backdate(t, db, providerID)
	sync("kept")
	require.Nil(t, read().PausedAt, "a per_request-only sibling does not replace it")

	// With another eligible offering priced for every required unit, the
	// next miss pauses it.
	require.NoError(t, offerings.SetPricingMirror(ctx, other.ID, domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 5, Currency: "USD"}}}))
	backdate(t, db, providerID)
	sync("kept")
	row := read()
	require.NotNil(t, row.PausedAt)
	require.Equal(t, domainmodel.PausedReasonMissedSyncs, row.PausedReason)
	require.True(t, row.Active)

	// Listed again, even right after a sync: resumed and reset.
	sync("gone-model", "kept")
	row = read()
	require.Nil(t, row.PausedAt)
	require.Zero(t, row.MissedSyncs)

	// An admin pause is never resumed by sync.
	require.NoError(t, offerings.Pause(ctx, pm.ID, domainmodel.PausedReasonAdmin, time.Now()))
	backdate(t, db, providerID)
	sync("gone-model", "kept")
	require.Equal(t, domainmodel.PausedReasonAdmin, read().PausedReason)
}

// MapIfOpen maps only a row that is neither mapped nor ignored.
func TestDiscoveryMapIfOpenPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	repo := NewDiscoveryRepository(f.tx)
	ctx := context.Background()
	require.NoError(t, repo.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: f.providerID, UpstreamModelID: "open", Raw: []byte(`{}`)},
		{ProviderID: f.providerID, UpstreamModelID: "ignored", Raw: []byte(`{}`)},
	}))
	rows, err := repo.ListByProvider(ctx, f.providerID)
	require.NoError(t, err)
	ids := map[string]uint{}
	for _, r := range rows {
		ids[r.UpstreamModelID] = r.ID
	}
	_, err = repo.SetIgnored(ctx, ids["ignored"])
	require.NoError(t, err)
	ok, err := repo.MapIfOpen(ctx, ids["ignored"], f.pm1.ID)
	require.NoError(t, err)
	require.False(t, ok, "an ignored row is not mapped")
	ok, err = repo.MapIfOpen(ctx, ids["open"], f.pm1.ID)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.MapIfOpen(ctx, ids["open"], f.pm2.ID)
	require.NoError(t, err)
	require.False(t, ok, "a mapped row keeps its mapping")
	got, err := repo.FindByID(ctx, ids["open"])
	require.NoError(t, err)
	require.Equal(t, &f.pm1.ID, got.ProviderModelID)
}

// ClaimMissCount claims once per gap; Stamp records a sync without claiming
// or postponing a claim.
func TestProviderSyncStampsPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	stamps := NewProviderSyncStamps(transaction.NewDatabase(db))
	ctx := context.Background()
	ok, err := stamps.ClaimMissCount(ctx, providerID, 30*time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "never synced: claimed")
	ok, err = stamps.ClaimMissCount(ctx, providerID, 30*time.Minute)
	require.NoError(t, err)
	require.False(t, ok, "synced moments ago: not claimed")
	backdate(t, db, providerID)
	ok, err = stamps.ClaimMissCount(ctx, providerID, 30*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	backdate(t, db, providerID)
	require.NoError(t, stamps.Stamp(ctx, providerID))
	var stampedRecently bool
	require.NoError(t, db.Raw(`SELECT last_synced_at > now() - interval '1 minute' FROM providers WHERE id = ?`, providerID).Scan(&stampedRecently).Error)
	require.True(t, stampedRecently, "Stamp records the sync for the last-synced display")
	ok, err = stamps.ClaimMissCount(ctx, providerID, 30*time.Minute)
	require.NoError(t, err)
	require.True(t, ok, "a subset sync's stamp does not postpone the next count")
	ok, err = stamps.ClaimMissCount(ctx, providerID, 30*time.Minute)
	require.NoError(t, err)
	require.False(t, ok, "a claim moments ago blocks the next")
}

// Inbox sync takes the model's row lock, the one the catalog admin service
// takes, before it counts a miss, so a sync waits for an admin write to the
// same model.
func TestInboxSyncWaitsForTheModelLockPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	catalogs := NewModelCatalogGormRepository(tx)
	key := domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, "lockme")
	model := &domainmodel.ModelCatalog{PublicID: key, ModelDisplayName: "Lock", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, model))
	offering := &domainmodel.ProviderModel{PublicID: "pmdl_lock_pgtest", ProviderID: providerID, Kind: domainmodel.ProviderCustom,
		ModelCatalogID: &model.ID, ModelPublicID: key, ModelDisplayName: "Lock", ProviderOriginalModelID: "lockme", Active: true}
	require.NoError(t, NewProviderModelGormRepository(tx).Create(ctx, offering))
	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	listed := func(ids ...string) []chat.Model {
		out := []chat.Model{}
		for _, id := range ids {
			out = append(out, chat.Model{ID: id, Raw: map[string]any{"id": id}})
		}
		return out
	}
	// The first sync links the existing offering to its discovered row.
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), listed("lockme", "other"), false)
	require.NoError(t, err)

	backdate(t, db, providerID)
	locked := make(chan struct{})
	release := make(chan struct{})
	adminDone := make(chan struct{})
	go func() {
		defer close(adminDone)
		_ = tx.WithinTransaction(ctx, func(ctx context.Context) error {
			if err := catalogs.LockForUpdate(ctx, model.ID); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	synced := make(chan error, 1)
	go func() {
		_, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), listed("other"), false)
		synced <- err
	}()
	select {
	case err := <-synced:
		close(release)
		<-adminDone
		t.Fatalf("sync counted a miss while the model was locked: %v", err)
	case <-time.After(2 * time.Second):
	}
	close(release)
	<-adminDone
	select {
	case err := <-synced:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("sync did not finish after the lock was released")
	}
	var missed int
	require.NoError(t, db.Raw(`SELECT missed_syncs FROM provider_models WHERE id = ?`, offering.ID).Scan(&missed).Error)
	require.Equal(t, 1, missed)
}

// Legacy sync creates the models it serves live, and the database keeps it.
func TestLegacySyncCreatesLiveCatalogsPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	offerings := NewProviderModelGormRepository(tx)
	catalogs := NewModelCatalogGormRepository(tx)
	svc := domainmodel.NewProviderService(NewProviderGormRepository(tx),
		domainmodel.NewProviderModelService(offerings, catalogs), domainmodel.NewModelCatalogService(catalogs), nil)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	provider.Kind = domainmodel.ProviderCustom
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), []chat.Model{{ID: "legacy-one", Raw: map[string]any{"id": "legacy-one"}}}, true)
	require.NoError(t, err)
	var rows []struct {
		Lifecycle string
		Active    bool
	}
	require.NoError(t, db.Raw(`SELECT lifecycle, active FROM model_catalogs`).Scan(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, "live", rows[0].Lifecycle)
	require.True(t, rows[0].Active)
	var discovered int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM provider_discovered_models`).Scan(&discovered).Error)
	require.Zero(t, discovered, "legacy sync does not fill the inbox")
}

// One listed id PostgreSQL cannot store (a NUL byte, invalid UTF-8) among
// good ones is skipped on its own: the batch still records the good ids,
// and a NUL in a good id's description is replaced by the repository
// (replaceNULEscapes), not a reason to drop the row.
func TestInboxSyncSkipsUnstorableIDsPostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)

	models := []chat.Model{}
	for _, id := range []string{"good-one", "nul\x00id", "bad\xffutf8", "good-two"} {
		models = append(models, chat.Model{ID: id, Raw: map[string]any{"id": id}})
	}
	models = append(models, chat.Model{ID: "nul-desc", Raw: map[string]any{"id": "nul-desc", "description": "a\x00b"}})
	_, err = svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), models, false)
	require.NoError(t, err)

	var ids []string
	require.NoError(t, db.Raw(`SELECT upstream_model_id FROM provider_discovered_models WHERE provider_id = ? ORDER BY upstream_model_id`,
		providerID).Scan(&ids).Error)
	require.Equal(t, []string{"good-one", "good-two", "nul-desc"}, ids)
}

// ListSightings returns only the provider's rows mapped to one of the
// offering ids, with one of the upstream ids or suggesting one of the keys,
// and reads only the columns the stale-sighting check needs: the raw
// payload and reported price are not loaded.
func TestDiscoveryListSightingsIsScopedPostgres(t *testing.T) {
	repo, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	var otherID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_sight_other', 'custom', 'O') RETURNING id`).Scan(&otherID).Error)
	pm := createPricedRow(t, repo, providerID, domainmodel.PricingSourceSynced)
	discovery := NewDiscoveryRepository(tx)
	seen := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	key, unrelatedKey := "acme/k", "acme/unrelated"
	price := priceOf(9)
	rows := []domainmodel.DiscoveredModel{
		{ProviderID: providerID, UpstreamModelID: "mapped", Raw: []byte(`{"id":"mapped"}`), ReportedPrice: &price, FirstSeenAt: seen, LastSeenAt: seen},
		{ProviderID: providerID, UpstreamModelID: "by-upstream", Raw: []byte(`{"id":"x"}`), FirstSeenAt: seen, LastSeenAt: seen},
		{ProviderID: providerID, UpstreamModelID: "by-key", SuggestedModelPublicID: &key, Raw: []byte(`{"id":"y"}`), FirstSeenAt: seen, LastSeenAt: seen},
		{ProviderID: providerID, UpstreamModelID: "unrelated", SuggestedModelPublicID: &unrelatedKey, Raw: []byte(`{"id":"z"}`), FirstSeenAt: seen, LastSeenAt: seen},
		{ProviderID: otherID, UpstreamModelID: "by-upstream", Raw: []byte(`{"id":"o"}`), FirstSeenAt: seen, LastSeenAt: seen},
	}
	require.NoError(t, discovery.Upsert(ctx, rows))
	require.NoError(t, db.Exec(`UPDATE provider_discovered_models SET provider_model_id = ? WHERE provider_id = ? AND upstream_model_id = 'mapped'`,
		pm.ID, providerID).Error)

	got, err := discovery.ListSightings(ctx, providerID, domainmodel.SightingQuery{
		OfferingIDs: []uint{pm.ID}, UpstreamIDs: []string{"by-upstream"}, ModelKeys: []string{key}})
	require.NoError(t, err)
	ids := []string{}
	for _, d := range got {
		ids = append(ids, d.UpstreamModelID)
		require.Equal(t, providerID, d.ProviderID)
		require.True(t, seen.Equal(d.LastSeenAt), "last_seen_at is read")
		require.Empty(t, d.Raw, "the raw payload is not read")
		require.Nil(t, d.ReportedPrice, "the reported price is not read")
	}
	require.Equal(t, []string{"by-key", "by-upstream", "mapped"}, ids)
	require.Equal(t, &pm.ID, got[2].ProviderModelID)
	require.Equal(t, &key, got[0].SuggestedModelPublicID)

	// One criterion alone, the others empty, still matches.
	got, err = discovery.ListSightings(ctx, providerID, domainmodel.SightingQuery{ModelKeys: []string{key}})
	require.NoError(t, err)
	require.Len(t, got, 1)
	got, err = discovery.ListSightings(ctx, providerID, domainmodel.SightingQuery{})
	require.NoError(t, err)
	require.Empty(t, got)
}

// Sync judges a resume at the price admission charges: the key is served by
// an unpriced offering billed at the model-wide rate an active row of
// another model on a disabled provider supplies, read by sync under the
// model's lock. The prompt-only offering paused for missed syncs and listed
// again would become the routed winner, unbillable on its own price: left
// paused. With that row prompt-only, nothing billable was routed: resumed.
func TestInboxSyncResumeJudgesTheModelKeyFallbackRatePostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	var otherID, offID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_fb_other', 'custom', 'Other', true) RETURNING id`).Scan(&otherID).Error)
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_fb_off', 'custom', 'Off', false) RETURNING id`).Scan(&offID).Error)
	catalogs := NewModelCatalogGormRepository(tx)
	key := domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, "fb-model")
	model := &domainmodel.ModelCatalog{PublicID: key, ModelDisplayName: "Fallback", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, model))
	require.NoError(t, catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))
	elsewhere := &domainmodel.ModelCatalog{PublicID: key + "-elsewhere", ModelDisplayName: "Elsewhere", SupportsTools: true}
	require.NoError(t, catalogs.Create(ctx, elsewhere))
	offerings := NewProviderModelGormRepository(tx)
	mk := func(provider uint, modelID uint, publicID, upstream string) *domainmodel.ProviderModel {
		pm := &domainmodel.ProviderModel{PublicID: publicID, ProviderID: provider, Kind: domainmodel.ProviderCustom,
			ModelCatalogID: &modelID, ModelPublicID: key, ModelDisplayName: "Fallback", ProviderOriginalModelID: upstream, Active: true}
		require.NoError(t, offerings.Create(ctx, pm))
		return pm
	}
	complete := domainmodel.Pricing{Lines: []domainmodel.PriceLine{
		{Unit: domainmodel.Per1KPromptTokens, Amount: 5, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 5, Currency: "USD"}}}
	promptOnly := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1, Currency: "USD"}}}
	pm := mk(providerID, model.ID, "pmdl_fb_paused", "fb-model")
	require.NoError(t, offerings.SetPricingMirror(ctx, pm.ID, promptOnly))
	mk(otherID, model.ID, "pmdl_fb_unpriced", "fb-model")
	source := mk(offID, elsewhere.ID, "pmdl_fb_source", "fb-model-off")
	require.NoError(t, offerings.SetPricingMirror(ctx, source.ID, complete))

	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	sync := func() {
		t.Helper()
		_, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), []chat.Model{{ID: "fb-model", Raw: map[string]any{"id": "fb-model"}}}, false)
		require.NoError(t, err)
	}
	pausedAt := func() *time.Time {
		t.Helper()
		row, err := offerings.FindByID(ctx, pm.ID)
		require.NoError(t, err)
		return row.PausedAt
	}
	sync() // links the offering
	require.NoError(t, db.Exec(`UPDATE provider_models SET paused_at = now() - interval '1 minute', paused_reason = ?, missed_syncs = 2 WHERE id = ?`,
		domainmodel.PausedReasonMissedSyncs, pm.ID).Error)

	sync()
	require.NotNil(t, pausedAt(), "resuming would route the key from the fallback-billed offering to the prompt-only one: left paused")

	require.NoError(t, offerings.SetPricingMirror(ctx, source.ID, promptOnly))
	sync()
	require.Nil(t, pausedAt(), "no billable routed offering before: resumed")
}

// An exact-match offering whose listed display name is longer than
// provider_models.model_display_name (varchar 255) no longer aborts the
// sync: the name is cut to 255 characters, the offering is created, and
// the later steps still run, a reported price appended as a synced cost
// and a miss counted for an offering not listed.
func TestInboxSyncBoundsALongExactMatchDisplayNamePostgres(t *testing.T) {
	_, db, providerID := newSyncRepo(t)
	tx := transaction.NewDatabase(db)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE providers SET active = true, kind = 'custom' WHERE id = ?`, providerID).Error)
	catalogs := NewModelCatalogGormRepository(tx)
	offerings := NewProviderModelGormRepository(tx)
	mkModel := func(upstream string) *domainmodel.ModelCatalog {
		m := &domainmodel.ModelCatalog{PublicID: domainmodel.NormalizeModelKey(domainmodel.ProviderCustom, upstream), ModelDisplayName: upstream, SupportsTools: true}
		require.NoError(t, catalogs.Create(ctx, m))
		return m
	}
	mkOffering := func(m *domainmodel.ModelCatalog, publicID, upstream string) *domainmodel.ProviderModel {
		pm := &domainmodel.ProviderModel{PublicID: publicID, ProviderID: providerID, Kind: domainmodel.ProviderCustom,
			ModelCatalogID: &m.ID, ModelPublicID: m.PublicID, ModelDisplayName: upstream, ProviderOriginalModelID: upstream, Active: true}
		require.NoError(t, offerings.Create(ctx, pm))
		return pm
	}
	exact := mkModel("long-name-model")
	priced := mkOffering(mkModel("priced-model"), "pmdl_long_priced", "priced-model")
	gone := mkOffering(mkModel("gone-later"), "pmdl_long_gone", "gone-later")

	svc := newInboxService(tx)
	provider, err := NewProviderGormRepository(tx).FindByID(ctx, providerID)
	require.NoError(t, err)
	sync := func(models ...chat.Model) []*domainmodel.ProviderModel {
		t.Helper()
		created, err := svc.SyncProviderModelsWithOptions(ctx, provider, svc.ListingStart(), models, false)
		require.NoError(t, err)
		return created
	}
	plain := func(id string) chat.Model { return chat.Model{ID: id, Raw: map[string]any{"id": id}} }
	sync(plain("priced-model"), plain("gone-later"))
	backdate(t, db, providerID)

	name := strings.Repeat("n", 256)
	created := sync(
		chat.Model{ID: "long-name-model", DisplayName: name, Raw: map[string]any{"id": "long-name-model", "display_name": name}},
		chat.Model{ID: "priced-model", Raw: map[string]any{"id": "priced-model", "pricing": map[string]any{
			"lines": []any{map[string]any{"unit": string(domainmodel.Per1KPromptTokens), "amount": 2.0}}}}},
	)
	require.Len(t, created, 1, "the exact-match offering is created")
	row, err := offerings.FindByID(ctx, created[0].ID)
	require.NoError(t, err)
	require.Equal(t, exact.ID, *row.ModelCatalogID)
	require.Equal(t, strings.Repeat("n", 255), row.ModelDisplayName)
	require.False(t, row.Active)

	costs, err := NewOfferingPriceRepository(tx).OpenCosts(ctx, []uint{priced.ID})
	require.NoError(t, err)
	require.NotEmpty(t, costs[priced.ID], "the reported price is still recorded")
	missed, err := offerings.FindByID(ctx, gone.ID)
	require.NoError(t, err)
	require.Equal(t, 1, missed.MissedSyncs, "the miss is still counted")
}
