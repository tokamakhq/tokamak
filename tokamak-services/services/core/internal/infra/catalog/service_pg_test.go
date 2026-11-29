package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

type activeProviders struct{}

func (activeProviders) GetByIDs(_ context.Context, ids []uint) (map[uint]*domainmodel.Provider, error) {
	out := map[uint]*domainmodel.Provider{}
	for _, id := range ids {
		out[id] = &domainmodel.Provider{ID: id, Active: true}
	}
	return out, nil
}

func (activeProviders) ActiveForShare(_ context.Context, ids []uint) (map[uint]bool, error) {
	out := map[uint]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// newCatalogAdmin is a catalog admin service on a fresh schema.
func newCatalogAdmin(t *testing.T) (*catalogadmin.Service, catalogadmin.Repos, *gorm.DB) {
	t.Helper()
	return newCatalogAdminWith(t, activeProviders{})
}

// newCatalogAdminWith is newCatalogAdmin with the given provider reader.
func newCatalogAdminWith(t *testing.T, providers catalogadmin.ProviderReader) (*catalogadmin.Service, catalogadmin.Repos, *gorm.DB) {
	t.Helper()
	return newCatalogAdminWrapped(t, providers, nil)
}

// newCatalogAdminWrapped is newCatalogAdminWith whose service writes through
// wrap(repos) when wrap is set, to hook a repository call; the returned repos
// are the unwrapped ones.
func newCatalogAdminWrapped(t *testing.T, providers catalogadmin.ProviderReader, wrap func(catalogadmin.Repos) catalogadmin.Repos) (*catalogadmin.Service, catalogadmin.Repos, *gorm.DB) {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "catalog_admin_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	dsn, err := dbutil.WithSearchPath(dsn, schema)
	require.NoError(t, err)
	db, err := database.Connect(database.Config{DatabaseURL: dsn, MaxOpen: 6, MaxIdle: 2})
	require.NoError(t, err)
	t.Cleanup(func() {
		db.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %q CASCADE`, schema))
		if raw, closeErr := db.DB(); closeErr == nil {
			_ = raw.Close()
		}
	})
	require.NoError(t, database.AutoMigrate(db, schema))
	tdb := transaction.NewDatabase(db)

	repos := catalogadmin.Repos{
		Offerings: modelrepo.NewProviderModelGormRepository(tdb),
		Prices:    modelrepo.NewOfferingPriceRepository(tdb),
		Discovery: modelrepo.NewDiscoveryRepository(tdb),
		Catalogs:  modelrepo.NewModelCatalogGormRepository(tdb),
	}
	used := repos
	if wrap != nil {
		used = wrap(repos)
	}
	n := 0
	var mu sync.Mutex
	svc := catalogadmin.NewService(catalogadmin.Deps{
		Repos: used, UnitOfWork: NewUnitOfWork(tdb, used), Providers: providers,
		NewPublicID: func() (string, error) {
			mu.Lock()
			defer mu.Unlock()
			n++
			return fmt.Sprintf("pmdl_admin_%d", n), nil
		},
	})
	return svc, repos, db
}

// Two admins concurrently pause the last two eligible offerings of one model
// key on a live model. Only the model row lock serializes them: exactly one
// pause succeeds and the other is refused as the last eligible offering.
func TestConcurrentPausesKeepOneEligibleOfferingPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var p1, p2 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_a','openai','A') RETURNING id`).Scan(&p1).Error)
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_b','openai','B') RETURNING id`).Scan(&p2).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/m", ModelDisplayName: "M"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))

	// One model, two billable offerings of one key on two providers.
	var ids []uint
	for i, tc := range []struct {
		provider uint
		key      string
	}{{p1, "acme/m"}, {p2, "acme/m"}} {
		pm := &domainmodel.ProviderModel{
			PublicID: fmt.Sprintf("pmdl_concurrent_%d", i), ProviderID: tc.provider, Kind: domainmodel.ProviderOpenAI,
			ModelCatalogID: &model.ID, ModelPublicID: tc.key, ModelDisplayName: "M", ProviderOriginalModelID: "m", Active: true,
			Pricing: domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1, Currency: "USD"},
				{Unit: domainmodel.Per1KCompletionTokens, Amount: 1, Currency: "USD"}}},
		}
		require.NoError(t, repos.Offerings.Create(ctx, pm))
		ids = append(ids, pm.ID)
	}

	for round := 0; round < 5; round++ {
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(1)
			go func(i int, id uint) {
				defer wg.Done()
				<-start
				paused := true
				_, errs[i] = svc.UpdateOffering(ctx, "", id, catalogadmin.OfferingChange{Paused: &paused}, "maintenance")
			}(i, id)
		}
		close(start)
		wg.Wait()

		succeeded, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				succeeded++
			case platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict) && strings.Contains(err.Error(), "no other eligible offering serves this routing name"):
				refused++
			default:
				t.Fatalf("round %d: unexpected error %v", round, err)
			}
		}
		require.Equal(t, 1, succeeded, "round %d", round)
		require.Equal(t, 1, refused, "round %d", round)

		var paused int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM provider_models WHERE model_catalog_id = ? AND paused_at IS NOT NULL`, model.ID).Scan(&paused).Error)
		require.Equal(t, int64(1), paused, "round %d", round)

		// Resume both for the next round.
		resume := false
		for _, id := range ids {
			_, err := svc.UpdateOffering(ctx, "", id, catalogadmin.OfferingChange{Paused: &resume}, "done")
			require.NoError(t, err)
		}
	}
}

// Two admins concurrently map one discovered row to two different models.
// They take different model locks, so only the conditional claim of the row
// decides: exactly one map succeeds, the other is a conflict and leaves no
// offering behind.
func TestConcurrentMapsOfOneDiscoveredRowPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var p1 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_map','openai','A') RETURNING id`).Scan(&p1).Error)

	for round := 0; round < 5; round++ {
		upstream := fmt.Sprintf("upstream-%d", round)
		require.NoError(t, repos.Discovery.Upsert(ctx, []domainmodel.DiscoveredModel{{ProviderID: p1, UpstreamModelID: upstream}}))
		rows, err := repos.Discovery.ListByProvider(ctx, p1)
		require.NoError(t, err)
		var discoveredID uint
		for _, d := range rows {
			if d.UpstreamModelID == upstream {
				discoveredID = d.ID
			}
		}
		require.NotZero(t, discoveredID)

		models := make([]uint, 2)
		for i := range models {
			m := &domainmodel.ModelCatalog{PublicID: fmt.Sprintf("acme/map-%d-%d", round, i), ModelDisplayName: "M"}
			require.NoError(t, repos.Catalogs.Create(ctx, m))
			models[i] = m.ID
		}

		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i, modelID := range models {
			wg.Add(1)
			go func(i int, modelID uint) {
				defer wg.Done()
				<-start
				_, errs[i] = svc.MapDiscovered(ctx, "", modelID, discoveredID, false, "add")
			}(i, modelID)
		}
		close(start)
		wg.Wait()

		succeeded, refused := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				succeeded++
			case platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict):
				refused++
			default:
				t.Fatalf("round %d: unexpected error %v", round, err)
			}
		}
		require.Equal(t, 1, succeeded, "round %d", round)
		require.Equal(t, 1, refused, "round %d", round)

		var offerings int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM provider_models WHERE model_catalog_id IN (?, ?)`, models[0], models[1]).Scan(&offerings).Error)
		require.Equal(t, int64(1), offerings, "round %d: the losing map left no offering", round)
		var linked int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM provider_discovered_models d JOIN provider_models pm ON pm.id = d.provider_model_id
			WHERE d.id = ? AND pm.model_catalog_id IN (?, ?)`, discoveredID, models[0], models[1]).Scan(&linked).Error)
		require.Equal(t, int64(1), linked, "round %d: the row maps to the surviving offering", round)
	}
}

