package modelrepo

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"tokamak/core/internal/domain/analytics/pricing"
	domainmodel "tokamak/core/internal/domain/model"
)

func intPtr(v int) *int { return &v }

func TestResumeWritesNullPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	at := time.Now().UTC().Truncate(time.Microsecond)

	require.Error(t, f.models.Pause(ctx, f.pm1.ID, "bogus", at))
	require.NoError(t, f.models.Pause(ctx, f.pm1.ID, domainmodel.PausedReasonAdmin, at))
	paused, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.NotNil(t, paused.PausedAt)
	require.True(t, at.Equal(*paused.PausedAt))
	require.Equal(t, domainmodel.PausedReasonAdmin, paused.PausedReason)
	require.True(t, paused.Active, "a pause keeps the active flag")
	require.False(t, paused.Eligible())

	require.NoError(t, f.models.Resume(ctx, f.pm1.ID))
	var nulls int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM provider_models WHERE id = ? AND paused_at IS NULL AND paused_reason IS NULL`, f.pm1.ID).Scan(&nulls).Error)
	require.Equal(t, int64(1), nulls)
	resumed, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.True(t, resumed.Eligible())
}

func TestSetRoutePositionsWritesZeroAndNullPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(0), f.pm2.ID: intPtr(5)}))
	one, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, intPtr(0), one.RoutePosition)
	two, err := f.models.FindByID(ctx, f.pm2.ID)
	require.NoError(t, err)
	require.Equal(t, intPtr(5), two.RoutePosition)

	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm2.ID: nil}))
	two, err = f.models.FindByID(ctx, f.pm2.ID)
	require.NoError(t, err)
	require.Nil(t, two.RoutePosition)
	one, err = f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, intPtr(0), one.RoutePosition, "only the named offering changes")

	require.NoError(t, f.models.SetMissedSyncs(ctx, map[uint]int{f.pm1.ID: 2}))
	require.NoError(t, f.models.SetMissedSyncs(ctx, map[uint]int{f.pm1.ID: 0}))
	one, err = f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, 0, one.MissedSyncs)

	require.Error(t, f.models.SetRoutePositions(ctx, map[uint]*int{999999: intPtr(1)}), "an unknown offering is an error")
}

// A whole-row Update, as the old admin endpoints and sync do, must not undo
// what the dedicated methods wrote, even from a stale or altered struct.
func TestStructUpdateLeavesOfferingColumnsAndLifecyclePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	created, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, domainmodel.LifecycleDraft, created.Lifecycle, "a created model starts as draft")

	require.NoError(t, f.models.SetRoutePositions(ctx, map[uint]*int{f.pm1.ID: intPtr(3)}))
	require.NoError(t, f.models.SetMissedSyncs(ctx, map[uint]int{f.pm1.ID: 1}))
	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleLive))

	row, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	row.ModelDisplayName = "Renamed"
	row.RoutePosition = intPtr(9)
	row.MissedSyncs = 0
	require.NoError(t, f.models.Update(ctx, row))
	stored, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", stored.ModelDisplayName)
	require.Equal(t, intPtr(3), stored.RoutePosition)
	require.Equal(t, 1, stored.MissedSyncs)

	catalog, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, domainmodel.LifecycleLive, catalog.Lifecycle)
	catalog.ModelDisplayName = "Renamed model"
	catalog.Lifecycle = domainmodel.LifecycleRetired
	require.NoError(t, f.catalogs.Update(ctx, catalog))
	catalog, err = f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed model", catalog.ModelDisplayName)
	require.Equal(t, domainmodel.LifecycleLive, catalog.Lifecycle)
}

func TestSetLifecycleWritesActivePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleRetired))
	c, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, domainmodel.LifecycleRetired, c.Lifecycle)
	require.NotNil(t, c.Active)
	require.False(t, *c.Active)

	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleLive))
	c, err = f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, domainmodel.LifecycleLive, c.Lifecycle)
	require.True(t, *c.Active)

	require.Error(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, "bogus"))
	require.Error(t, f.catalogs.SetLifecycle(ctx, 999999, domainmodel.LifecycleLive))
}

func TestSetPricingMirrorMarksManualPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm1.ID, priceOf(4242)))
	row, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, priceOf(4242), row.Pricing)
	require.Equal(t, domainmodel.PricingSourceManual, row.PricingSource)
}

// SetActive writes active alone: a price another writer committed stays.
func TestSetActiveWritesOnlyActivePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm1.ID, priceOf(4242)))
	before, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.NoError(t, f.models.SetActive(ctx, f.pm1.ID, !before.Active))
	row, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, !before.Active, row.Active)
	require.Equal(t, priceOf(4242), row.Pricing)
	require.Equal(t, domainmodel.PricingSourceManual, row.PricingSource)
	require.Error(t, f.models.SetActive(ctx, 999999, true))
}

// SetUpstreamModelID writes provider_original_model_id alone: the public
// route, price and activation stay.
func TestSetUpstreamModelIDWritesOnlyTheUpstreamIDPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm1.ID, priceOf(4242)))
	before, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.NoError(t, f.models.SetUpstreamModelID(ctx, f.pm1.ID, "renamed-upstream"))
	row, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, "renamed-upstream", row.ProviderOriginalModelID)
	require.Equal(t, before.ModelPublicID, row.ModelPublicID)
	require.Equal(t, before.Active, row.Active)
	require.Equal(t, priceOf(4242), row.Pricing)
	require.Error(t, f.models.SetUpstreamModelID(ctx, 999999, "x"))
}

func TestLockByModelKeyNeedsTransactionPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	require.Error(t, f.models.LockByModelKey(ctx, f.catalog.PublicID))
	require.NoError(t, f.tx.WithinTransaction(ctx, func(ctx context.Context) error {
		return f.models.LockByModelKey(ctx, f.catalog.PublicID)
	}))
}

// The routing lookup returns rows in id order whatever order the database
// would otherwise use. The lookup the analytics estimator prices from keeps
// main's unordered query, so its estimate is the first priced row in the
// database's own order, as before offerings existed.
func TestModelKeyLookupOrdersByIDPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	text := func(prompt domainmodel.MicroUSD) domainmodel.Pricing {
		return domainmodel.Pricing{Lines: []domainmodel.PriceLine{
			{Unit: domainmodel.Per1KPromptTokens, Amount: prompt, Currency: "USD"},
			{Unit: domainmodel.Per1KCompletionTokens, Amount: prompt, Currency: "USD"},
		}}
	}
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm1.ID, text(1000)))
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm2.ID, text(2000)))
	// Rewriting the first row moves it after the second in heap order.
	require.NoError(t, f.db.Exec(`UPDATE provider_models SET category = 'moved' WHERE id = ?`, f.pm1.ID).Error)
	var heap []uint
	require.NoError(t, f.db.Raw(`SELECT id FROM provider_models WHERE model_public_id = ? AND deleted_at IS NULL`, f.catalog.PublicID).Scan(&heap).Error)
	require.Equal(t, []uint{f.pm2.ID, f.pm1.ID}, heap, "the fixture stores the higher id first")

	svc := domainmodel.NewProviderModelService(f.models, f.catalogs)
	rows, err := svc.FindByModelKey(ctx, f.catalog.PublicID)
	require.NoError(t, err)
	require.Equal(t, heap, rowIDs(rows), "the estimator's lookup keeps the unordered query")
	rate, found := pricing.NewDBSource(svc, time.Minute).Lookup(f.catalog.PublicID)
	require.True(t, found)
	require.True(t, rate.PromptPrice.Equal(decimal.RequireFromString("0.000002")), "estimated at the first row in storage order, got %s", rate.PromptPrice)

	rows, err = svc.FindActiveByModelKey(ctx, f.catalog.PublicID)
	require.NoError(t, err)
	require.Equal(t, []uint{f.pm1.ID, f.pm2.ID}, rowIDs(rows), "routing reads in id order")
}

func rowIDs(rows []*domainmodel.ProviderModel) []uint {
	out := make([]uint, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// The old PATCH writes only its own columns. Built from a read taken before a
// Models-area write, it leaves that write's price, activation and pause alone.
func TestUpdateEditableColumnsKeepsConcurrentWritesPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	stale, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)

	at := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, f.models.SetPricingMirror(ctx, f.pm1.ID, priceOf(4242)))
	require.NoError(t, f.db.Exec(`UPDATE provider_models SET active = false WHERE id = ?`, f.pm1.ID).Error)
	require.NoError(t, f.models.Pause(ctx, f.pm1.ID, domainmodel.PausedReasonAdmin, at))

	stale.ModelDisplayName = "Renamed"
	stale.ModelOrderNumber = 0
	stale.TokenLimits = &domainmodel.TokenLimits{ContextLength: 10, MaxCompletionTokens: 5}
	require.NoError(t, f.models.UpdateEditableColumns(ctx, stale, []string{
		domainmodel.ProviderModelColumnDisplayName,
		domainmodel.ProviderModelColumnModelOrderNumber,
		domainmodel.ProviderModelColumnTokenLimits,
	}))

	stored, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.Equal(t, "Renamed", stored.ModelDisplayName)
	require.Equal(t, stale.TokenLimits, stored.TokenLimits)
	require.Equal(t, priceOf(4242), stored.Pricing, "the concurrent price write survives")
	require.Equal(t, domainmodel.PricingSourceManual, stored.PricingSource)
	require.False(t, stored.Active, "the concurrent deactivation survives")
	require.NotNil(t, stored.PausedAt, "the concurrent pause survives")
	require.True(t, at.Equal(*stored.PausedAt))

	require.Error(t, f.models.UpdateEditableColumns(ctx, stale, []string{"pricing"}), "pricing is not editable here")
	require.Error(t, f.models.UpdateEditableColumns(ctx, stale, []string{"active"}), "active is not editable here")
	stale.ID = 999999
	require.Error(t, f.models.UpdateEditableColumns(ctx, stale, []string{domainmodel.ProviderModelColumnDisplayName}), "an unknown offering is an error")
}

// The old catalog PATCH writes only its own columns, so a stale active flag
// never undoes a lifecycle change.
func TestCatalogUpdateEditableColumnsKeepsLifecyclePostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleLive))
	stale, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleRetired))

	stale.Family = "acme"
	stale.SupportsTools = false
	require.NoError(t, f.catalogs.UpdateEditableColumns(ctx, stale, []string{
		domainmodel.ModelCatalogColumnFamily, domainmodel.ModelCatalogColumnSupportsTools,
	}))

	stored, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, "acme", stored.Family)
	require.False(t, stored.SupportsTools, "a false value is written")
	require.Equal(t, domainmodel.LifecycleRetired, stored.Lifecycle)
	require.NotNil(t, stored.Active)
	require.False(t, *stored.Active, "the concurrent retire survives")
	require.Error(t, f.catalogs.UpdateEditableColumns(ctx, stale, []string{"active"}))
}

// Legacy sync refreshes a catalog from a struct read before a retirement
// committed. The refresh writes its fields but never active or lifecycle, so
// the model stays retired and inactive.
func TestCatalogRefreshFromAStaleStructKeepsRetirementPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()

	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleLive))
	stale, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.NotNil(t, stale.Active)
	require.True(t, *stale.Active)
	require.NoError(t, f.catalogs.SetLifecycle(ctx, f.catalog.ID, domainmodel.LifecycleRetired))

	stale.ModelDisplayName = "Refreshed by sync"
	stale.Status = domainmodel.ModelCatalogStatusFilled
	require.NoError(t, f.catalogs.Update(ctx, stale))

	stored, err := f.catalogs.FindByID(ctx, f.catalog.ID)
	require.NoError(t, err)
	require.Equal(t, "Refreshed by sync", stored.ModelDisplayName, "the refresh still writes its fields")
	require.Equal(t, domainmodel.LifecycleRetired, stored.Lifecycle)
	require.NotNil(t, stored.Active)
	require.False(t, *stored.Active, "the stale active=true is not written back")
}

// SetMissListedAt records a miss's listing time and never moves it
// backwards: a miss from an older listing applied late leaves the newer time.
// A whole-row Update does not write it.
func TestSetMissListedAtNeverMovesBackPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	ctx := context.Background()
	newer := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	older := newer.Add(-time.Hour)

	require.NoError(t, f.models.SetMissListedAt(ctx, []uint{f.pm1.ID}, newer))
	require.NoError(t, f.models.SetMissListedAt(ctx, []uint{f.pm1.ID}, older))
	require.NoError(t, f.models.SetMissListedAt(ctx, nil, older), "no ids writes nothing")
	one, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.NotNil(t, one.LastMissListedAt)
	require.True(t, newer.Equal(*one.LastMissListedAt), "got %v; want the newer listing time", one.LastMissListedAt)
	two, err := f.models.FindByID(ctx, f.pm2.ID)
	require.NoError(t, err)
	require.Nil(t, two.LastMissListedAt, "only the named offering changes")

	one.LastMissListedAt = nil
	require.NoError(t, f.models.Update(ctx, one))
	again, err := f.models.FindByID(ctx, f.pm1.ID)
	require.NoError(t, err)
	require.NotNil(t, again.LastMissListedAt, "a struct update leaves it")
}
