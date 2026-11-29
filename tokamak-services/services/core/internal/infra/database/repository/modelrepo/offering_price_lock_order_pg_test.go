package modelrepo

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/dbutil"
	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
	"tokamak/core/internal/infra/database/transaction"
)

// poolWith is extraPool with extra connection parameters appended to the
// DSN, such as a default transaction isolation.
func poolWith(t *testing.T, db *gorm.DB, size int, extra string) *gorm.DB {
	t.Helper()
	var schema string
	require.NoError(t, db.Raw(`SELECT current_schema()`).Scan(&schema).Error)
	dsn, err := dbutil.WithSearchPath(os.Getenv("TOKAMAK_CORE_TEST_DB_DSN"), schema)
	require.NoError(t, err)
	pool, err := database.Connect(database.Config{DatabaseURL: dsn + "&" + extra, MaxOpen: size, MaxIdle: size})
	require.NoError(t, err)
	t.Cleanup(func() {
		if raw, err := pool.DB(); err == nil {
			_ = raw.Close()
		}
	})
	return pool
}

// F1: a caller's REPEATABLE READ transaction whose snapshot
// predates a version another writer appended and closed must not commit an
// overlapping version. The one-open unique index cannot catch it (the other
// version is closed) and the interval CHECK looks at one row only, so the
// repository refuses a caller's transaction that is not READ COMMITTED
// before it writes.
func TestOfferingPriceRefusesAStaleSnapshotCallerPostgres(t *testing.T) {
	for _, w := range priceWriters {
		t.Run(w.name, func(t *testing.T) {
			f := newOfferingFixture(t)
			pool := extraPool(t, f.db, 4)
			tx := transaction.NewDatabase(pool)
			repo := NewOfferingPriceRepository(tx)
			ctx := context.Background()
			now := time.Now().UTC()

			err := pool.WithContext(ctx).Transaction(func(stale *gorm.DB) error {
				var n int
				if err := stale.Raw(`SELECT count(*) FROM ` + w.table).Scan(&n).Error; err != nil {
					return err
				}
				// Another connection appends a version and closes it after
				// this snapshot was taken.
				if err := w.append(ctx, repo, f, now.Add(-2*time.Hour)); err != nil {
					return err
				}
				if err := w.close(ctx, repo, f); err != nil {
					return err
				}
				return w.append(transaction.WithTx(ctx, stale), repo, f, now.Add(-time.Hour))
			}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
			require.Error(t, err, "the stale snapshot must not write")
			require.ErrorIs(t, err, domainmodel.ErrPriceVersionIsolation)
			requireNoInvertedOrOverlapping(t, f.db, w.table)
		})
	}
}

// F1: a transaction the repository starts itself is READ COMMITTED even
// when the server's default is REPEATABLE READ. The writer's snapshot is
// taken before it waits for the key's lock; once the holder (which appended
// and closed a version) commits, the writer must see that version and
// refuse a start inside it, not commit an overlap.
func TestOfferingPriceOwnTransactionIsReadCommittedPostgres(t *testing.T) {
	for _, w := range priceWriters {
		t.Run(w.name, func(t *testing.T) {
			f := newOfferingFixture(t)
			holderTx := transaction.NewDatabase(extraPool(t, f.db, 2))
			holder := NewOfferingPriceRepository(holderTx)
			rr := poolWith(t, f.db, 2, "default_transaction_isolation=repeatable%20read")
			var def string
			require.NoError(t, rr.Raw(`SHOW default_transaction_isolation`).Scan(&def).Error)
			require.Equal(t, "repeatable read", def, "the fixture's default")
			owned := NewOfferingPriceRepository(transaction.NewDatabase(rr))
			ctx := context.Background()
			now := time.Now().UTC()

			release, holderDone := runHolding(t, ctx, holderTx, func(ctx context.Context) error {
				if err := w.append(ctx, holder, f, now.Add(-2*time.Hour)); err != nil {
					return err
				}
				return w.close(ctx, holder, f)
			})
			late := make(chan error, 1)
			go func() { late <- w.append(ctx, owned, f, now.Add(-time.Hour)) }()
			waitForLockWaiters(t, f.db, 1, "")
			release()
			require.NoError(t, await(t, holderDone))

			err := await(t, late)
			require.Error(t, err, "starts inside the version the holder closed")
			require.Equal(t, platformerrors.ErrorTypeValidation, errorType(t, err), "%v", err)
			requireNoInvertedOrOverlapping(t, f.db, w.table)
		})
	}
}

// lockOrderCase is one F2 interleaving: a holder transaction takes a parent
// row lock the way inbox sync or the catalog admin does, a standalone write
// of the same key starts and blocks, then the holder writes that key too.
type lockOrderCase struct {
	name string
	// seed runs first, outside both transactions.
	seed func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error
	// hold takes the holder's parent row lock in its transaction.
	hold func(ctx context.Context, tx *transaction.Database, f *offeringFixture) error
	// standalone is the write in a transaction the repository starts.
	standalone func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error
	// write is the holder's own write of the key, after standalone blocked.
	write func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error
	table string
}

func lockOfferings(ctx context.Context, tx *transaction.Database, f *offeringFixture) error {
	return (&ProviderModelGormRepository{db: tx}).LockByModelKey(ctx, f.catalog.PublicID)
}

func lockModelRow(ctx context.Context, tx *transaction.Database, f *offeringFixture) error {
	return (&ModelCatalogGormRepository{db: tx}).LockForUpdate(ctx, f.catalog.ID)
}

func appendCostAt(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, at time.Time) error {
	_, err := repo.AppendCost(ctx, domainmodel.CostVersion{ProviderModelID: f.pm1.ID, Price: priceOf(10), Source: domainmodel.CostSourceManual, EffectiveFrom: at})
	return err
}

func appendSellAt(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, offering *uint, at time.Time) error {
	_, err := repo.AppendSell(ctx, domainmodel.SellPriceVersion{ModelCatalogID: f.catalog.ID, ProviderModelID: offering, Price: priceOf(10), EffectiveFrom: at})
	return err
}

var lockOrderCases = []lockOrderCase{
	{
		name: "cost-append/offering-lock",
		hold: lockOfferings,
		standalone: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendCostAt(ctx, repo, f, now.Add(time.Hour))
		},
		write: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendCostAt(ctx, repo, f, now.Add(-time.Hour))
		},
		table: "offering_costs",
	},
	{
		name: "cost-close/offering-lock",
		seed: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendCostAt(ctx, repo, f, now.Add(-2*time.Hour))
		},
		hold: lockOfferings,
		standalone: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendCostAt(ctx, repo, f, now.Add(time.Hour))
		},
		write: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, _ time.Time) error {
			return repo.CloseCost(ctx, f.pm1.ID, domainmodel.CostSourceManual, nil, "test")
		},
		table: "offering_costs",
	},
	{
		name: "sell-append/model-lock",
		hold: lockModelRow,
		standalone: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, nil, now.Add(time.Hour))
		},
		write: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, nil, now.Add(-time.Hour))
		},
		table: "model_sell_prices",
	},
	{
		name: "sell-close/model-lock",
		seed: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, nil, now.Add(-2*time.Hour))
		},
		hold: lockModelRow,
		standalone: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, nil, now.Add(time.Hour))
		},
		write: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, _ time.Time) error {
			return repo.CloseSell(ctx, f.catalog.ID, nil, nil, "test")
		},
		table: "model_sell_prices",
	},
	{
		name: "sell-override/offering-lock",
		hold: lockOfferings,
		standalone: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, &f.pm1.ID, now.Add(time.Hour))
		},
		write: func(ctx context.Context, repo *OfferingPriceRepository, f *offeringFixture, now time.Time) error {
			return appendSellAt(ctx, repo, f, &f.pm1.ID, now.Add(-time.Hour))
		},
		table: "model_sell_prices",
	},
}