// Remapping an offering to a new upstream id unmaps the row of the old id in
// the same transaction, so it shows as new or gone rather than as the
// offering; a refused remap leaves the old mapping in place.
func TestRemapUnmapsTheOldUpstreamRowPostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var p1 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_remap','openai','A') RETURNING id`).Scan(&p1).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/remap", ModelDisplayName: "M"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Discovery.Upsert(ctx, []domainmodel.DiscoveredModel{
		{ProviderID: p1, UpstreamModelID: "m-v1"}, {ProviderID: p1, UpstreamModelID: "m-v2"},
	}))
	rows, err := repos.Discovery.ListByProvider(ctx, p1)
	require.NoError(t, err)
	ids := map[string]uint{}
	for _, d := range rows {
		ids[d.UpstreamModelID] = d.ID
	}
	pm, err := svc.MapDiscovered(ctx, "", model.ID, ids["m-v1"], false, "add")
	require.NoError(t, err)

	mappedTo := func(id uint) *uint {
		d, err := repos.Discovery.FindByID(ctx, id)
		require.NoError(t, err)
		return d.ProviderModelID
	}
	require.NotNil(t, mappedTo(ids["m-v1"]))

	// A refused remap (the new row is already mapped) changes nothing.
	require.NoError(t, db.Exec(`UPDATE provider_discovered_models SET provider_model_id = ? WHERE id = ?`, pm.ID, ids["m-v2"]).Error)
	_, err = svc.RemapDiscovered(ctx, "", model.ID, ids["m-v2"], pm.ID, "renamed")
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "remap of a mapped row = %v", err)
	require.NoError(t, db.Exec(`UPDATE provider_discovered_models SET provider_model_id = NULL WHERE id = ?`, ids["m-v2"]).Error)
	require.NotNil(t, mappedTo(ids["m-v1"]), "a refused remap kept the old mapping")

	got, err := svc.RemapDiscovered(ctx, "", model.ID, ids["m-v2"], pm.ID, "renamed")
	require.NoError(t, err)
	require.Equal(t, "m-v2", got.ProviderOriginalModelID)
	require.Nil(t, mappedTo(ids["m-v1"]), "the old upstream id's row is unmapped")
	v2 := mappedTo(ids["m-v2"])
	require.NotNil(t, v2)
	require.Equal(t, pm.ID, *v2)
}

