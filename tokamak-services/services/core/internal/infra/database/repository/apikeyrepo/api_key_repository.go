package apikeyrepo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/apikey"
	"tokamak/core/internal/infra/database/dbschema"
)

type Repository struct {
	db *gorm.DB
}

func NewAPIKeyRepository(db *gorm.DB) apikey.Repository {
	return &Repository{db: db}
}

func (r *Repository) Create(ctx context.Context, key *apikey.APIKey) (*apikey.APIKey, error) {
	model := dbschema.FromDomain(key)
	if err := r.db.WithContext(ctx).Create(model).Error; err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to create api key")
	}
	return model.EtoD(), nil
}

func (r *Repository) ListByUser(ctx context.Context, userID uint) ([]apikey.APIKey, error) {
	var models []dbschema.APIKey
	if err := r.db.WithContext(ctx).
		Where("user_id = ?", userID).
		Order("created_at DESC").
		Find(&models).Error; err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to list api keys")
	}
	result := make([]apikey.APIKey, 0, len(models))
	for _, m := range models {
		if domain := m.EtoD(); domain != nil {
			result = append(result, *domain)
		}
	}
	return result, nil
}

// ListUserKeys returns only user-created API keys (excludes system keys).
func (r *Repository) ListUserKeys(ctx context.Context, userID uint) ([]apikey.APIKey, error) {
	var models []dbschema.APIKey
	if err := r.db.WithContext(ctx).
		Where("user_id = ? AND is_system = ?", userID, false).
		Order("created_at DESC").
		Find(&models).Error; err != nil {
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to list user api keys")
	}
	result := make([]apikey.APIKey, 0, len(models))
	for _, m := range models {
		if domain := m.EtoD(); domain != nil {
			result = append(result, *domain)
		}
	}
	return result, nil
}

// FindActiveSystemKey finds a reusable active system key for the user.
func (r *Repository) FindActiveSystemKey(ctx context.Context, userID uint) (*apikey.APIKey, error) {
	var model dbschema.APIKey
	now := time.Now()
	// Find an active system key that won't expire in the next 5 minutes
	minExpiry := now.Add(5 * time.Minute)
	if err := r.db.WithContext(ctx).
		Where("user_id = ? AND is_system = ? AND revoked_at IS NULL AND expires_at > ?", userID, true, minExpiry).
		Order("expires_at DESC"). // Get the one with longest remaining validity
		First(&model).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to find active system key")
	}
	return model.EtoD(), nil
}

func (r *Repository) FindByID(ctx context.Context, id string) (*apikey.APIKey, error) {
	var model dbschema.APIKey
	if err := r.db.WithContext(ctx).First(&model, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to fetch api key")
	}
	return model.EtoD(), nil
}

func (r *Repository) CountActiveByUser(ctx context.Context, userID uint) (int64, error) {
	var count int64
	now := time.Now()
	err := r.db.WithContext(ctx).
		Model(&dbschema.APIKey{}).
		Where("user_id = ? AND revoked_at IS NULL AND expires_at > ?", userID, now).
		Count(&count).Error
	if err != nil {
		return 0, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to count api keys")
	}
	return count, nil
}

func (r *Repository) FindByHash(ctx context.Context, hash string) (*apikey.APIKey, error) {
	var model dbschema.APIKey
	if err := r.db.WithContext(ctx).Where("hash = ?", hash).First(&model).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, platformerrors.AsError(ctx, platformerrors.LayerRepository, err, "failed to fetch api key by hash")
	}
	return model.EtoD(), nil
}

func (r *Repository) MarkRevoked(ctx context.Context, id string, revokedAt time.Time) error {
	updateErr := r.db.WithContext(ctx).Model(&dbschema.APIKey{}).
		Where("id = ?", id).
		Update("revoked_at", revokedAt).Error
	if updateErr != nil {
		return platformerrors.AsError(
			ctx,
			platformerrors.LayerRepository,
			updateErr,
			"failed to revoke api key",
		)
	}
	return nil
}

func (r *Repository) HardDelete(ctx context.Context, id string) error {
	if err := r.db.WithContext(ctx).Where("id = ?", id).Delete(&dbschema.APIKey{}).Error; err != nil {
		return platformerrors.AsError(
			ctx,
			platformerrors.LayerRepository,
			err,
			"failed to delete api key",
		)
	}
	return nil
}

// PurgeExpiredSystemKeys hard-deletes system keys (is_system=true) whose
// expires_at is older than the provided cutoff. User-created keys are never
// touched — only the short-lived task / inference / webhook keys minted
// per automation run, which would otherwise pile up indefinitely.
func (r *Repository) PurgeExpiredSystemKeys(ctx context.Context, olderThan time.Time) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("is_system = ? AND expires_at < ?", true, olderThan).
		Delete(&dbschema.APIKey{})
	if res.Error != nil {
		return 0, platformerrors.AsError(
			ctx,
			platformerrors.LayerRepository,
			res.Error,
			"failed to purge expired system api keys",
		)
	}
	return res.RowsAffected, nil
}
