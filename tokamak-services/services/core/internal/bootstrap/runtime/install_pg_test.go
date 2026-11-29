package runtime

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/domain/analytics/pricing"
	"tokamak/core/internal/domain/catalogadmin"
	"tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/offeringprice"
	"tokamak/core/internal/domain/pricesource"
	infrastructure "tokamak/core/internal/infra"
	"tokamak/core/internal/infra/catalog"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// pgInstall is Install's catalog on a fresh PostgreSQL schema, with the
// repositories and services wire_gen builds for the data initializer.
type pgInstall struct {
	db        *gorm.DB
	repos     catalogadmin.Repos
	tdb       *transaction.Database
	pms       *model.ProviderModelService
	providers *model.ProviderService
}

func newPGInstall(t *testing.T) *pgInstall {
	t.Helper()
	dsn := os.Getenv("TOKAMAK_CORE_TEST_DB_DSN")
	if dsn == "" {
		t.Skip("TOKAMAK_CORE_TEST_DB_DSN not set")
	}
	schema := "install_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	h := &pgInstall{db: db, tdb: tdb}
	h.repos = catalogadmin.Repos{
		Offerings: modelrepo.NewProviderModelGormRepository(tdb),
		Prices:    modelrepo.NewOfferingPriceRepository(tdb),
		Discovery: modelrepo.NewDiscoveryRepository(tdb),
		Catalogs:  modelrepo.NewModelCatalogGormRepository(tdb),
	}
	h.pms = model.NewProviderModelService(h.repos.Offerings, h.repos.Catalogs)
	h.providers = model.NewProviderService(modelrepo.NewProviderGormRepository(tdb), h.pms, model.NewModelCatalogService(h.repos.Catalogs), nil)
	return h
}

// initializer is the data initializer as wire_gen builds it.
func (h *pgInstall) initializer(resolver *offeringprice.Resolver) *DataInitializer {
	return &DataInitializer{
		Provider:             h.providers,
		ProviderModelService: h.pms,
		AdminConfigService:   adminconfig.NewService(noAdminConfig{}),
		PricingSource:        pricing.NewDBSource(h.pms, 0),
		PriceResolver:        resolver,
	}
}

func (h *pgInstall) provider(t *testing.T, publicID string, kind model.ProviderKind, name, metadata string) uint {
	t.Helper()
	var id uint
	require.NoError(t, h.db.Raw(`INSERT INTO providers(public_id, kind, display_name, base_url, metadata, created_at, updated_at)
		VALUES (?, ?, ?, 'http://upstream.test/v1', ?::jsonb, now(), now()) RETURNING id`,
		publicID, string(kind), name, metadata).Scan(&id).Error)
	return id
}

func (h *pgInstall) offering(t *testing.T, providerID uint, publicID, key string, lines ...model.PriceLine) uint {
	t.Helper()
	pm := &model.ProviderModel{PublicID: publicID, ProviderID: providerID, Kind: model.ProviderOpenAI,
		ModelPublicID: key, ModelDisplayName: key, ProviderOriginalModelID: key, Active: true,
		Pricing: model.Pricing{Lines: lines}}
	require.NoError(t, h.repos.Offerings.Create(context.Background(), pm))
	if len(lines) == 0 {
		require.NoError(t, h.db.Exec(`UPDATE provider_models SET pricing = '{"lines":[]}'::jsonb WHERE id = ?`, pm.ID).Error)
	}
	return pm.ID
}

func (h *pgInstall) active(t *testing.T, ids ...uint) []bool {
	t.Helper()
	out := make([]bool, len(ids))
	for i, id := range ids {
		require.NoError(t, h.db.Raw(`SELECT active FROM provider_models WHERE id = ?`, id).Scan(&out[i]).Error)
	}
	return out
}

func usd(unit model.PriceUnit, amount int64) model.PriceLine {
	return model.PriceLine{Unit: unit, Amount: model.MicroUSD(amount), Currency: "USD"}
}

func authorityConfig(t *testing.T) {
	t.Helper()
	loadConfig(t, map[string]string{
		"TOKAMAK_BILLING_MODE":          "authority",
		"TOKAMAK_BILLING_URL":           "http://billing:8093",
		"TOKAMAK_BILLING_SERVICE_TOKEN": "svc_billing",
	})
}