// priceOnFirstRead commits commit on its own connection during the guard's
// first locked provider read, after the before snapshot's offerings were
// read.
type priceOnFirstRead struct {
	activeProviders
	once   sync.Once
	commit func() error
	err    error
}

func (p *priceOnFirstRead) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	p.once.Do(func() { p.err = p.commit() })
	return p.activeProviders.ActiveForShare(ctx, ids)
}

// A price-only UPDATE committed on another key's offering, on another
// connection, after the guard's first read is not the price write's doing:
// the override on the target key is checked for that key only and succeeds,
// although the other key's routed offering went prompt-only meanwhile.
func TestSellPriceWriteIgnoresAConcurrentPriceOnAnotherKeyPostgres(t *testing.T) {
	providers := &priceOnFirstRead{}
	svc, repos, db := newCatalogAdminWith(t, providers)
	ctx := context.Background()

	var p1 uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_a','openai','A') RETURNING id`).Scan(&p1).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/m", ModelDisplayName: "M"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, model.ID, domainmodel.LifecycleLive))

	complete := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 1, Currency: "USD"}}}
	offerings := map[string]uint{}
	for i, key := range []string{"acme/m", "acme/other"} {
		pm := &domainmodel.ProviderModel{
			PublicID: fmt.Sprintf("pmdl_reprice_%d", i), ProviderID: p1, Kind: domainmodel.ProviderOpenAI,
			ModelCatalogID: &model.ID, ModelPublicID: key, ModelDisplayName: "M", ProviderOriginalModelID: fmt.Sprintf("m%d", i),
			Active: true, Pricing: complete,
		}
		require.NoError(t, repos.Offerings.Create(ctx, pm))
		offerings[key] = pm.ID
	}

	promptOnly, err := json.Marshal(domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 1, Currency: "USD"}}})
	require.NoError(t, err)
	providers.commit = func() error {
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return db.WithContext(wctx).Exec(`UPDATE provider_models SET pricing = ?::jsonb WHERE id = ?`, string(promptOnly), offerings["acme/m"]).Error
	}
	newPrice := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 2, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 2, Currency: "USD"}}}
	target := offerings["acme/other"]
	_, err = svc.AppendSellPrice(ctx, "", model.ID, &target, newPrice, "reprice")
	require.NoError(t, providers.err, "the concurrent price UPDATE")
	require.NoError(t, err, "the override on acme/other")

	var lines int64
	require.NoError(t, db.Raw(`SELECT jsonb_array_length(pricing->'lines') FROM provider_models WHERE id = ?`, offerings["acme/m"]).Scan(&lines).Error)
	require.Equal(t, int64(1), lines, "the concurrent UPDATE committed")
}

// A discovered row whose display name is longer than provider_models'
// varchar(255) still maps: the name is bounded to 255 characters on a rune
// boundary instead of failing the insert.
func TestMapDiscoveredBoundsALongDisplayNamePostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_long','custom','A') RETURNING id`).Scan(&providerID).Error)
	long := strings.Repeat("é", 256)
	raw, err := json.Marshal(map[string]any{"id": "m-long", "display_name": long})
	require.NoError(t, err)
	require.NoError(t, repos.Discovery.Upsert(ctx, []domainmodel.DiscoveredModel{{ProviderID: providerID, UpstreamModelID: "m-long", Raw: raw}}))
	rows, err := repos.Discovery.ListByProvider(ctx, providerID)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	m := &domainmodel.ModelCatalog{PublicID: "acme/long", ModelDisplayName: "Long"}
	require.NoError(t, repos.Catalogs.Create(ctx, m))

	pm, err := svc.MapDiscovered(ctx, "", m.ID, rows[0].ID, false, "add")
	require.NoError(t, err, "a 256-character name must not fail the map")

	var stored string
	require.NoError(t, db.Raw(`SELECT model_display_name FROM provider_models WHERE id = ?`, pm.ID).Scan(&stored).Error)
	require.Equal(t, strings.Repeat("é", 255), stored)
	require.Equal(t, 255, utf8.RuneCountInString(stored))
}

