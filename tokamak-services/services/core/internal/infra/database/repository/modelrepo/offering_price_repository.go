package modelrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"gorm.io/datatypes"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// OfferingPriceRepository stores the append-only cost and sell-price versions
// with plain GORM on the transaction-aware handle.
//
// An append closes the open version with the same key and inserts the new
// one in one transaction: the caller's, or its own (READ COMMITTED, bounded
// by a 5 s lock_timeout). Every append and close of a key takes, in order:
//
//  1. the parent rows the key's versions reference, FOR KEY SHARE: the
//     model (sell prices), then the offering (costs, and a sell override).
//     The insert's foreign key check takes this same lock anyway; taking it
//     first means a writer that must wait for a parent row lock held by
//     inbox sync or the catalog admin (LockByModelKey, LockForUpdate) waits
//     before it holds the key's lock, so it cannot deadlock with that
//     holder writing the same key. It blocks only a FOR UPDATE, a delete or
//     a key change of the parent until the writer's transaction ends.
//  2. the key's transaction-scoped advisory lock (versionKey.lock), which
//     blocks only other appends and closes of the same key until the
//     writer's transaction ends.
//
// Under the locks it reads every version of the key and refuses a start
// before any earlier version starts or ends, then closes by id the one open
// version it read.
//
// That relies on READ COMMITTED, where each statement after the lock sees
// what the previous lock holder committed. An older snapshot (REPEATABLE
// READ, SERIALIZABLE) can miss a version another writer appended and
// closed, and commit an overlapping version that neither the one-open
// unique index nor the per-row interval CHECK catches. So a caller's
// transaction at another level is refused (ErrPriceVersionIsolation) before
// anything is written. A unique violation or serialization failure that
// still occurs comes back as ErrPriceVersionConflict, and nothing is
// written. The interval CHECK of the schema refuses any version that
// would end before it starts.
type OfferingPriceRepository struct {
	db *transaction.Database
}

var _ domainmodel.OfferingPriceRepository = (*OfferingPriceRepository)(nil)

func NewOfferingPriceRepository(db *transaction.Database) *OfferingPriceRepository {
	return &OfferingPriceRepository{db: db}
}

func (r *OfferingPriceRepository) conn(ctx context.Context) *gorm.DB {
	return r.db.GetTx(ctx).WithContext(ctx)
}

func (r *OfferingPriceRepository) AppendCost(ctx context.Context, v domainmodel.CostVersion) (domainmodel.CostVersion, error) {
	if v.ProviderModelID == 0 || !v.Source.Valid() {
		return domainmodel.CostVersion{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "a cost version needs an offering and a valid source", nil, "03220a3c-2e45-4aa5-a0a1-c78a83212f1f")
	}
	if v.EffectiveFrom.IsZero() {
		v.EffectiveFrom = time.Now().UTC()
	}
	v.ID, v.SupersededAt = 0, nil
	row, err := dbschema.NewSchemaOfferingCost(v)
	if err != nil {
		return domainmodel.CostVersion{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to encode cost version", err, "2a70f765-9d4c-4798-b21a-537a8f16b4d6")
	}
	defer domainmodel.NoteCatalogWrite()
	key := costKey(v.ProviderModelID, v.Source)
	err = r.inTx(ctx, func(ctx context.Context) error {
		st, err := r.lockAndRead(ctx, key)
		if err != nil {
			return err
		}
		if st.Bound != nil && v.EffectiveFrom.Before(*st.Bound) {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation,
				"a new price version cannot start before an earlier version of the same key starts or ends", nil, "03a171fd-9509-4041-b867-4a389b73bb34")
		}
		if st.OpenID != nil {
			if err := r.closeVersion(ctx, key, *st.OpenID, v.EffectiveFrom); err != nil {
				return err
			}
		}
		if err := r.conn(ctx).Create(row).Error; err != nil {
			return versionWriteError(ctx, "failed to insert cost version", err, "944cbcf8-2183-4e18-ab89-e9e50450ff37")
		}
		return nil
	})
	if err != nil {
		return domainmodel.CostVersion{}, err
	}
	return row.EtoD()
}

