package modelrepo

import (
	"context"
	"errors"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/query"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/gormgen"
	"tokamak/core/internal/infra/database/transaction"

	"gorm.io/gorm"
)

// Model catalogs are platform-wide, not org-scoped — same as providers/
// provider_models (see provider_repository.go). This repository
// intentionally never filters by organization_id.
type ModelCatalogGormRepository struct {
	db *transaction.Database
}

var _ domainmodel.ModelCatalogRepository = (*ModelCatalogGormRepository)(nil)

func NewModelCatalogGormRepository(db *transaction.Database) domainmodel.ModelCatalogRepository {
	return &ModelCatalogGormRepository{db: db}
}

func (repo *ModelCatalogGormRepository) applyFilter(query *gormgen.Query, sql gormgen.IModelCatalogDo, filter domainmodel.ModelCatalogFilter) gormgen.IModelCatalogDo {
	if filter.IDs != nil && len(*filter.IDs) > 0 {
		sql = sql.Where(query.ModelCatalog.ID.In((*filter.IDs)...))
	}
	if filter.PublicID != nil {
		sql = sql.Where(query.ModelCatalog.PublicID.Eq(*filter.PublicID))
	}
	if filter.IsModerated != nil {
		sql = sql.Where(query.ModelCatalog.IsModerated.Is(*filter.IsModerated))
	}

	if filter.Active != nil {
		sql = sql.Where(query.ModelCatalog.Active.Is(*filter.Active))
	}
	if filter.Status != nil {
		sql = sql.Where(query.ModelCatalog.Status.Eq(string(*filter.Status)))
	}
	if filter.Experimental != nil {
		sql = sql.Where(query.ModelCatalog.Experimental.Is(*filter.Experimental))
	}
	if filter.RequiresFeatureFlag != nil {
		sql = sql.Where(query.ModelCatalog.RequiresFeatureFlag.Eq(*filter.RequiresFeatureFlag))
	}
	if filter.SupportsImages != nil {
		sql = sql.Where(query.ModelCatalog.SupportsImages.Is(*filter.SupportsImages))
	}
	if filter.SupportsEmbeddings != nil {
		sql = sql.Where(query.ModelCatalog.SupportsEmbeddings.Is(*filter.SupportsEmbeddings))
	}
	if filter.SupportsReasoning != nil {
		sql = sql.Where(query.ModelCatalog.SupportsReasoning.Is(*filter.SupportsReasoning))
	}
	if filter.SupportsInstruct != nil {
		sql = sql.Where(query.ModelCatalog.SupportsInstruct.Is(*filter.SupportsInstruct))
	}
	if filter.SupportsAudio != nil {
		sql = sql.Where(query.ModelCatalog.SupportsAudio.Is(*filter.SupportsAudio))
	}
	if filter.SupportsVideo != nil {
		sql = sql.Where(query.ModelCatalog.SupportsVideo.Is(*filter.SupportsVideo))
	}
	if filter.SupportsTools != nil {
		sql = sql.Where(query.ModelCatalog.SupportsTools.Is(*filter.SupportsTools))
	}
	if filter.SupportsBrowser != nil {
		sql = sql.Where(query.ModelCatalog.SupportsBrowser.Is(*filter.SupportsBrowser))
	}
	if filter.Family != nil && *filter.Family != "" {
		sql = sql.Where(query.ModelCatalog.Family.Eq(*filter.Family))
	}
	return sql
}

func (repo *ModelCatalogGormRepository) Create(ctx context.Context, catalog *domainmodel.ModelCatalog) error {
	// A catalog's active flag and deletion decide whether its models resolve
	// (domainmodel.ResolutionCache), so every write bumps the catalog version.
	defer domainmodel.NoteCatalogWrite()
	model, err := dbschema.NewSchemaModelCatalog(catalog)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to convert model catalog to schema", err, "4850d796-eba9-4027-822a-8c1db9633fe0")
	}
	// Only Create writes an explicit lifecycle; Update never does, so a stale
	// read cannot undo a SetLifecycle.
	if catalog.Lifecycle.Valid() {
		model.Lifecycle = string(catalog.Lifecycle)
	}
	query := repo.db.GetQuery(ctx)
	if err := query.ModelCatalog.WithContext(ctx).Create(model); err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to create model catalog", err, "576a4099-91ff-4af7-b53a-898336b6ac94")
	}
	catalog.ID = model.ID
	catalog.CreatedAt = model.CreatedAt
	catalog.UpdatedAt = model.UpdatedAt
	catalog.Status = domainmodel.ModelCatalogStatus(model.Status)
	if l := domainmodel.Lifecycle(model.Lifecycle); l.Valid() {
		catalog.Lifecycle = l
	}
	return nil
}

