package modelrepo

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gen"
	"gorm.io/gen/field"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/gormgen"
	"tokamak/core/internal/infra/database/transaction"
)

// Provider models are platform-wide, not org-scoped — same as their parent
// Provider (see provider_repository.go). This repository intentionally
// never filters by organization_id.
type ProviderModelGormRepository struct {
	db *transaction.Database
}

var _ domainmodel.ProviderModelRepository = (*ProviderModelGormRepository)(nil)

func NewProviderModelGormRepository(db *transaction.Database) domainmodel.ProviderModelRepository {
	return &ProviderModelGormRepository{db: db}
}

func (repo *ProviderModelGormRepository) applyFilter(query *gormgen.Query, sql gormgen.IProviderModelDo, filter domainmodel.ProviderModelFilter) gormgen.IProviderModelDo {
	if filter.IDs != nil && len(*filter.IDs) > 0 {
		sql = sql.Where(query.ProviderModel.ID.In((*filter.IDs)...))
	}
	if filter.PublicID != nil {
		sql = sql.Where(query.ProviderModel.PublicID.Eq(*filter.PublicID))
	}
	if filter.ProviderID != nil {
		sql = sql.Where(query.ProviderModel.ProviderID.Eq(*filter.ProviderID))
	}
	if filter.ProviderIDs != nil && len(*filter.ProviderIDs) > 0 {
		sql = sql.Where(query.ProviderModel.ProviderID.In((*filter.ProviderIDs)...))
	}
	if filter.ModelCatalogID != nil {
		sql = sql.Where(query.ProviderModel.ModelCatalogID.Eq(*filter.ModelCatalogID))
	}
	if filter.ModelPublicID != nil {
		sql = sql.Where(query.ProviderModel.ModelPublicID.Eq(*filter.ModelPublicID))
	}
	if filter.ModelPublicIDs != nil && len(*filter.ModelPublicIDs) > 0 {
		sql = sql.Where(query.ProviderModel.ModelPublicID.In((*filter.ModelPublicIDs)...))
	}
	if filter.ProviderOriginalModelID != nil {
		sql = sql.Where(query.ProviderModel.ProviderOriginalModelID.Eq(*filter.ProviderOriginalModelID))
	}
	if filter.Active != nil {
		sql = sql.Where(query.ProviderModel.Active.Is(*filter.Active))
	}
	if filter.SupportsImages != nil {
		sql = sql.LeftJoin(query.ModelCatalog, query.ModelCatalog.ID.EqCol(query.ProviderModel.ModelCatalogID))
		sql = sql.Where(query.ModelCatalog.SupportsImages.Is(*filter.SupportsImages))
	}
	if filter.SearchText != nil && strings.TrimSpace(*filter.SearchText) != "" {
		pat := "%" + strings.TrimSpace(*filter.SearchText) + "%"
		cond1 := query.ProviderModel.ModelPublicID.Like(pat)
		cond2 := query.ProviderModel.ModelDisplayName.Like(pat)
		cond3 := query.ProviderModel.ProviderOriginalModelID.Like(pat)
		cond4 := query.ProviderModel.Kind.Like(pat)
		// One parenthesised group. Chaining .Or() onto the query made it
		// `... AND active AND a OR b OR c OR d`, so a row matching b, c or d
		// escaped every other filter (active, provider, catalog).
		sql = sql.Where(field.Or(cond1, cond2, cond3, cond4))
	}
	return sql
}

func (repo *ProviderModelGormRepository) Create(ctx context.Context, model *domainmodel.ProviderModel) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	schemaModel, err := dbschema.NewSchemaProviderModel(model)
	if err != nil {
		return err
	}
	query := repo.db.GetQuery(ctx)
	if err := query.ProviderModel.WithContext(ctx).Create(schemaModel); err != nil {
		return err
	}
	model.ID = schemaModel.ID
	model.CreatedAt = schemaModel.CreatedAt
	model.UpdatedAt = schemaModel.UpdatedAt
	return nil
}

func (repo *ProviderModelGormRepository) Update(ctx context.Context, model *domainmodel.ProviderModel) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	schemaModel, err := dbschema.NewSchemaProviderModel(model)
	if err != nil {
		return err
	}
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx).Where(query.ProviderModel.ID.Eq(model.ID))
	_, err = sql.Updates(schemaModel)
	return err
}