func (r *OfferingPriceRepository) CloseCost(ctx context.Context, providerModelID uint, source domainmodel.CostSource, by *uint, reason string) error {
	defer domainmodel.NoteCatalogWrite()
	if err := r.closeOpen(ctx, costKey(providerModelID, source), "no open cost version", "6f0e2612-2350-4a42-9052-7496a9431543"); err != nil {
		return err
	}
	logClose(by, reason).Uint("provider_model_id", providerModelID).Str("source", string(source)).Msg("offering cost version closed")
	return nil
}

func (r *OfferingPriceRepository) OpenCosts(ctx context.Context, providerModelIDs []uint) (map[uint][]domainmodel.CostVersion, error) {
	out := map[uint][]domainmodel.CostVersion{}
	if len(providerModelIDs) == 0 {
		return out, nil
	}
	var rows []dbschema.OfferingCost
	if err := r.conn(ctx).Where("provider_model_id IN ? AND superseded_at IS NULL", providerModelIDs).
		Order("provider_model_id, source").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read open cost versions", err, "e14044f6-dbd9-4e66-8afa-51c233ca3d46")
	}
	for i := range rows {
		v, err := rows[i].EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode cost version", err, "5c8413c8-7b07-4284-ad4f-d2803f727766")
		}
		out[v.ProviderModelID] = append(out[v.ProviderModelID], v)
	}
	return out, nil
}

func (r *OfferingPriceRepository) CostHistory(ctx context.Context, providerModelID uint) ([]domainmodel.CostVersion, error) {
	var rows []dbschema.OfferingCost
	if err := r.conn(ctx).Where("provider_model_id = ?", providerModelID).
		Order("effective_from DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read cost history", err, "5f9a1624-f24d-425d-b00a-af422b631b24")
	}
	out := make([]domainmodel.CostVersion, 0, len(rows))
	for i := range rows {
		v, err := rows[i].EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode cost version", err, "99092033-ba80-427c-9159-a88b31fe57b6")
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *OfferingPriceRepository) AppendSell(ctx context.Context, v domainmodel.SellPriceVersion) (domainmodel.SellPriceVersion, error) {
	if v.ModelCatalogID == 0 {
		return domainmodel.SellPriceVersion{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "a sell price needs a model", nil, "86147ef8-c3ef-4412-b049-36b97c585bb0")
	}
	if v.EffectiveFrom.IsZero() {
		v.EffectiveFrom = time.Now().UTC()
	}
	v.ID, v.SupersededAt = 0, nil
	row, err := dbschema.NewSchemaModelSellPrice(v)
	if err != nil {
		return domainmodel.SellPriceVersion{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to encode sell price", err, "1f329158-58b8-4e92-abc3-2f51feb6d5f3")
	}
	defer domainmodel.NoteCatalogWrite()
	key := sellKey(v.ModelCatalogID, v.ProviderModelID)
	err = r.inTx(ctx, func(ctx context.Context) error {
		st, err := r.lockAndRead(ctx, key)
		if err != nil {
			return err
		}
		if st.Bound != nil && v.EffectiveFrom.Before(*st.Bound) {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation,
				"a new price version cannot start before an earlier version of the same key starts or ends", nil, "6a089d64-6b1c-4026-9f96-c38b7259938c")
		}
		if st.OpenID != nil {
			if err := r.closeVersion(ctx, key, *st.OpenID, v.EffectiveFrom); err != nil {
				return err
			}
		}
		if err := r.conn(ctx).Create(row).Error; err != nil {
			return versionWriteError(ctx, "failed to insert sell price", err, "b5233f11-55d8-4384-b14c-95fde5165a0a")
		}
		return nil
	})
	if err != nil {
		return domainmodel.SellPriceVersion{}, err
	}
	return row.EtoD()
}

