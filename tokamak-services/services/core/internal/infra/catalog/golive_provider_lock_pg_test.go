package catalog

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/repository/modelrepo"
	"tokamak/core/internal/infra/database/transaction"
)

// hookedAdminProviders is dbProviders that runs hook once, with the
// caller's transaction context, around the locked provider read: before it
// when before is set, else right after it.
type hookedAdminProviders struct {
	dbProviders
	mu     sync.Mutex
	before bool
	hook   func(ctx context.Context)
}

func (p *hookedAdminProviders) ActiveForShare(ctx context.Context, ids []uint) (map[uint]bool, error) {
	p.mu.Lock()
	hook := p.hook
	p.hook = nil
	p.mu.Unlock()
	if hook != nil && p.before {
		hook(ctx)
	}
	active, err := p.dbProviders.ActiveForShare(ctx, ids)
	if hook != nil && !p.before {
		hook(ctx)
	}
	return active, err
}

// goLiveRace is a draft model ready to go live: a complete default sell
// price and one active offering on an active provider, its only eligible
// offering.
type goLiveRace struct {
	providers  *hookedAdminProviders
	db         *gorm.DB
	modelID    uint
	providerID uint
	golive     func() error
}

func newGoLiveRace(t *testing.T) *goLiveRace {
	t.Helper()
	providers := &hookedAdminProviders{}
	svc, repos, db := newCatalogAdminWith(t, providers)
	providers.repo = modelrepo.NewProviderGormRepository(transaction.NewDatabase(db))
	ctx := context.Background()

	var p uint
	require.NoError(t, db.Raw(`INSERT INTO providers(public_id, kind, display_name, active) VALUES ('prov_golive','openai','P', true) RETURNING id`).Scan(&p).Error)
	model := &domainmodel.ModelCatalog{PublicID: "acme/golive", ModelDisplayName: "G"}
	require.NoError(t, repos.Catalogs.Create(ctx, model))
	complete := domainmodel.Pricing{Lines: []domainmodel.PriceLine{{Unit: domainmodel.Per1KPromptTokens, Amount: 3, Currency: "USD"},
		{Unit: domainmodel.Per1KCompletionTokens, Amount: 9, Currency: "USD"}}}
	pm := &domainmodel.ProviderModel{PublicID: "pmdl_golive", ProviderID: p, Kind: domainmodel.ProviderOpenAI,
		ModelCatalogID: &model.ID, ModelPublicID: model.PublicID, ModelDisplayName: "G", ProviderOriginalModelID: "g", Active: true, Pricing: complete}
	require.NoError(t, repos.Offerings.Create(ctx, pm))
	_, err := svc.AppendSellPrice(ctx, "", model.ID, nil, complete, "default")
	require.NoError(t, err)
	return &goLiveRace{providers: providers, db: db, modelID: model.ID, providerID: p, golive: func() error {
		_, _, err := svc.ChangeLifecycle(ctx, "", model.ID, domainmodel.LifecycleLive, "launch")
		return err
	}}
}

// disableRecordingPID disables the provider in a transaction of its own and
// stores the backend running it in pid before its UPDATE.
func (r *goLiveRace) disableRecordingPID(pid *atomic.Int64) error {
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
	if err := tx.Exec(`UPDATE providers SET active = false WHERE id = ?`, r.providerID).Error; err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

func (r *goLiveRace) lifecycle(t *testing.T) domainmodel.Lifecycle {
	t.Helper()
	var l string
	require.NoError(t, r.db.Raw(`SELECT lifecycle FROM model_catalogs WHERE id = ?`, r.modelID).Scan(&l).Error)
	return domainmodel.Lifecycle(l)
}

// A provider disable committed after go-live took the model lock but before
// it read the providers is seen: the model has no eligible offering left and
// stays a draft.
func TestGoLiveSeesAProviderDisabledBeforeItsReadPostgres(t *testing.T) {
	r := newGoLiveRace(t)
	r.providers.before = true
	r.providers.hook = func(context.Context) {
		var pid atomic.Int64
		if err := r.disableRecordingPID(&pid); err != nil {
			t.Errorf("disable the provider: %v", err)
		}
	}
	err := r.golive()
	require.True(t, platformerrors.IsErrorType(err, platformerrors.ErrorTypeConflict), "error %v; want the go-live block", err)
	require.Contains(t, err.Error(), "no offering is eligible")
	require.Equal(t, domainmodel.LifecycleDraft, r.lifecycle(t))
}

// A provider disable that starts while go-live decides, right after its
// provider read, waits for the go-live transaction: the checklist is decided
// on a provider state no disable has overtaken. The disabling backend is
// blocked by go-live's backend (pg_blocking_pids). Without the FOR SHARE
// read the disable commits first and the model goes live on a provider that
// is already disabled.
func TestGoLiveHoldsOffAConcurrentProviderDisablePostgres(t *testing.T) {
	r := newGoLiveRace(t)
	disabled := make(chan error, 1)
	var disablePID atomic.Int64
	var committedFirst, waited bool
	r.providers.hook = func(ctx context.Context) {
		tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB)
		if !ok {
			t.Errorf("the provider read ran outside the go-live transaction")
			return
		}
		var goLivePID int64
		if err := tx.Raw(`SELECT pg_backend_pid()`).Scan(&goLivePID).Error; err != nil {
			t.Errorf("read the go-live backend: %v", err)
			return
		}
		go func() { disabled <- r.disableRecordingPID(&disablePID) }()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			select {
			case err := <-disabled:
				disabled <- err
				committedFirst = true
				return
			default:
			}
			pid := disablePID.Load()
			if pid == 0 {
				continue
			}
			var blocked bool
			if err := r.db.Raw(`SELECT ?::int = ANY(pg_blocking_pids(?::int))`, goLivePID, pid).Scan(&blocked).Error; err != nil {
				t.Errorf("read the disabling backend's blockers: %v", err)
				return
			}
			if blocked {
				waited = true
				return
			}
		}
	}
	require.NoError(t, r.golive(), "decided while the provider was active")

	select {
	case err := <-disabled:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the provider disable never finished")
	}
	require.False(t, committedFirst, "the provider disable committed while go-live was deciding on the provider state it had read")
	require.True(t, waited, "the provider disable did not wait for the go-live transaction")
	require.Equal(t, domainmodel.LifecycleLive, r.lifecycle(t))
}
