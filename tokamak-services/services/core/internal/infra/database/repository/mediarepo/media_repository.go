package mediarepo

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/media"
	"tokamak/core/internal/infra/database/dbschema"
)

// MediaRepository handles media object persistence.
type MediaRepository struct {
	db *gorm.DB
}

var _ media.Repository = (*MediaRepository)(nil)

func NewMediaRepository(db *gorm.DB) *MediaRepository {
	return &MediaRepository{db: db}
}

func (r *MediaRepository) FindByHash(ctx context.Context, scope media.Scope, hash string) (*media.MediaObject, error) {
	var entity dbschema.MediaObject
	if !scope.Valid() {
		return nil, errors.New("invalid media scope")
	}
	err := r.db.WithContext(ctx).
		Where("sha256 = ? AND organization_id = ? AND owner_id = ? AND retention_until > now()", hash, scope.OrganizationID, scope.OwnerID).
		Order("retention_until DESC").First(&entity).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to find media by hash",
			err,
			"7a8f3d2e-4b1c-4a9e-8f7d-2c3e4f5a6b7c",
		)
	}
	return entity.EtoD(), nil
}

func (r *MediaRepository) Create(ctx context.Context, obj *media.MediaObject) error {
	if obj.OrganizationID <= 0 || obj.OwnerID <= 0 {
		return errors.New("invalid media scope")
	}
	entity := dbschema.MediaObjectDtoE(obj)
	err := r.db.WithContext(ctx).Create(entity).Error
	if err != nil {
		return platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to create media object",
			err,
			"9b2e4f5a-6c7d-4e8f-9a0b-1c2d3e4f5a6b",
		)
	}
	return nil
}

func (r *MediaRepository) GetByID(ctx context.Context, scope media.Scope, id string) (*media.MediaObject, error) {
	var entity dbschema.MediaObject
	if !scope.Valid() {
		return nil, errors.New("invalid media scope")
	}
	err := r.db.WithContext(ctx).Where("id = ? AND organization_id = ? AND owner_id = ? AND retention_until > now()", id, scope.OrganizationID, scope.OwnerID).First(&entity).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, platformerrors.NewError(
				ctx,
				platformerrors.LayerRepository,
				platformerrors.ErrorTypeNotFound,
				"media object not found",
				err,
				"1c2d3e4f-5a6b-4c7d-8e9f-0a1b2c3d4e5f",
			)
		}
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to get media by id",
			err,
			"2d3e4f5a-6b7c-4d8e-9f0a-1b2c3d4e5f6a",
		)
	}
	return entity.EtoD(), nil
}