func (r *OfferingPriceRepository) CloseSell(ctx context.Context, modelCatalogID uint, providerModelID *uint, by *uint, reason string) error {
	defer domainmodel.NoteCatalogWrite()
	if err := r.closeOpen(ctx, sellKey(modelCatalogID, providerModelID), "no open sell price", "83c39a38-5c52-49c0-97af-bd3bc38b04e3"); err != nil {
		return err
	}
	ev := logClose(by, reason).Uint("model_catalog_id", modelCatalogID)
	if providerModelID != nil {
		ev = ev.Uint("provider_model_id", *providerModelID)
	}
	ev.Msg("model sell price version closed")
	return nil
}

func (r *OfferingPriceRepository) OpenSells(ctx context.Context, modelCatalogIDs []uint) (map[uint][]domainmodel.SellPriceVersion, error) {
	out := map[uint][]domainmodel.SellPriceVersion{}
	if len(modelCatalogIDs) == 0 {
		return out, nil
	}
	var rows []dbschema.ModelSellPrice
	if err := r.conn(ctx).Where("model_catalog_id IN ? AND organization_id IS NULL AND superseded_at IS NULL", modelCatalogIDs).
		Order("model_catalog_id, provider_model_id NULLS FIRST").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read open sell prices", err, "0a1a94ab-b8fb-4faf-b457-421edaf5acac")
	}
	for i := range rows {
		v, err := rows[i].EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode sell price", err, "a18af21b-fd58-4739-9e3c-e340d94b6a13")
		}
		out[v.ModelCatalogID] = append(out[v.ModelCatalogID], v)
	}
	return out, nil
}

// openPricesSQL reads the open sell versions of a set of models, the open
// cost versions of a set of offerings and those offerings' identity (the
// fields routing selects by and the forwarder sends, with their provider's
// state) in ONE statement: every statement reads one snapshot at any
// isolation level, so a sell and a cost published together are never
// paired with the other's old version, nor a price with the
// upstream id it did not belong to, with no
// transaction of its own and one round trip.
const openPricesSQL = `
SELECT 'sell' AS kind, id, model_catalog_id, provider_model_id, price, '' AS source,
       effective_from, superseded_at, created_by, reason,
       NULL::text AS model_public_id, NULL::text AS upstream, NULL::boolean AS active,
       NULL::timestamptz AS paused_at, NULL::boolean AS provider_active, NULL::integer AS route_position
  FROM model_sell_prices
 WHERE model_catalog_id = ANY(?::bigint[]) AND organization_id IS NULL AND superseded_at IS NULL
UNION ALL
SELECT 'cost' AS kind, id, NULL, provider_model_id, price, source,
       effective_from, superseded_at, created_by, reason,
       NULL, NULL, NULL, NULL, NULL, NULL
  FROM offering_costs
 WHERE provider_model_id = ANY(?::bigint[]) AND superseded_at IS NULL
UNION ALL
SELECT 'offering' AS kind, pm.id, pm.model_catalog_id, pm.id, NULL, '',
       NULL, NULL, NULL, '',
       pm.model_public_id, pm.provider_original_model_id, pm.active,
       pm.paused_at, COALESCE(p.active AND p.deleted_at IS NULL, false), pm.route_position
  FROM provider_models pm
  LEFT JOIN providers p ON p.id = pm.provider_id
 WHERE pm.id = ANY(?::bigint[]) AND pm.deleted_at IS NULL
ORDER BY kind, model_catalog_id, provider_model_id NULLS FIRST, source`

// openPriceRow is one row of openPricesSQL.
type openPriceRow struct {
	Kind            string
	ID              uint
	ModelCatalogID  *uint
	ProviderModelID *uint
	Price           datatypes.JSON
	Source          string
	EffectiveFrom   *time.Time
	SupersededAt    *time.Time
	CreatedBy       *uint
	Reason          string
	// The identity columns, set on an 'offering' row only.
	ModelPublicID  *string
	Upstream       *string
	Active         *bool
	PausedAt       *time.Time
	ProviderActive *bool
	RoutePosition  *int
}