// The reviewer's readiness case on PostgreSQL: under one key, a prompt-only
// row, a completion-only row and an unpriced row that would borrow the two
// rows' lines. AUTHORITY boot judges the key rate left after its own
// deactivations: the two partial rows are unpriced, and so is their
// borrower once they are gone.
//
//   - With another priced model, the first Install deactivates all three and
//     a second Install finds nothing to change; the borrower is never left
//     active on a rate nobody serves.
//   - With no other priced model, the catalog is missing: the first Install
//     refuses before changing anything, and so does the second, rather than
//     the first leaving a catalog with no usable rate behind.
func TestInstallJudgesReadinessOnTheRowsLeftActivePostgres(t *testing.T) {
	for _, withPriced := range []bool{true, false} {
		t.Run(fmt.Sprintf("another priced model %v", withPriced), func(t *testing.T) {
			resetPricingHooks(t)
			authorityConfig(t)
			h := newPGInstall(t)
			// One provider per row: a provider serves a key once.
			p := h.provider(t, "prov_ready", model.ProviderOpenAI, "Ready", `{}`)
			p2 := h.provider(t, "prov_ready_2", model.ProviderOpenAI, "Ready 2", `{}`)
			p3 := h.provider(t, "prov_ready_3", model.ProviderOpenAI, "Ready 3", `{}`)
			// The borrower first (lowest id), so a single pass would judge it
			// while the partial rows still count in the key rate.
			borrower := h.offering(t, p3, "pmdl_borrower", "acme/split")
			prompt := h.offering(t, p, "pmdl_prompt", "acme/split", usd(model.Per1KPromptTokens, 3))
			completion := h.offering(t, p2, "pmdl_completion", "acme/split", usd(model.Per1KCompletionTokens, 9))
			ids := []uint{prompt, completion, borrower}
			var priced uint
			if withPriced {
				priced = h.offering(t, p, "pmdl_priced", "acme/priced", usd(model.Per1KPromptTokens, 1), usd(model.Per1KCompletionTokens, 2))
			}
			d := h.initializer(nil)
			ctx := context.Background()

			err := d.Install(ctx)
			if withPriced {
				require.NoError(t, err)
				require.Equal(t, []bool{false, false, false}, h.active(t, ids...),
					"the borrower's rate came only from rows this boot deactivated")
				require.Equal(t, []bool{true}, h.active(t, priced))
			} else {
				require.Error(t, err, "every row is unpriced once the partial rows are gone: a missing catalog")
				require.Equal(t, []bool{true, true, true}, h.active(t, ids...), "a refused boot changes nothing")
			}

			err = d.Install(ctx)
			if withPriced {
				require.NoError(t, err, "the second boot")
				require.Equal(t, []bool{true}, h.active(t, priced))
			} else {
				require.Error(t, err)
				require.Equal(t, []bool{true, true, true}, h.active(t, ids...))
			}
		})
	}
}

// The offering price resolver Install registers is cleared by the catalog
// admin service as wire builds it (infrastructure.ProvideCatalogAdminService,
// whose Invalidate calls pricing.OnPricingUpdated): after Install, a warm
// resolve, then a different default sell price written through that
// service, the next resolve returns the new price. Removing the production
// writer's hook call leaves the cached price.
func TestInstallResolverSeesASellPriceWrittenThroughTheWiredServicePostgres(t *testing.T) {
	resetPricingHooks(t)
	pricing.SetCacheInvalidator(nil)
	loadConfig(t, nil)
	h := newPGInstall(t)
	ctx := context.Background()

	p := h.provider(t, "prov_resolve", model.ProviderOpenAI, "Resolve", `{}`)
	m := &model.ModelCatalog{PublicID: "acme/resolve", ModelDisplayName: "Resolve"}
	require.NoError(t, h.repos.Catalogs.Create(ctx, m))
	require.NoError(t, h.repos.Catalogs.SetLifecycle(ctx, m.ID, model.LifecycleLive))
	first := model.Pricing{Lines: []model.PriceLine{usd(model.Per1KPromptTokens, 1), usd(model.Per1KCompletionTokens, 1)}}
	pm := &model.ProviderModel{PublicID: "pmdl_resolve", ProviderID: p, Kind: model.ProviderOpenAI, ModelCatalogID: &m.ID,
		ModelPublicID: "acme/resolve", ModelDisplayName: "Resolve", ProviderOriginalModelID: "resolve", Active: true, Pricing: first}
	require.NoError(t, h.repos.Offerings.Create(ctx, pm))

	resolver := offeringprice.NewResolver(h.repos.Prices)
	svc := infrastructure.ProvideCatalogAdminService(h.repos, catalog.NewUnitOfWork(h.tdb, h.repos), catalog.NewAuditSink(nil),
		h.providers, nil, nil)
	_, err := svc.AppendSellPrice(ctx, "", m.ID, nil, first, "first")
	require.NoError(t, err)

	require.NoError(t, h.initializer(resolver).Install(ctx))
	got, err := resolver.Resolve(ctx, pm)
	require.NoError(t, err)
	require.Equal(t, first.Lines, got.Sell.Lines, "the warm resolve")

	second := model.Pricing{Lines: []model.PriceLine{usd(model.Per1KPromptTokens, 5), usd(model.Per1KCompletionTokens, 7)}}
	_, err = svc.AppendSellPrice(ctx, "", m.ID, nil, second, "second")
	require.NoError(t, err)
	got, err = resolver.Resolve(ctx, pm)
	require.NoError(t, err)
	require.Equal(t, second.Lines, got.Sell.Lines, "the resolver kept the price cached before the write")
}

