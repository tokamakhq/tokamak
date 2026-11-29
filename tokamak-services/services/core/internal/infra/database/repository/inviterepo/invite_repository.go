package inviterepo

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"tokamak/core/internal/domain/invite"
	"tokamak/core/internal/infra/database/dbschema"
)

// Ensure InviteGormRepository implements invite.Repository
var _ invite.Repository = (*InviteGormRepository)(nil)

// InviteGormRepository implements invite.Repository using GORM
type InviteGormRepository struct {
	db *gorm.DB
}

// NewInviteGormRepository creates a new invite repository
func NewInviteGormRepository(db *gorm.DB) invite.Repository {
	return &InviteGormRepository{db: db}
}

// Create creates a new invite request. Concurrent submissions for the same
// email both pass the handler's GetByEmail check, but only one wins the
// `uq_invite_requests_active_email` partial unique index — the loser
// surfaces as ErrInviteAlreadyExists so callers can return the same 409
// they would on the synchronous duplicate path.
func (r *InviteGormRepository) Create(ctx context.Context, inv *invite.InviteRequest) error {
	schema := dbschema.NewSchemaInviteRequest(inv)
	if err := r.db.WithContext(ctx).Create(schema).Error; err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return invite.ErrInviteAlreadyExists
		}
		return err
	}
	return nil
}

// GetByID retrieves an invite by ID
func (r *InviteGormRepository) GetByID(ctx context.Context, id string) (*invite.InviteRequest, error) {
	var schema dbschema.InviteRequest
	err := r.db.WithContext(ctx).Where("id = ?", id).First(&schema).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return schema.EtoD(), nil
}

// GetByEmail retrieves an invite by email
func (r *InviteGormRepository) GetByEmail(ctx context.Context, email string) (*invite.InviteRequest, error) {
	var schema dbschema.InviteRequest
	err := r.db.WithContext(ctx).Where("LOWER(email) = LOWER(?)", email).First(&schema).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return schema.EtoD(), nil
}

// GetByToken retrieves an invite by token
func (r *InviteGormRepository) GetByToken(ctx context.Context, token string) (*invite.InviteRequest, error) {
	var schema dbschema.InviteRequest
	err := r.db.WithContext(ctx).Where("invite_token = ?", token).First(&schema).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return schema.EtoD(), nil
}

// Update updates an invite request
func (r *InviteGormRepository) Update(ctx context.Context, inv *invite.InviteRequest) error {
	schema := dbschema.NewSchemaInviteRequest(inv)
	return r.db.WithContext(ctx).Save(schema).Error
}

// Delete removes an invite request
func (r *InviteGormRepository) Delete(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Where("id = ?", id).Delete(&dbschema.InviteRequest{}).Error
}

// List retrieves invites with filters
func (r *InviteGormRepository) List(ctx context.Context, req invite.ListInvitesRequest) ([]invite.InviteRequest, int64, error) {
	query := r.db.WithContext(ctx).Model(&dbschema.InviteRequest{})

	// Apply filters
	if req.Status != nil {
		query = query.Where("status = ?", string(*req.Status))
	}

	if req.Search != "" {
		search := "%" + strings.ToLower(req.Search) + "%"
		query = query.Where("LOWER(email) LIKE ?", search)
	}

	// Get total count
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	// Apply pagination and ordering
	query = query.Order("requested_at DESC")
	if req.Limit > 0 {
		query = query.Limit(req.Limit)
	}
	if req.Offset > 0 {
		query = query.Offset(req.Offset)
	}

	var schemas []dbschema.InviteRequest
	if err := query.Find(&schemas).Error; err != nil {
		return nil, 0, err
	}

	// Convert to domain entities
	invites := make([]invite.InviteRequest, len(schemas))
	for i, schema := range schemas {
		invites[i] = *schema.EtoD()
	}

	return invites, total, nil
}

// CountPending returns the count of pending invites
func (r *InviteGormRepository) CountPending(ctx context.Context) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).
		Model(&dbschema.InviteRequest{}).
		Where("status = ?", string(invite.StatusPending)).
		Count(&count).Error
	return count, err
}