// OpenPrices reads the open sell versions of modelCatalogIDs, the open
// cost versions of providerModelIDs and those offerings' identity
// (domainmodel.OfferingIdentity; an offering that is gone has none) in ONE
// statement (openPricesSQL), so they come from one snapshot whatever the
// isolation level: a publication committed while it runs cannot pair a new
// sell with an old cost or the reverse, nor a new price with
// an old upstream id. Inference reads every
// request's prices and identity through it, with no cache, so every core
// replica charges the versions open when the request is priced and forwards to the upstream id read with them. It takes no
// lock and writes nothing; inside a caller's transaction it reads in that
// transaction.
func (r *OfferingPriceRepository) OpenPrices(ctx context.Context, modelCatalogIDs, providerModelIDs []uint) (map[uint][]domainmodel.SellPriceVersion, map[uint][]domainmodel.CostVersion, map[uint]domainmodel.OfferingIdentity, error) {
	sells := map[uint][]domainmodel.SellPriceVersion{}
	costs := map[uint][]domainmodel.CostVersion{}
	identities := map[uint]domainmodel.OfferingIdentity{}
	if len(modelCatalogIDs) == 0 && len(providerModelIDs) == 0 {
		return sells, costs, identities, nil
	}
	// Each list is ONE array parameter: an IN list
	// binds one parameter per id and a large catalog passes Postgres'
	// 65,535 bind parameter limit. An empty array matches nothing.
	models, offerings := pq.Array(int64IDs(modelCatalogIDs)), pq.Array(int64IDs(providerModelIDs))
	var rows []openPriceRow
	if err := r.conn(ctx).Raw(openPricesSQL, models, offerings, offerings).Scan(&rows).Error; err != nil {
		return nil, nil, nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read open price versions", err, "7d3f0a51-9c2e-4b8a-a6d1-3e5f9b20c4e7")
	}
	for i := range rows {
		row := rows[i]
		switch row.Kind {
		case "offering":
			identities[row.ID] = domainmodel.OfferingIdentity{
				Found: true, ModelCatalogID: row.ModelCatalogID, ModelPublicID: deref(row.ModelPublicID),
				Upstream: deref(row.Upstream), Active: row.Active != nil && *row.Active, PausedAt: row.PausedAt,
				ProviderActive: row.ProviderActive != nil && *row.ProviderActive, RoutePosition: row.RoutePosition,
			}
			continue
		case "sell":
			if row.ModelCatalogID == nil || row.EffectiveFrom == nil {
				continue
			}
			v, err := (&dbschema.ModelSellPrice{ID: row.ID, ModelCatalogID: *row.ModelCatalogID, ProviderModelID: row.ProviderModelID,
				Price: row.Price, EffectiveFrom: *row.EffectiveFrom, SupersededAt: row.SupersededAt, CreatedBy: row.CreatedBy, Reason: row.Reason}).EtoD()
			if err != nil {
				return nil, nil, nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode sell price", err, "b6e2d8f4-1a7c-4e93-8f05-c2a9d7e1b364")
			}
			sells[v.ModelCatalogID] = append(sells[v.ModelCatalogID], v)
			continue
		}
		if row.ProviderModelID == nil || row.EffectiveFrom == nil {
			continue
		}
		v, err := (&dbschema.OfferingCost{ID: row.ID, ProviderModelID: *row.ProviderModelID, Price: row.Price, Source: row.Source,
			EffectiveFrom: *row.EffectiveFrom, SupersededAt: row.SupersededAt, CreatedBy: row.CreatedBy, Reason: row.Reason}).EtoD()
		if err != nil {
			return nil, nil, nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode cost version", err, "e8c1a4b7-5d29-4f6e-b3a0-9d7c2e5f1a86")
		}
		costs[v.ProviderModelID] = append(costs[v.ProviderModelID], v)
	}
	return sells, costs, identities, nil
}