// UpdateEditableColumns writes only the named columns, so the fields a stale
// read carries for price, price source, activation and the offering columns
// are never written.
func (repo *ProviderModelGormRepository) UpdateEditableColumns(ctx context.Context, model *domainmodel.ProviderModel, columns []string) error {
	if model == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "provider model cannot be nil", nil, "b72999ed-8063-474c-beb9-eafc95bb92ee")
	}
	schema, err := dbschema.NewSchemaProviderModel(model)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to convert provider model to schema", err, "f9c3a4e5-12b7-4fd9-8328-ae7886a395a3")
	}
	defer domainmodel.NoteCatalogWrite()
	return updateSelectedColumns(ctx, repo.db.GetTx(ctx), &dbschema.ProviderModel{}, model.ID, schema, &schema.UpdatedAt,
		columns, domainmodel.ProviderModelEditableColumns, "provider model", editableColumnUUIDs{
			notEditable: "bdf52ea3-7f36-4788-a843-d47388958605",
			dbError:     "c40094db-587b-4e03-8fb4-a2838785d603",
			notFound:    "2f54dce6-b599-4027-9f2e-111870869447",
		})
}

// editableColumnUUIDs are the error ids of one updateSelectedColumns caller.
type editableColumnUUIDs struct{ notEditable, dbError, notFound string }

// updateSelectedColumns writes the named columns of one live row from values,
// a schema struct, plus updated_at. Selecting the columns makes GORM write
// them even when zero, and leaves every other column alone. A name outside
// allowed is refused before anything is written.
func updateSelectedColumns(ctx context.Context, tx *gorm.DB, model any, id uint, values any, updatedAt *time.Time,
	columns, allowed []string, what string, ids editableColumnUUIDs) error {
	if len(columns) == 0 {
		return nil
	}
	selected := make([]string, 0, len(columns)+1)
	for _, col := range columns {
		if !slices.Contains(allowed, col) {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, what+" column is not editable here: "+col, nil, ids.notEditable)
		}
		if !slices.Contains(selected, col) {
			selected = append(selected, col)
		}
	}
	*updatedAt = time.Now().UTC()
	selected = append(selected, "updated_at")
	res := tx.WithContext(ctx).Model(model).Where("id = ?", id).Select(selected).Updates(values)
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update "+what, res.Error, ids.dbError)
	}
	if res.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, what+" not found", nil, ids.notFound)
	}
	return nil
}

// UpdateDiscovered never writes Active or upstream identity. A concurrent admin
// disable/alias edit must not be overwritten by a stale discovery snapshot.
// It writes the price only while the row's pricing_source is 'synced', so a
// manual price survives sync.
func (repo *ProviderModelGormRepository) UpdateDiscovered(ctx context.Context, model *domainmodel.ProviderModel) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	schema, err := dbschema.NewSchemaProviderModel(model)
	if err != nil {
		return err
	}
	return repo.db.WithinTransaction(ctx, func(ctx context.Context) error {
		q := repo.db.GetQuery(ctx).ProviderModel
		where := []gen.Condition{q.ID.Eq(model.ID), q.ProviderOriginalModelID.Eq(model.ProviderOriginalModelID)}
		if _, err := q.WithContext(ctx).Where(where...).
			Select(q.TokenLimits, q.ModelCatalogID, q.ModelDisplayName, q.UpdatedAt).Updates(schema); err != nil {
			return err
		}
		return repo.writeSyncedPrice(ctx, model, schema)
	})
}

// UpdateListed is legacy sync's write of a listed row (a provider without
// native discovery). It writes the row as before, except the price and
// pricing_source: the price goes through the same conditional write as
// UpdateDiscovered, and the source is never written from sync's read.
// priced says whether the listing carried a price: without one the row's
// price is the stale one sync read, so the price is not written at all.
func (repo *ProviderModelGormRepository) UpdateListed(ctx context.Context, model *domainmodel.ProviderModel, priced bool) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	schema, err := dbschema.NewSchemaProviderModel(model)
	if err != nil {
		return err
	}
	return repo.db.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ProviderModel{}).Where("id = ?", model.ID).
			Omit("pricing", "pricing_source").Updates(schema).Error; err != nil {
			return err
		}
		if !priced {
			return nil
		}
		return repo.writeSyncedPrice(ctx, model, schema)
	})
}

