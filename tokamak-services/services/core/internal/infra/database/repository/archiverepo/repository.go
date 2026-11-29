package archiverepo

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/archive"
	"tokamak/core/internal/infra/database/dbschema"
)

// PostgresRepository implements archive.Repository using GORM.
type PostgresRepository struct {
	db *gorm.DB
}

// NewPostgresRepository creates a new archive repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

// Create inserts a new archive metadata record.
func (r *PostgresRepository) Create(ctx context.Context, record *archive.ArchiveRecord) error {
	schema := dbschema.NewSchemaRequestArchive(record)
	if err := r.db.WithContext(ctx).Create(schema).Error; err != nil {
		return platformerrors.NewError(ctx, platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError, "failed to create archive record", err,
			"c2a0f8e4-21c7-4f5b-9a2e-6d8f9e1a0001")
	}
	record.ID = schema.ID
	return nil
}

// GetByRequestID fetches archive metadata by request ID.
func (r *PostgresRepository) GetByRequestID(ctx context.Context, requestID string) (*archive.ArchiveRecord, error) {
	var schema dbschema.RequestArchive
	if err := r.db.WithContext(ctx).Where("request_id = ?", requestID).First(&schema).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository,
				platformerrors.ErrorTypeNotFound, "archive not found", err,
				"c2a0f8e4-21c7-4f5b-9a2e-6d8f9e1a0002")
		}
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError, "failed to get archive by request_id", err,
			"c2a0f8e4-21c7-4f5b-9a2e-6d8f9e1a0003")
	}
	return schema.EtoD(), nil
}

// List fetches archive records with optional filters and pagination.
func (r *PostgresRepository) List(ctx context.Context, filter archive.ArchiveFilter) ([]archive.ArchiveRecord, int64, error) {
	query := r.db.WithContext(ctx).Model(&dbschema.RequestArchive{})

	if filter.UserID != nil {
		query = query.Where("user_id = ?", *filter.UserID)
	}
	if filter.Model != nil {
		query = query.Where("model = ?", *filter.Model)
	}
	if filter.StartDate != nil {
		query = query.Where("created_at >= ?", *filter.StartDate)
	}
	if filter.EndDate != nil {
		query = query.Where("created_at <= ?", *filter.EndDate)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, platformerrors.NewError(ctx, platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError, "failed to count archive records", err,
			"c2a0f8e4-21c7-4f5b-9a2e-6d8f9e1a0004")
	}

	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}

	var schemas []dbschema.RequestArchive
	if err := query.Order("created_at DESC").
		Offset(filter.Offset).
		Limit(filter.Limit).
		Find(&schemas).Error; err != nil {
		return nil, 0, platformerrors.NewError(ctx, platformerrors.LayerRepository,
			platformerrors.ErrorTypeDatabaseError, "failed to list archive records", err,
			"c2a0f8e4-21c7-4f5b-9a2e-6d8f9e1a0005")
	}

	records := make([]archive.ArchiveRecord, len(schemas))
	for i := range schemas {
		records[i] = *schemas[i].EtoD()
	}
	return records, total, nil
}