func int64IDs(ids []uint) []int64 {
	out := make([]int64, len(ids))
	for i, id := range ids {
		out[i] = int64(id) //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (r *OfferingPriceRepository) SellHistory(ctx context.Context, modelCatalogID uint) ([]domainmodel.SellPriceVersion, error) {
	var rows []dbschema.ModelSellPrice
	if err := r.conn(ctx).Where("model_catalog_id = ? AND organization_id IS NULL", modelCatalogID).
		Order("effective_from DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read sell price history", err, "ed648df4-e6f4-463e-bdb5-0290a275046a")
	}
	out := make([]domainmodel.SellPriceVersion, 0, len(rows))
	for i := range rows {
		v, err := rows[i].EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to decode sell price", err, "0ee8c161-3b0b-41de-b6da-d4311a4f3567")
		}
		out = append(out, v)
	}
	return out, nil
}

// versionKey is one key of a version table: every version of one offering
// and source, or of one model and offering-or-default. At most one of a
// key's versions is open.
type versionKey struct {
	table any
	// lock names the key's advisory lock.
	lock string
	// parents are the rows the key's versions reference, in lock order
	// (model before offering); lockAndRead locks them FOR KEY SHARE before
	// the advisory lock.
	parents []parentRow
	scope   func(*gorm.DB) *gorm.DB
}

// parentRow is one row a version's foreign key references.
type parentRow struct {
	table string
	id    uint
}

func costKey(providerModelID uint, source domainmodel.CostSource) versionKey {
	return versionKey{
		table:   &dbschema.OfferingCost{},
		lock:    fmt.Sprintf("offering_costs:%d:%s", providerModelID, source),
		parents: []parentRow{{"provider_models", providerModelID}},
		scope: func(q *gorm.DB) *gorm.DB {
			return q.Where("provider_model_id = ? AND source = ?", providerModelID, string(source))
		},
	}
}

// sellKey is the platform-wide key for a model and an offering, or the model
// default when providerModelID is nil (0 in the lock name, as in the unique
// index).
func sellKey(modelCatalogID uint, providerModelID *uint) versionKey {
	var pm uint
	parents := []parentRow{{"model_catalogs", modelCatalogID}}
	if providerModelID != nil {
		pm = *providerModelID
		parents = append(parents, parentRow{"provider_models", pm})
	}
	return versionKey{
		table:   &dbschema.ModelSellPrice{},
		lock:    fmt.Sprintf("model_sell_prices:%d:%d", modelCatalogID, pm),
		parents: parents,
		scope: func(q *gorm.DB) *gorm.DB {
			q = q.Where("model_catalog_id = ? AND organization_id IS NULL", modelCatalogID)
			if providerModelID == nil {
				return q.Where("provider_model_id IS NULL")
			}
			return q.Where("provider_model_id = ?", *providerModelID)
		},
	}
}

// versionState is what an append or close needs of a key's versions: the
// open one, if any, and the latest instant any version starts or ends.
type versionState struct {
	OpenID *uint      `gorm:"column:open_id"`
	Bound  *time.Time `gorm:"column:bound"`
}

// inTx runs fn in the caller's transaction when it is READ COMMITTED
// (another level is refused with ErrPriceVersionIsolation before fn runs),
// or in its own READ COMMITTED transaction with a 5 s lock_timeout, so a
// writer blocked on a lock fails instead of hanging. A caller's transaction
// keeps the caller's timeouts.
func (r *OfferingPriceRepository) inTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB); ok && tx != nil {
		var level string
		if err := tx.WithContext(ctx).Raw("SHOW transaction_isolation").Scan(&level).Error; err != nil {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read the transaction isolation", err, "c3f1e8a4-6b2d-4f7e-9a05-d81c2b6e4f93")
		}
		if level != "read committed" {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal,
				"price versions are written only in a READ COMMITTED transaction (the caller's is "+level+")", domainmodel.ErrPriceVersionIsolation, "5e9a2c71-0d4b-4c8f-b3e6-7a1f9d2c5b80")
		}
		return fn(ctx)
	}
	return r.db.GetTx(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to bound the price version transaction", err, "546012bc-5220-4fcc-b4b9-a5bc534e761d")
		}
		return fn(transaction.WithTx(ctx, tx))
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