// writeSyncedPrice is sync's one price write. The price moves only while the
// row is still 'synced' at write time, so an admin edit that landed after
// sync read the row keeps its price.
func (repo *ProviderModelGormRepository) writeSyncedPrice(ctx context.Context, model *domainmodel.ProviderModel, schema *dbschema.ProviderModel) error {
	return repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ProviderModel{}).
		Where("id = ? AND provider_original_model_id = ? AND pricing_source = ?",
			model.ID, model.ProviderOriginalModelID, string(domainmodel.PricingSourceSynced)).
		Updates(map[string]any{"pricing": schema.Pricing, "updated_at": schema.UpdatedAt}).Error
}

func (repo *ProviderModelGormRepository) DeleteByID(ctx context.Context, id uint) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx).Where(query.ProviderModel.ID.Eq(id))
	_, err := sql.Delete(&dbschema.ProviderModel{})
	return err
}

func (repo *ProviderModelGormRepository) FindByID(ctx context.Context, id uint) (*domainmodel.ProviderModel, error) {
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx).Where(query.ProviderModel.ID.Eq(id))
	schemaModel, err := sql.First()
	if err != nil {
		return nil, err
	}
	return schemaModel.EtoD()
}

func (repo *ProviderModelGormRepository) FindByPublicID(ctx context.Context, publicID string) (*domainmodel.ProviderModel, error) {
	filter := domainmodel.ProviderModelFilter{
		PublicID: &publicID,
	}
	results, err := repo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	return results[0], nil
}

func (repo *ProviderModelGormRepository) FindByFilter(ctx context.Context, filter domainmodel.ProviderModelFilter, p *query.Pagination) ([]*domainmodel.ProviderModel, error) {
	// orgscope:exempt platform-wide by design.
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	if p != nil {
		if p.Limit != nil && *p.Limit > 0 {
			sql = sql.Limit(*p.Limit)
		}
		if p.Offset != nil && *p.Offset >= 0 {
			sql = sql.Offset(*p.Offset)
		}
		if p.After != nil {
			if p.Order == "desc" {
				sql = sql.Where(query.ProviderModel.ID.Lt(*p.After))
			} else {
				sql = sql.Where(query.ProviderModel.ID.Gt(*p.After))
			}
		}
		if p.Order == "desc" {
			sql = sql.Order(query.ProviderModel.ID.Desc())
		} else {
			sql = sql.Order(query.ProviderModel.ID.Asc())
		}
	}
	rows, err := sql.Find()
	if err != nil {
		return nil, err
	}
	result := make([]*domainmodel.ProviderModel, 0, len(rows))
	for _, item := range rows {
		domainItem, err := item.EtoD()
		if err != nil {
			return nil, err
		}
		result = append(result, domainItem)
	}
	return result, nil
}

// ListModelPublicIDs returns every distinct model_public_id, whatever the
// state of the row or its provider (soft-deleted rows excluded).
func (repo *ProviderModelGormRepository) ListModelPublicIDs(ctx context.Context) ([]string, error) {
	// orgscope:exempt platform-wide by design.
	query := repo.db.GetQuery(ctx)
	var ids []string
	if err := distinctModelPublicIDs(query, query.ProviderModel.WithContext(ctx)).Pluck(query.ProviderModel.ModelPublicID, &ids); err != nil {
		return nil, err
	}
	return ids, nil
}

func distinctModelPublicIDs(query *gormgen.Query, sql gormgen.IProviderModelDo) gormgen.IProviderModelDo {
	return sql.Distinct(query.ProviderModel.ModelPublicID)
}

func (repo *ProviderModelGormRepository) Count(ctx context.Context, filter domainmodel.ProviderModelFilter) (int64, error) {
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	return sql.Count()
}

func (repo *ProviderModelGormRepository) BatchUpdateActive(ctx context.Context, filter domainmodel.ProviderModelFilter, active bool) (int64, error) {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	result, err := sql.Update(query.ProviderModel.Active, active)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected, nil
}

func (repo *ProviderModelGormRepository) BatchUpdateModelDisplayName(ctx context.Context, filter domainmodel.ProviderModelFilter, modelDisplayName string) (int64, error) {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	query := repo.db.GetQuery(ctx)
	sql := query.ProviderModel.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	result, err := sql.Update(query.ProviderModel.ModelDisplayName, modelDisplayName)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected, nil
}

