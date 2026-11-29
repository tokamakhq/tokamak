package modelrepo

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database/dbschema"
	"tokamak/core/internal/infra/database/transaction"
)

// ModelAliasGormRepository persists model aliases. Aliases are platform-wide,
// like the provider models they rename; there is no organization filter.
type ModelAliasGormRepository struct {
	db *transaction.Database
}

var _ domainmodel.ModelAliasRepository = (*ModelAliasGormRepository)(nil)

// uniqueViolationCode is Postgres SQLSTATE unique_violation.
const uniqueViolationCode = "23505"

func NewModelAliasGormRepository(db *transaction.Database) domainmodel.ModelAliasRepository {
	return &ModelAliasGormRepository{db: db}
}

func (repo *ModelAliasGormRepository) List(ctx context.Context) ([]*domainmodel.ModelAlias, error) {
	var rows []dbschema.ModelAlias
	if err := repo.db.GetTx(ctx).Order("model_public_id ASC").Find(&rows).Error; err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to list model aliases", err, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a01")
	}
	result := make([]*domainmodel.ModelAlias, 0, len(rows))
	for i := range rows {
		result = append(result, rows[i].EtoD())
	}
	return result, nil
}

func (repo *ModelAliasGormRepository) FindByAlias(ctx context.Context, alias string) (*domainmodel.ModelAlias, error) {
	return repo.findOne(ctx, "alias = ?", alias, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a02")
}

func (repo *ModelAliasGormRepository) FindByModelPublicID(ctx context.Context, modelPublicID string) (*domainmodel.ModelAlias, error) {
	return repo.findOne(ctx, "model_public_id = ?", modelPublicID, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a03")
}

func (repo *ModelAliasGormRepository) findOne(ctx context.Context, where, value, uuid string) (*domainmodel.ModelAlias, error) {
	var row dbschema.ModelAlias
	err := repo.db.GetTx(ctx).Where(where, value).First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model alias not found", nil, uuid)
		}
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to load model alias", err, uuid)
	}
	return row.EtoD(), nil
}

// Upsert inserts the alias or replaces the alias of a model that already has
// one; updated_at moves on replace. The alias UNIQUE constraint still guards
// two models claiming one alias — the service checks first, this is the
// backstop.
func (repo *ModelAliasGormRepository) Upsert(ctx context.Context, alias *domainmodel.ModelAlias) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	row := dbschema.NewSchemaModelAlias(alias)
	err := repo.db.GetTx(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model_public_id"}},
		DoUpdates: clause.Assignments(map[string]any{"alias": row.Alias, "updated_at": gorm.Expr("now()")}),
	}).Create(row).Error
	if err != nil {
		// Only a unique violation is a collision (another model already holds
		// this alias); a lost connection or a timeout is an internal failure,
		// not a 409 the admin would read as "pick another name".
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == uniqueViolationCode {
			return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeConflict, "alias already points at another model", err, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a04")
		}
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to save model alias", err, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a07")
	}
	var saved dbschema.ModelAlias
	if err := repo.db.GetTx(ctx).Where("model_public_id = ?", row.ModelPublicID).First(&saved).Error; err == nil {
		alias.CreatedAt = saved.CreatedAt
		alias.UpdatedAt = saved.UpdatedAt
	}
	return nil
}

func (repo *ModelAliasGormRepository) Delete(ctx context.Context, modelPublicID string) error {
	// Any write can change what a model id resolves to (domainmodel.ResolutionCache).
	defer domainmodel.NoteCatalogWrite()
	result := repo.db.GetTx(ctx).Where("model_public_id = ?", modelPublicID).Delete(&dbschema.ModelAlias{})
	if result.Error != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeInternal, "failed to delete model alias", result.Error, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a05")
	}
	if result.RowsAffected == 0 {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeNotFound, "model alias not found", nil, "0c4b2e77-3a1f-4d6b-8e2a-5f7c9d1b3a06")
	}
	return nil
}