// lockAndRead takes the key's locks in the repository's order and reads the
// key's state. First the parent rows FOR KEY SHARE (the lock the insert's
// foreign key check takes; a parent row already deleted is simply absent,
// and the insert then fails on the key), then the advisory lock
// (pg_advisory_xact_lock on a hash of the key's name), which blocks only
// other appends and closes of a key with the same hash. Both are held until
// this transaction ends. Rows of the version table are not locked by the
// read.
func (r *OfferingPriceRepository) lockAndRead(ctx context.Context, key versionKey) (versionState, error) {
	for _, p := range key.parents {
		var ids []uint
		if err := r.conn(ctx).Raw("SELECT id FROM "+p.table+" WHERE id = ? FOR KEY SHARE", p.id).Scan(&ids).Error; err != nil {
			return versionState{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to lock the price version's parent row", err, "9b4d7e12-3c6a-4f58-a0e9-2d5c8b1f7a64")
		}
	}
	if err := r.conn(ctx).Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", key.lock).Error; err != nil {
		return versionState{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to lock the price version key", err, "854f4e49-8a24-4012-809a-77ea973b4443")
	}
	var st versionState
	if err := r.conn(ctx).Model(key.table).Scopes(key.scope).
		Select("max(id) FILTER (WHERE superseded_at IS NULL) AS open_id, max(COALESCE(superseded_at, effective_from)) AS bound").
		Scan(&st).Error; err != nil {
		return versionState{}, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to read the price versions", err, "015b02ec-d863-4cf8-acb7-6b2ac25e997a")
	}
	return st, nil
}

// closeVersion closes the open version id that lockAndRead returned, and
// only it, at the instant at. A version another writer closed meanwhile is a
// conflict, never a reason to close a different one.
func (r *OfferingPriceRepository) closeVersion(ctx context.Context, key versionKey, id uint, at time.Time) error {
	res := r.conn(ctx).Model(key.table).Where("id = ? AND superseded_at IS NULL", id).UpdateColumn("superseded_at", at)
	if res.Error != nil {
		return versionWriteError(ctx, "failed to close the open price version", res.Error, "05a32215-c7d6-4779-bd9e-7cc835296a71")
	}
	if res.RowsAffected != 1 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict,
			"the open price version was closed concurrently; retry", domainmodel.ErrPriceVersionConflict, "2349ba10-6013-43b0-9813-25970005928f")
	}
	return nil
}

// closeOpen closes the key's open version now, by the same rules as an
// append: never before any version of the key starts or ends.
func (r *OfferingPriceRepository) closeOpen(ctx context.Context, key versionKey, notFound, notFoundUUID string) error {
	return r.inTx(ctx, func(ctx context.Context) error {
		st, err := r.lockAndRead(ctx, key)
		if err != nil {
			return err
		}
		if st.OpenID == nil {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, notFound, domainmodel.ErrNoOpenVersion, notFoundUUID)
		}
		now := time.Now().UTC()
		if st.Bound != nil && now.Before(*st.Bound) {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation,
				"a price version cannot be closed before it starts", nil, "5605e151-0e9b-4c7e-8578-75ca7b4475fb")
		}
		return r.closeVersion(ctx, key, *st.OpenID, now)
	})
}

// versionWriteError types a write failure: a unique violation (another open
// version of the key) or a serialization failure (a version this snapshot
// read was changed) is ErrPriceVersionConflict; anything else is a database
// error.
func versionWriteError(ctx context.Context, msg string, err error, errUUID string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "23505" || pgErr.Code == "40001") {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict,
			"the price version changed concurrently; retry", fmt.Errorf("%w: %w", domainmodel.ErrPriceVersionConflict, err), errUUID)
	}
	return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, msg, err, errUUID)
}

// logClose starts the structured line a close writes: a version keeps its
// creator and reason, so who closed it and why are recorded here.
func logClose(by *uint, reason string) *zerolog.Event {
	ev := log.Info().Str("reason", reason)
	if by != nil {
		ev = ev.Uint("closed_by", *by)
	}
	return ev
}