// The writers below set only the columns they name, with UpdateColumns on a
// map, so NULL and 0 are written; a struct Updates would skip them. Each one
// changes what a model id resolves to, so each notes a catalog write.

// SetRoutePositions sets route_position per offering, in id order so two
// concurrent reorders lock rows in the same order. nil writes NULL.
func (repo *ProviderModelGormRepository) SetRoutePositions(ctx context.Context, positions map[uint]*int) error {
	defer domainmodel.NoteCatalogWrite()
	return repo.db.WithinTransaction(ctx, func(ctx context.Context) error {
		for _, id := range sortedKeys(positions) {
			if err := repo.updateColumns(ctx, id, map[string]any{"route_position": positions[id]},
				"6d5f3702-bc4a-4c39-ba91-555ef1eae57f", "c631c1bb-985e-486c-a3cd-9f4e42c191be"); err != nil {
				return err
			}
		}
		return nil
	})
}

// Pause sets paused_at and paused_reason together.
func (repo *ProviderModelGormRepository) Pause(ctx context.Context, id uint, reason string, at time.Time) error {
	if !domainmodel.ValidPausedReason(reason) {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "invalid pause reason", nil, "92f8a49d-23fb-4b21-93b0-ca4057edefcd")
	}
	defer domainmodel.NoteCatalogWrite()
	return repo.updateColumns(ctx, id, map[string]any{"paused_at": at, "paused_reason": reason},
		"f1215b8d-67ff-4f25-9bc5-bc1f7663ed72", "e8f5acc5-2e22-4d79-8ae2-b00e0541ee0d")
}

// Resume writes NULL to paused_at and paused_reason.
func (repo *ProviderModelGormRepository) Resume(ctx context.Context, id uint) error {
	defer domainmodel.NoteCatalogWrite()
	return repo.updateColumns(ctx, id, map[string]any{"paused_at": nil, "paused_reason": nil},
		"b9de2eff-dbe8-4f98-af6e-f3e8ed442335", "50411136-384e-41c4-9448-d160bd45a584")
}

// SetActive writes active and nothing else.
func (repo *ProviderModelGormRepository) SetActive(ctx context.Context, id uint, active bool) error {
	defer domainmodel.NoteCatalogWrite()
	return repo.updateColumns(ctx, id, map[string]any{"active": active, "updated_at": time.Now().UTC()},
		"3f6c2a91-8e4d-4b7a-9c15-d2e8a7b40f63", "b81e5d07-4c2a-49f3-a6d8-1f93c0e7b25a")
}

// SetUpstreamModelID sets provider_original_model_id alone.
func (repo *ProviderModelGormRepository) SetUpstreamModelID(ctx context.Context, id uint, upstream string) error {
	defer domainmodel.NoteCatalogWrite()
	return repo.updateColumns(ctx, id, map[string]any{"provider_original_model_id": upstream, "updated_at": time.Now().UTC()},
		"6b0d8e57-2f43-4c9a-a1e6-93d7c5f20b18", "e4a19c70-8b35-4f62-9d0e-5c7f1a2b8d93")
}

// SetModelKey sets model_public_id alone on the offerings ids, in one
// UPDATE ... WHERE id IN (ids). A soft-deleted or missing id is a not-found
// error, so a caller never re-keys fewer rows than it read.
func (repo *ProviderModelGormRepository) SetModelKey(ctx context.Context, ids []uint, modelPublicID string) error {
	if len(ids) == 0 {
		return nil
	}
	defer domainmodel.NoteCatalogWrite()
	res := repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ProviderModel{}).Where("id IN ?", ids).
		UpdateColumns(map[string]any{"model_public_id": modelPublicID, "updated_at": time.Now().UTC()})
	// Another offering of one of their providers already carries the key, a
	// soft-deleted one included: the admin's to resolve, so a conflict.
	var pgErr *pgconn.PgError
	if errors.As(res.Error, &pgErr) && pgErr.Code == uniqueViolationCode && pgErr.ConstraintName == "ux_provider_model_public_id" {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict,
			"another offering of the same provider, deleted ones included, already carries the model id "+modelPublicID, res.Error, "e4b19a7c-3d52-4f86-a0c1-7b2e9d6f5a38")
	}
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to re-key provider models", res.Error, "2c8f4a17-6e3b-4d95-b0a1-7f5e9c3d2b84")
	}
	if res.RowsAffected != int64(len(slices.Compact(slices.Sorted(slices.Values(ids))))) {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "provider model not found", nil, "9a4d1e63-2b7f-4c08-85e6-d3f1a0b7c925")
	}
	return nil
}