// A draft created from a discovered row whose display name is longer than
// model_catalogs' varchar(255), with no display name override, still
// inserts: the prefilled name is bounded to 255 characters on a rune
// boundary.
func TestCreateModelFromDiscoveredBoundsALongDisplayNamePostgres(t *testing.T) {
	svc, repos, db := newCatalogAdmin(t)
	ctx := context.Background()

	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_long_draft','custom','A') RETURNING id`).Scan(&providerID).Error)
	long := strings.Repeat("é", 256)
	raw, err := json.Marshal(map[string]any{"id": "m-long", "display_name": long})
	require.NoError(t, err)
	require.NoError(t, repos.Discovery.Upsert(ctx, []domainmodel.DiscoveredModel{{ProviderID: providerID, UpstreamModelID: "m-long", Raw: raw}}))
	rows, err := repos.Discovery.ListByProvider(ctx, providerID)
	require.NoError(t, err)
	require.Len(t, rows, 1)

	publicID := "acme/long-draft"
	m, err := svc.CreateModel(ctx, "", catalogadmin.CreateModelInput{
		ModelAttributes: catalogadmin.ModelAttributes{PublicID: &publicID}, DiscoveredModelID: &rows[0].ID, Reason: "add",
	})
	require.NoError(t, err, "a 256-character name must not fail the draft's insert")

	var stored string
	require.NoError(t, db.Raw(`SELECT model_display_name FROM model_catalogs WHERE id = ?`, m.ID).Scan(&stored).Error)
	require.Equal(t, strings.Repeat("é", 255), stored)
}

// beforeRekey runs hook once, on its own connection, just before the rename
// re-keys the offerings: after the rename read them, before it writes.
type beforeRekey struct {
	domainmodel.ProviderModelRepository
	once sync.Once
	hook func() error
	err  error
}

func (r *beforeRekey) fire() { r.once.Do(func() { r.err = r.hook() }) }

func (r *beforeRekey) Update(ctx context.Context, pm *domainmodel.ProviderModel) error {
	r.fire()
	return r.ProviderModelRepository.Update(ctx, pm)
}

func (r *beforeRekey) SetModelKey(ctx context.Context, ids []uint, key string) error {
	r.fire()
	return r.ProviderModelRepository.SetModelKey(ctx, ids, key)
}

// A legacy provider-model PATCH takes no model lock, so it can commit new
// token limits between a draft rename's read of its offerings and its
// write. The rename writes the key alone (SetModelKey), so the new limits
// survive alongside the new key.
func TestDraftRenameKeepsAConcurrentTokenLimitEditPostgres(t *testing.T) {
	hooked := &beforeRekey{}
	svc, repos, db := newCatalogAdminWrapped(t, activeProviders{}, func(r catalogadmin.Repos) catalogadmin.Repos {
		hooked.ProviderModelRepository = r.Offerings
		r.Offerings = hooked
		return r
	})
	ctx := context.Background()

	var providerID uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_rename','openai','A') RETURNING id`).Scan(&providerID).Error)
	m := &domainmodel.ModelCatalog{PublicID: "acme/draft", ModelDisplayName: "Draft"}
	require.NoError(t, repos.Catalogs.Create(ctx, m))
	require.NoError(t, repos.Catalogs.SetLifecycle(ctx, m.ID, domainmodel.LifecycleDraft))
	pm := &domainmodel.ProviderModel{
		PublicID: "pmdl_rename_1", ProviderID: providerID, Kind: domainmodel.ProviderOpenAI, ModelCatalogID: &m.ID,
		ModelPublicID: "acme/draft", ModelDisplayName: "Draft", ProviderOriginalModelID: "draft",
		TokenLimits: &domainmodel.TokenLimits{ContextLength: 1000, MaxCompletionTokens: 100},
	}
	require.NoError(t, repos.Offerings.Create(ctx, pm))

	hooked.hook = func() error {
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return db.WithContext(wctx).Exec(`UPDATE provider_models SET token_limits = '{"context_length":2000,"max_completion_tokens":200}'::jsonb WHERE id = ?`, pm.ID).Error
	}
	newID := "acme/renamed"
	_, err := svc.UpdateModel(ctx, "", m.ID, catalogadmin.ModelAttributes{PublicID: &newID}, "rename")
	require.NoError(t, hooked.err, "the concurrent token-limit PATCH")
	require.NoError(t, err)

	var row struct {
		ModelPublicID string
		Context       int
		Completion    int
	}
	require.NoError(t, db.Raw(`SELECT model_public_id, (token_limits->>'context_length')::int AS context, (token_limits->>'max_completion_tokens')::int AS completion FROM provider_models WHERE id = ?`, pm.ID).Scan(&row).Error)
	require.Equal(t, newID, row.ModelPublicID)
	require.Equal(t, 2000, row.Context, "the rename must not write back the token limits it read")
	require.Equal(t, 200, row.Completion)
}