// F2: a holder that locked the offering rows (LockByModelKey,
// as inbox sync and the catalog admin's lockOffering do) or the model row
// (LockForUpdate, as lockModel does) and then writes a price of that key
// must not deadlock with a standalone write of the same key. Every writer
// takes the parent rows' locks before the key's advisory lock, so the
// standalone write waits at the parent, holding nothing the holder needs.
// Without that order the standalone write takes the advisory lock, blocks
// on the foreign key's KEY SHARE lock of the parent, and the holder then
// waits for the advisory lock: PostgreSQL aborts one with 40P01.
func TestOfferingPriceParentLockBeforeKeyLockPostgres(t *testing.T) {
	for _, c := range lockOrderCases {
		t.Run(c.name, func(t *testing.T) {
			f := newOfferingFixture(t)
			pool := extraPool(t, f.db, 4)
			tx := transaction.NewDatabase(pool)
			repo := NewOfferingPriceRepository(tx)
			ctx := context.Background()
			now := time.Now().UTC()
			if c.seed != nil {
				require.NoError(t, c.seed(ctx, repo, f, now))
			}

			locked := make(chan error, 1)
			proceed := make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				holderDone <- tx.WithinTransaction(ctx, func(ctx context.Context) error {
					err := c.hold(ctx, tx, f)
					locked <- err
					if err != nil {
						return err
					}
					<-proceed
					return c.write(ctx, repo, f, now)
				})
			}()
			require.NoError(t, await(t, locked))

			standalone := make(chan error, 1)
			go func() { standalone <- c.standalone(ctx, repo, f, now) }()
			waitForLockWaiters(t, f.db, 1, "")
			close(proceed)

			require.NoError(t, await(t, holderDone), "the holder must not be aborted")
			require.NoError(t, await(t, standalone), "the standalone write must not be aborted")
			requireNoInvertedOrOverlapping(t, f.db, c.table)
		})
	}
}