// SetMissedSyncs sets missed_syncs per offering, in id order.
func (repo *ProviderModelGormRepository) SetMissedSyncs(ctx context.Context, counts map[uint]int) error {
	defer domainmodel.NoteCatalogWrite()
	return repo.db.WithinTransaction(ctx, func(ctx context.Context) error {
		for _, id := range sortedKeys(counts) {
			if err := repo.updateColumns(ctx, id, map[string]any{"missed_syncs": counts[id]},
				"5002fe8d-a7f9-4410-9fbc-8fc5667985b1", "79c2321e-dc29-4a5d-8393-c8dfe4a603a7"); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetMissListedAt sets last_miss_listed_at to at on the offerings ids, unless
// it is already later: a miss applied late, from an older listing, never
// moves it backwards.
func (repo *ProviderModelGormRepository) SetMissListedAt(ctx context.Context, ids []uint, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	if err := repo.db.GetTx(ctx).WithContext(ctx).Exec(
		`UPDATE provider_models SET last_miss_listed_at = GREATEST(COALESCE(last_miss_listed_at, ?), ?) WHERE id IN ?`,
		at.UTC(), at.UTC(), sorted).Error; err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to record the missed sync's listing time", err, "8f2c4b61-3d7e-4a95-b0c8-6e1f9a2d47c3")
	}
	return nil
}

// SetPricingMirror writes pricing and pricing_source = 'manual', so native
// sync no longer rewrites the price.
func (repo *ProviderModelGormRepository) SetPricingMirror(ctx context.Context, id uint, p domainmodel.Pricing) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to encode pricing", err, "1dd6993b-f109-4553-b4ec-b6c892243dd4")
	}
	defer domainmodel.NoteCatalogWrite()
	return repo.updateColumns(ctx, id, map[string]any{
		"pricing":        string(raw),
		"pricing_source": string(domainmodel.PricingSourceManual),
	}, "95b5633a-938e-4be9-9fa6-d1446173bf2d", "f4516ba5-4a15-448c-94ac-4d20887714a3")
}

// LockByModelKey locks every offering of the model key, in id order, until
// the caller's transaction ends. Outside a transaction the lock would be
// released at once, so that is refused.
func (repo *ProviderModelGormRepository) LockByModelKey(ctx context.Context, modelPublicID string) error {
	tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB)
	if !ok || tx == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "LockByModelKey needs a transaction", nil, "a9cc43ef-0a48-4d90-9d24-b444d4183484")
	}
	var ids []uint
	if err := tx.WithContext(ctx).Raw(
		`SELECT id FROM provider_models WHERE model_public_id = ? AND deleted_at IS NULL ORDER BY id FOR UPDATE`,
		strings.TrimSpace(modelPublicID)).Scan(&ids).Error; err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to lock model offerings", err, "36cc09a5-7cf2-4296-a768-8605efb061c8")
	}
	return nil
}

// HasDeletedOffering looks past soft deletion: the unique key on
// (provider_id, model_public_id) still counts a deleted row.
func (repo *ProviderModelGormRepository) HasDeletedOffering(ctx context.Context, providerID uint, modelPublicID string) (bool, error) {
	var n int64
	if err := repo.db.GetTx(ctx).WithContext(ctx).Unscoped().Model(&dbschema.ProviderModel{}).
		Where("provider_id = ? AND model_public_id = ? AND deleted_at IS NOT NULL", providerID, strings.TrimSpace(modelPublicID)).
		Count(&n).Error; err != nil {
		return false, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to check deleted offerings", err, "3d98fabe-aa8d-4335-b628-b88d8b669099")
	}
	return n > 0, nil
}

// updateColumns writes the named columns of one live offering and reports a
// missing one as not found.
func (repo *ProviderModelGormRepository) updateColumns(ctx context.Context, id uint, cols map[string]any, dbErrUUID, notFoundUUID string) error {
	res := repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ProviderModel{}).Where("id = ?", id).UpdateColumns(cols)
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update provider model", res.Error, dbErrUUID)
	}
	if res.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "provider model not found", nil, notFoundUUID)
	}
	return nil
}

func sortedKeys[V any](m map[uint]V) []uint {
	keys := make([]uint, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