// TestInstallUnderOfferingsOverlaysTheAdmissionCatalogPostgres runs on PostgreSQL through Install as boot runs it: with
// PRICE_SOURCE=offerings and inbox sync, the preflight reads the catalog
// in one snapshot after the boot-time writers, and the admission catalog
// (the DBSource overlay) then reads the model's sell version for a real
// prompt line, not provider_models.pricing. With the offering's cost
// version closed, Install refuses and installs nothing.
func TestInstallUnderOfferingsOverlaysTheAdmissionCatalogPostgres(t *testing.T) {
	resetPricingHooks(t)
	t.Cleanup(func() { pricesource.Install(nil) })
	loadConfig(t, map[string]string{"PRICE_SOURCE": "offerings", "CATALOG_SYNC_MODE": "inbox"})
	h := newPGInstall(t)
	ctx := context.Background()

	p := h.provider(t, "prov_boot", model.ProviderOpenAI, "Boot", `{}`)
	m := &model.ModelCatalog{PublicID: "acme/boot", ModelDisplayName: "Boot"}
	require.NoError(t, h.repos.Catalogs.Create(ctx, m))
	require.NoError(t, h.repos.Catalogs.SetLifecycle(ctx, m.ID, model.LifecycleLive))
	legacy := model.Pricing{Lines: []model.PriceLine{usd(model.Per1KPromptTokens, 1), usd(model.Per1KCompletionTokens, 1)}}
	pm := &model.ProviderModel{PublicID: "pmdl_boot", ProviderID: p, Kind: model.ProviderOpenAI, ModelCatalogID: &m.ID,
		ModelPublicID: "acme/boot", ModelDisplayName: "Boot", ProviderOriginalModelID: "boot", Active: true, Pricing: legacy}
	require.NoError(t, h.repos.Offerings.Create(ctx, pm))
	sell := model.Pricing{Lines: []model.PriceLine{usd(model.Per1KPromptTokens, 3000), usd(model.Per1KCompletionTokens, 15000)}}
	_, err := h.repos.Prices.AppendSell(ctx, model.SellPriceVersion{ModelCatalogID: m.ID, Price: sell, Reason: "launch"})
	require.NoError(t, err)
	_, err = h.repos.Prices.AppendCost(ctx, model.CostVersion{ProviderModelID: pm.ID, Price: legacy, Source: model.CostSourceManual, Reason: "negotiated"})
	require.NoError(t, err)

	d := h.initializer(offeringprice.NewResolver(h.repos.Prices))
	seen := &isolationRecorder{OfferingPriceRepository: h.repos.Prices}
	d.OfferingPrices = seen
	d.DB = h.tdb
	require.NoError(t, d.Install(ctx))
	require.True(t, pricesource.Current().Authoritative())
	require.NotEmpty(t, seen.levels)
	for _, level := range seen.levels {
		require.Equal(t, "repeatable read/on", level, "the preflight reads its versions in one READ ONLY snapshot")
	}
	cat, ok, err := d.PricingSource.LookupCatalog("acme/boot")
	require.NoError(t, err)
	require.True(t, ok)
	var promptLine int64 = -1
	for _, l := range cat.Lines {
		if l.Unit == model.Per1KPromptTokens {
			promptLine = int64(l.Amount)
		}
	}
	require.EqualValues(t, 3000, promptLine, "the admission catalog's prompt line is the sell version, not the legacy 1")

	pricesource.Install(nil)
	require.NoError(t, h.repos.Prices.CloseCost(ctx, pm.ID, model.CostSourceManual, nil, "test"))
	err = h.initializer(offeringprice.NewResolver(h.repos.Prices)).withOfferings(h).Install(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no cost version")
	require.Equal(t, pricesource.Legacy, pricesource.Current().Mode(), "a refused boot installs nothing")
}

// withOfferings wires the offering price reads the cutover needs, as
// wire_gen does.
func (d *DataInitializer) withOfferings(h *pgInstall) *DataInitializer {
	d.OfferingPrices = h.repos.Prices
	d.DB = h.tdb
	return d
}

// isolationRecorder records the transaction each version read runs in
// ("<isolation>/<read only>", or "none" outside one).
type isolationRecorder struct {
	model.OfferingPriceRepository
	levels []string
}

func (r *isolationRecorder) record(ctx context.Context) {
	tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB)
	if !ok || tx == nil {
		r.levels = append(r.levels, "none")
		return
	}
	var level, readOnly string
	_ = tx.WithContext(ctx).Raw("SHOW transaction_isolation").Scan(&level).Error
	_ = tx.WithContext(ctx).Raw("SHOW transaction_read_only").Scan(&readOnly).Error
	r.levels = append(r.levels, level+"/"+readOnly)
}

func (r *isolationRecorder) OpenSells(ctx context.Context, ids []uint) (map[uint][]model.SellPriceVersion, error) {
	r.record(ctx)
	return r.OfferingPriceRepository.OpenSells(ctx, ids)
}

func (r *isolationRecorder) OpenCosts(ctx context.Context, ids []uint) (map[uint][]model.CostVersion, error) {
	r.record(ctx)
	return r.OfferingPriceRepository.OpenCosts(ctx, ids)
}
