package modelrepo

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// two syncs that list the same ids in opposite orders
// lock the stored rows in one order and so cannot deadlock. A third
// transaction holds row "a" so that both upserts are queued before either
// runs: the [a, b] one waits for "a" holding nothing; unsorted, the [b, a]
// one would lock "b" first and then wait for "a", and once "a" is released
// each would wait for the other's row (PostgreSQL aborts one with 40P01).
func TestDiscoveryUpsertLocksRowsInOneOrderPostgres(t *testing.T) {
	f := newOfferingFixture(t)
	pool := extraPool(t, f.db, 4)
	repo := NewDiscoveryRepository(transaction.NewDatabase(pool))
	ctx := context.Background()
	listing := func(ids ...string) []domainmodel.DiscoveredModel {
		out := []domainmodel.DiscoveredModel{}
		for _, id := range ids {
			out = append(out, domainmodel.DiscoveredModel{ProviderID: f.providerID, UpstreamModelID: id, Raw: json.RawMessage(`{"id":"` + id + `"}`)})
		}
		return out
	}
	require.NoError(t, repo.Upsert(ctx, listing("a", "b")))

	locked := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- pool.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var id uint
			if err := tx.Raw(`SELECT id FROM provider_discovered_models WHERE provider_id = ? AND upstream_model_id = 'a' FOR UPDATE`, f.providerID).Scan(&id).Error; err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case <-time.After(30 * time.Second):
		t.Fatal("the holder did not lock row a")
	}

	first := make(chan error, 1)
	go func() { first <- repo.Upsert(ctx, listing("a", "b")) }()
	waitForLockWaiters(t, f.db, 1, "provider_discovered_models")
	second := make(chan error, 1)
	go func() { second <- repo.Upsert(ctx, listing("b", "a")) }()
	waitForLockWaiters(t, f.db, 2, "provider_discovered_models")
	close(release)
	require.NoError(t, await(t, holderDone))

	require.NoError(t, await(t, first))
	require.NoError(t, await(t, second))
}
