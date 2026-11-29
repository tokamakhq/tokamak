package catalog

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/catalogadmin"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/transaction"
)

// countingAudit counts the catalog admin's audit entries per action.
type countingAudit struct {
	mu sync.Mutex
	n  map[string]int
}

func (a *countingAudit) Log(_ context.Context, e catalogadmin.Entry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.n == nil {
		a.n = map[string]int{}
	}
	a.n[e.Action]++
}

func (a *countingAudit) count(action string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.n[action]
}

// ignoreFixture is a catalog admin with an audit counter and one discovered
// row on a fresh schema.
type ignoreFixture struct {
	svc        *catalogadmin.Service
	repos      catalogadmin.Repos
	db         *gorm.DB
	audit      *countingAudit
	provider   uint
	discovered uint
}

func newIgnoreFixture(t *testing.T, wrap func(catalogadmin.Repos) catalogadmin.Repos) *ignoreFixture {
	t.Helper()
	_, repos, db := newCatalogAdmin(t)
	f := &ignoreFixture{repos: repos, db: db, audit: &countingAudit{}}
	used := repos
	if wrap != nil {
		used = wrap(repos)
	}
	f.svc = catalogadmin.NewService(catalogadmin.Deps{
		Repos: used, UnitOfWork: NewUnitOfWork(transaction.NewDatabase(db), used), Providers: activeProviders{}, Audit: f.audit,
	})
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name) VALUES ('prov_ign','openai','Ign') RETURNING id`).Scan(&f.provider).Error)
	require.NoError(t, db.Raw(`INSERT INTO provider_discovered_models
		(provider_id, upstream_model_id, raw, suggested_model_public_id, first_seen_at, last_seen_at)
		VALUES (?, 'acme-ign', '{}'::jsonb, 'acme/ign', now(), now()) RETURNING id`, f.provider).Scan(&f.discovered).Error)
	return f
}

func (f *ignoreFixture) ignoredAt(t *testing.T) *time.Time {
	t.Helper()
	var at *time.Time
	require.NoError(t, f.db.Raw(`SELECT ignored_at FROM provider_discovered_models WHERE id = ?`, f.discovered).Row().Scan(&at))
	return at
}

// A second ignore of a discovered row is a successful no-op that writes no
// audit entry and keeps the first timestamp, also when it runs while the
// first is in flight: it waits for the first's row lock, and its conditional
// UPDATE (WHERE ignored_at IS NULL) then matches nothing. It used to decide
// from an unlocked read taken before the wait, overwrite the timestamp and
// audit a second ignore.
func TestIgnoreDiscoveredIsIdempotentUnderConcurrencyPostgres(t *testing.T) {
	f := newIgnoreFixture(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The first ignore, in flight: its UPDATE holds the row lock.
	first := f.db.WithContext(ctx).Begin()
	require.NoError(t, first.Error)
	defer first.Rollback()
	require.NoError(t, first.Exec(`UPDATE provider_discovered_models SET ignored_at = clock_timestamp() - interval '1 minute'
		WHERE id = ? AND ignored_at IS NULL`, f.discovered).Error)
	var pid int64
	require.NoError(t, first.Raw(`SELECT pg_backend_pid()`).Scan(&pid).Error)

	type result struct {
		d   *domainmodel.DiscoveredModel
		err error
	}
	done := make(chan result, 1)
	errs := make(chan error, 1)
	go func() {
		d, err := f.svc.IgnoreDiscovered(ctx, "1", f.discovered, "duplicate click")
		done <- result{d, err}
		errs <- err
	}()
	waitBlockedBy(t, ctx, f.db, pid, errs, "the second ignore")
	require.NoError(t, first.Commit().Error)
	want := f.ignoredAt(t)
	require.NotNil(t, want)

	var got result
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("the second ignore never finished")
	}
	require.NoError(t, got.err)
	require.NotNil(t, got.d.IgnoredAt)
	require.True(t, want.Equal(*got.d.IgnoredAt), "returned %v; want the first ignore's %v", got.d.IgnoredAt, want)
	require.True(t, want.Equal(*f.ignoredAt(t)), "the second ignore overwrote the first's timestamp")
	require.Zero(t, f.audit.count(catalogadmin.ActionDiscoveredIgnore), "the no-op ignore wrote an audit entry")

	// A sequential repeat: still a no-op.
	d, err := f.svc.IgnoreDiscovered(ctx, "1", f.discovered, "again")
	require.NoError(t, err)
	require.True(t, want.Equal(*d.IgnoredAt))
	require.Zero(t, f.audit.count(catalogadmin.ActionDiscoveredIgnore))
}

// pausingDiscovery holds the catalog admin's transaction right after its
// ignore UPDATE, until released.
type pausingDiscovery struct {
	domainmodel.DiscoveryRepository
	updated chan<- struct{}
	release <-chan struct{}
}

func (p pausingDiscovery) SetIgnored(ctx context.Context, id uint) (bool, error) {
	changed, err := p.DiscoveryRepository.SetIgnored(ctx, id)
	p.updated <- struct{}{}
	<-p.release
	return changed, err
}

// An ignore and sync's mapping claim (MapIfOpen) of the same row interleave:
// the claim waits for the ignore's row lock and then finds the row ignored,
// so it maps nothing; the ignore is audited once.
func TestIgnoreDiscoveredAndTheSyncMappingClaimInterleavePostgres(t *testing.T) {
	updated := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newIgnoreFixture(t, func(r catalogadmin.Repos) catalogadmin.Repos {
		r.Discovery = pausingDiscovery{DiscoveryRepository: r.Discovery, updated: updated, release: release}
		return r
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var pmID uint
	require.NoError(t, f.db.Raw(`INSERT INTO provider_models (provider_id, public_id, kind, model_public_id, model_display_name, provider_original_model_id, pricing, active)
		VALUES (?, 'pmdl_ign', 'openai', 'acme/ign', 'Ign', 'acme-ign', '{}'::jsonb, false) RETURNING id`, f.provider).Scan(&pmID).Error)

	ignored := make(chan error, 1)
	go func() {
		_, err := f.svc.IgnoreDiscovered(ctx, "1", f.discovered, "not wanted")
		ignored <- err
	}()
	select {
	case <-updated:
	case <-ctx.Done():
		t.Fatal("the ignore never reached its UPDATE")
	}

	claimed := make(chan bool, 1)
	claimErr := make(chan error, 1)
	go func() {
		ok, err := f.repos.Discovery.MapIfOpen(ctx, f.discovered, pmID)
		claimed <- ok
		claimErr <- err
	}()
	// The claim waits on the row lock the ignore's transaction holds.
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int64
		require.NoError(t, f.db.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%provider_discovered_models%' AND datname = current_database()`).Scan(&waiting).Error)
		if waiting > 0 {
			break
		}
		require.True(t, time.Now().Before(deadline), "the mapping claim never waited for the ignore's row lock")
		time.Sleep(20 * time.Millisecond)
	}
	close(release)

	select {
	case err := <-ignored:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the ignore never finished")
	}
	select {
	case ok := <-claimed:
		require.NoError(t, <-claimErr)
		require.False(t, ok, "the mapping claim mapped a row ignored while it waited")
	case <-ctx.Done():
		t.Fatal("the mapping claim never finished")
	}
	var mapped *uint
	require.NoError(t, f.db.Raw(`SELECT provider_model_id FROM provider_discovered_models WHERE id = ?`, f.discovered).Row().Scan(&mapped))
	require.Nil(t, mapped)
	require.NotNil(t, f.ignoredAt(t))
	require.Equal(t, 1, f.audit.count(catalogadmin.ActionDiscoveredIgnore))
}