// Update writes the catalog's non-zero fields except active, lifecycle and
// public_id. Legacy sync refreshes a catalog from a struct it read earlier;
// were active written, a retirement committed in between would be undone with
// active=true beside lifecycle=retired, and were public_id written, a draft's
// rename committed in between would be undone while its offerings stay on the
// new id. SetLifecycle (and BatchUpdateActive) and SetPublicID are the writers
// of those columns.
func (repo *ModelCatalogGormRepository) Update(ctx context.Context, catalog *domainmodel.ModelCatalog) error {
	// A catalog's active flag and deletion decide whether its models resolve
	// (domainmodel.ResolutionCache), so every write bumps the catalog version.
	defer domainmodel.NoteCatalogWrite()
	model, err := dbschema.NewSchemaModelCatalog(catalog)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to convert model catalog to schema", err, "01276cbf-469c-4f3c-ae07-d572baf74f87")
	}
	err = repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ModelCatalog{}).Where("id = ?", model.ID).
		Omit("active", "lifecycle", "public_id").Updates(model).Error
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to update model catalog", err, "b2e94c17-6f3a-4d58-8c09-3a71e5d2f846")
	}
	return nil
}

// SetPublicID writes the model's public id alone.
func (repo *ModelCatalogGormRepository) SetPublicID(ctx context.Context, id uint, publicID string) error {
	defer domainmodel.NoteCatalogWrite()
	res := repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ModelCatalog{}).Where("id = ?", id).
		Update("public_id", publicID)
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to set the model's public id", res.Error, "5d1f8c3a-7b24-4e96-a0c1-9e3b62d47f15")
	}
	if res.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", nil, "a8e47b19-2c5d-4f03-b6e8-71d9c4a2350e")
	}
	return nil
}

// UpdateEditableColumns writes only the named columns, so the active flag a
// stale read carries never undoes a SetLifecycle.
func (repo *ModelCatalogGormRepository) UpdateEditableColumns(ctx context.Context, catalog *domainmodel.ModelCatalog, columns []string) error {
	if catalog == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "model catalog cannot be nil", nil, "c7ed7f7e-f464-4d6e-b223-2e90e02d09d7")
	}
	schema, err := dbschema.NewSchemaModelCatalog(catalog)
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "failed to convert model catalog to schema", err, "29a7181e-a4d7-41d0-82cd-c1284bef69da")
	}
	defer domainmodel.NoteCatalogWrite()
	return updateSelectedColumns(ctx, repo.db.GetTx(ctx), &dbschema.ModelCatalog{}, catalog.ID, schema, &schema.UpdatedAt,
		columns, domainmodel.ModelCatalogEditableColumns, "model catalog", editableColumnUUIDs{
			notEditable: "e54236fd-9c2c-412d-b6e2-6d6dfda04d2c",
			dbError:     "dda7d8d6-5cc9-4596-93da-06b392804392",
			notFound:    "598fe971-21a7-4731-ab6b-6f6a7f154427",
		})
}

func (repo *ModelCatalogGormRepository) DeleteByID(ctx context.Context, id uint) error {
	// A catalog's active flag and deletion decide whether its models resolve
	// (domainmodel.ResolutionCache), so every write bumps the catalog version.
	defer domainmodel.NoteCatalogWrite()
	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx).Where(query.ModelCatalog.ID.Eq(id))
	_, err := sql.Delete(&dbschema.ModelCatalog{})
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to delete model catalog", err, "27d71df3-0b21-4793-8042-19d3df51ac01")
	}
	return nil
}

func (repo *ModelCatalogGormRepository) FindByID(ctx context.Context, id uint) (*domainmodel.ModelCatalog, error) {
	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx).Where(query.ModelCatalog.ID.Eq(id))
	model, err := sql.First()
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", err, "d97cf4f2-b638-443b-9c4b-afe1de66fe25")
		}
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to find model catalog by ID", err, "dc31efe7-13e0-41df-9f20-ac366aa4d437")
	}
	catalog, err := model.EtoD()
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to convert model catalog from schema", err, "6fe551cc-e2c9-40ff-915b-5e88b84126b6")
	}
	return catalog, nil
}

func (repo *ModelCatalogGormRepository) FindByPublicID(ctx context.Context, publicID string) (*domainmodel.ModelCatalog, error) {
	filter := domainmodel.ModelCatalogFilter{
		PublicID: &publicID,
	}
	results, err := repo.FindByFilter(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, platformerrors.NewErrorWithContext(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", nil, "772954bd-28fa-46f6-9237-057a1e61f8fd", map[string]any{
			"public_id": publicID,
		})
	}
	if len(results) > 1 {
		return nil, platformerrors.NewErrorWithContext(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeTooManyRecords,
			"multiple model catalogs found with same public ID", nil, "", map[string]any{
				"public_id": publicID,
				"count":     len(results),
			})
	}
	return results[0], nil
}

