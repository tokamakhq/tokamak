package adminconfigrepo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/infra/database/dbschema"
)

// GormRepository implements adminconfig.Repository using GORM.
type GormRepository struct {
	db *gorm.DB
}

var _ adminconfig.Repository = (*GormRepository)(nil)

// NewGormRepository constructs a new admin config repository.
func NewGormRepository(db *gorm.DB) adminconfig.Repository {
	return &GormRepository{db: db}
}

// List returns all admin config entries ordered by category, config_key.
func (r *GormRepository) List(ctx context.Context) ([]adminconfig.AdminConfigEntry, error) {
	var entities []dbschema.AdminConfig
	err := r.db.WithContext(ctx).
		Order("category ASC, config_key ASC").
		Find(&entities).
		Error
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to list admin config entries",
			err,
			"ac-01",
		)
	}

	result := make([]adminconfig.AdminConfigEntry, len(entities))
	for i := range entities {
		result[i] = *entities[i].EtoD()
	}
	return result, nil
}

// GetByKey retrieves a single admin config entry by config_key.
func (r *GormRepository) GetByKey(ctx context.Context, key string) (*adminconfig.AdminConfigEntry, error) {
	var entity dbschema.AdminConfig
	err := r.db.WithContext(ctx).
		Where("config_key = ?", key).
		First(&entity).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to find admin config by key",
			err,
			"ac-02",
		)
	}
	return entity.EtoD(), nil
}

// Upsert inserts or updates a single admin config entry.
func (r *GormRepository) Upsert(ctx context.Context, entry *adminconfig.AdminConfigEntry) (*adminconfig.AdminConfigEntry, error) {
	entity := dbschema.NewSchemaAdminConfig(entry)

	err := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "config_key"}},
			DoUpdates: clause.Assignments(map[string]interface{}{
				"config_value": entity.ConfigValue,
				"source":       entity.Source,
				"updated_by":   entity.UpdatedBy,
				"updated_at":   gorm.Expr("NOW()"),
			}),
		}).
		Create(entity).
		Error
	if err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to upsert admin config entry",
			err,
			"ac-03",
		)
	}

	var persisted dbschema.AdminConfig
	if err := r.db.WithContext(ctx).
		Where("config_key = ?", entry.ConfigKey).
		First(&persisted).
		Error; err != nil {
		return nil, platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to reload upserted admin config entry",
			err,
			"ac-04",
		)
	}
	return persisted.EtoD(), nil
}

// BulkUpsertEnvValues upserts env values for all registry keys.
// Always updates env_value. Only updates config_value when source='env'
// (preserves admin overrides).
func (r *GormRepository) BulkUpsertEnvValues(ctx context.Context, entries []adminconfig.AdminConfigEntry) error {
	if len(entries) == 0 {
		return nil
	}

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, entry := range entries {
			entity := dbschema.NewSchemaAdminConfig(&entry)

			err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "config_key"}},
				DoUpdates: clause.Assignments(map[string]interface{}{
					"env_value":    entity.EnvValue,
					"is_sensitive": entity.IsSensitive,
					"category":     entity.Category,
					"description":  entity.Description,
					"updated_at":   gorm.Expr("NOW()"),
					// Only update config_value when source is still 'env'
					"config_value": gorm.Expr("CASE WHEN admin_config.source = 'env' THEN ? ELSE admin_config.config_value END", entity.EnvValue),
				}),
			}).Create(entity).Error
			if err != nil {
				return platformerrors.NewError(
					ctx,
					platformerrors.LayerRepository,
					platformerrors.ErrorTypeDatabaseError,
					"failed to bulk upsert admin config entry",
					err,
					"ac-05",
				)
			}
		}
		return nil
	})
}

// ResetAllToEnv resets all entries to source='env' and config_value=env_value.
func (r *GormRepository) ResetAllToEnv(ctx context.Context) error {
	err := r.db.WithContext(ctx).
		Model(&dbschema.AdminConfig{}).
		Where("config_key IN ?", registryKeys()).
		Updates(map[string]interface{}{
			"source":       "env",
			"config_value": gorm.Expr("env_value"),
			"updated_at":   gorm.Expr("NOW()"),
		}).
		Error
	if err != nil {
		return platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to reset admin config to env values",
			err,
			"ac-06",
		)
	}
	return nil
}

// ResetKeyToEnv resets a single entry to source='env' and config_value=env_value.
func (r *GormRepository) ResetKeyToEnv(ctx context.Context, key string) error {
	err := r.db.WithContext(ctx).
		Model(&dbschema.AdminConfig{}).
		Where("config_key = ?", key).
		Updates(map[string]interface{}{
			"source":       "env",
			"config_value": gorm.Expr("env_value"),
			"updated_at":   gorm.Expr("NOW()"),
		}).
		Error
	if err != nil {
		return platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to reset admin config entry to env value",
			err,
			"ac-08",
		)
	}
	return nil
}

// Fingerprint returns a value that changes whenever any admin_config row
// changes. Row count and newest updated_at cover almost every write (each
// write path touches updated_at with NOW()), and the content digest closes
// the residual window: NOW() is the transaction timestamp, so two writes
// landing in the same clock tick with an unchanged row count would otherwise
// produce identical fingerprints. The table is small (tens of rows), so the
// per-poll aggregate is cheap.
func (r *GormRepository) Fingerprint(ctx context.Context) (string, error) {
	var fp struct {
		Total  int64
		Last   *time.Time
		Digest string
	}
	err := r.db.WithContext(ctx).
		Model(&dbschema.AdminConfig{}).
		Select("COUNT(*) AS total, MAX(updated_at) AS last, COALESCE(md5(string_agg(config_key || '|' || source || '|' || config_value, ',' ORDER BY config_key)), '') AS digest").
		Take(&fp).
		Error
	if err != nil {
		return "", platformerrors.NewError(
			ctx,
			platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError,
			"failed to fingerprint admin config",
			err,
			"ac-09",
		)
	}
	last := ""
	if fp.Last != nil {
		last = fp.Last.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%d|%s|%s", fp.Total, last, fp.Digest), nil
}

// RetireKeys removes only the reviewed obsolete configuration rows. The bounded
// transaction can be retried at startup; no schema or financial tables change.
func (r *GormRepository) RetireKeys(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL statement_timeout = '30s'").Error; err != nil {
			return err
		}
		return tx.Where("config_key IN ?", keys).Delete(&dbschema.AdminConfig{}).Error
	})
	if err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError, "failed to retire obsolete config", err, "ac-07")
	}
	return nil
}

func registryKeys() []string {
	keys := make([]string, 0, len(adminconfig.Registry))
	for _, entry := range adminconfig.Registry {
		keys = append(keys, entry.ConfigKey)
	}
	return keys
}