func (repo *ModelCatalogGormRepository) FindByFilter(ctx context.Context, filter domainmodel.ModelCatalogFilter, p *query.Pagination) ([]*domainmodel.ModelCatalog, error) {
	// orgscope:exempt platform-wide by design.
	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	if p != nil {
		if p.Limit != nil && *p.Limit > 0 {
			sql = sql.Limit(*p.Limit)
		}
		if p.Offset != nil && *p.Offset >= 0 {
			sql = sql.Offset(*p.Offset)
		}
		if p.Order == "desc" {
			sql = sql.Order(query.ModelCatalog.CreatedAt.Desc())
		} else {
			sql = sql.Order(query.ModelCatalog.CreatedAt.Asc())
		}
	}
	rows, err := sql.Find()
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to find model catalogs by filter", err, "982b14bf-11b8-4e96-9e74-b0fb689d81c1")
	}
	result := make([]*domainmodel.ModelCatalog, 0, len(rows))
	for _, item := range rows {
		domainItem, err := item.EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to convert model catalog from schema", err, "4e448960-8811-4401-a385-fd658ce54816")
		}
		result = append(result, domainItem)
	}
	return result, nil
}

func (repo *ModelCatalogGormRepository) Count(ctx context.Context, filter domainmodel.ModelCatalogFilter) (int64, error) {
	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	count, err := sql.Count()
	if err != nil {
		return 0, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to count model catalogs", err, "7830ad79-8377-4ae8-bf7e-3c9e1382644c")
	}
	return count, nil
}

func (repo *ModelCatalogGormRepository) BatchUpdateActive(ctx context.Context, filter domainmodel.ModelCatalogFilter, active bool) (int64, error) {
	// A catalog's active flag and deletion decide whether its models resolve
	// (domainmodel.ResolutionCache), so every write bumps the catalog version.
	defer domainmodel.NoteCatalogWrite()
	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx)
	sql = repo.applyFilter(query, sql, filter)
	result, err := sql.Update(query.ModelCatalog.Active, active)
	if err != nil {
		return 0, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to batch update model catalog active status", err, "e1878f1b-e6ca-4753-926a-21c41c02c201")
	}
	return result.RowsAffected, nil
}

func (repo *ModelCatalogGormRepository) FindByIDs(ctx context.Context, ids []uint) ([]*domainmodel.ModelCatalog, error) {
	if len(ids) == 0 {
		return []*domainmodel.ModelCatalog{}, nil
	}

	filter := domainmodel.ModelCatalogFilter{
		IDs: &ids,
	}
	return repo.FindByFilter(ctx, filter, nil)
}

func (repo *ModelCatalogGormRepository) FindByPublicIDs(ctx context.Context, publicIDs []string) ([]*domainmodel.ModelCatalog, error) {
	// orgscope:exempt platform-wide by design.
	if len(publicIDs) == 0 {
		return []*domainmodel.ModelCatalog{}, nil
	}

	query := repo.db.GetQuery(ctx)
	sql := query.ModelCatalog.WithContext(ctx).Where(query.ModelCatalog.PublicID.In(publicIDs...))
	rows, err := sql.Find()
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to find model catalogs by public IDs", err, "fcd6a1a6-b9bd-43f4-8f57-dbfa21a6d489")
	}

	catalogs := make([]*domainmodel.ModelCatalog, 0, len(rows))
	for _, item := range rows {
		catalog, err := item.EtoD()
		if err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to convert model catalog from schema", err, "3f55f3ea-b139-407d-aa43-3952881de22f")
		}
		catalogs = append(catalogs, catalog)
	}
	return catalogs, nil
}

// SetLifecycle writes lifecycle and active = (l == live) in one statement, so
// request paths that read active never see the two disagree. It is the
// only writer of lifecycle.
func (repo *ModelCatalogGormRepository) SetLifecycle(ctx context.Context, id uint, l domainmodel.Lifecycle) error {
	if !l.Valid() {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeValidation, "invalid model lifecycle", nil, "11df8b85-6c62-412d-9ae0-8785b75f614b")
	}
	defer domainmodel.NoteCatalogWrite()
	res := repo.db.GetTx(ctx).WithContext(ctx).Model(&dbschema.ModelCatalog{}).Where("id = ?", id).
		UpdateColumns(map[string]any{"lifecycle": string(l), "active": l == domainmodel.LifecycleLive})
	if res.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to set model lifecycle", res.Error, "733b0b42-187c-4425-933c-fbfa4032daa4")
	}
	if res.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", nil, "d05900ab-6efe-4928-8667-b4969a3e425a")
	}
	return nil
}

// LockForUpdate locks one model row until the caller's transaction ends. It
// is the single lock every catalog admin write takes, whatever key its
// offerings carry.
func (repo *ModelCatalogGormRepository) LockForUpdate(ctx context.Context, id uint) error {
	tx, ok := ctx.Value(transaction.TransactionContextKey{}).(*gorm.DB)
	if !ok || tx == nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "LockForUpdate needs a transaction", nil, "d90f9846-4273-430f-b1b3-b5da9146183c")
	}
	var ids []uint
	if err := tx.WithContext(ctx).Raw(`SELECT id FROM model_catalogs WHERE id = ? AND deleted_at IS NULL FOR UPDATE`, id).Scan(&ids).Error; err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to lock the model", err, "cf9746af-b856-4a48-9739-bcb1a7db9cd3")
	}
	if len(ids) == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model catalog not found", nil, "ad12bac7-535e-4b7f-8809-0974c26ea2c2")
	}
	return nil
}
