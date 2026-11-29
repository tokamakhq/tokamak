package insightsaccessrepo

import (
	"context"

	"gorm.io/gorm"
	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/insightsaccess"
)

type Repository struct{ db *gorm.DB }

func NewRepository(db *gorm.DB) *Repository { return &Repository{db: db} }

func (r *Repository) MemberByEmail(ctx context.Context, organizationID uint, email string) (uint, error) {
	if organizationID == 0 {
		return 0, insightsaccess.ErrForbidden
	}
	var users []uint
	err := r.db.WithContext(ctx).Raw(`SELECT DISTINCT u.id FROM users u
 JOIN organization_members m ON m.user_id = u.id
 JOIN organizations o ON o.id = m.organization_id
 WHERE m.organization_id = ? AND LOWER(TRIM(u.email)) = ? AND u.deleted_at IS NULL
 AND o.archived_at IS NULL AND u.auth_provider <> 'service_account' LIMIT 2`, organizationID, email).Scan(&users).Error
	if err != nil {
		return 0, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "resolve insights member", "e8a60c59-216d-4fef-af90-e6f6f7b93264")
	}
	if len(users) != 1 {
		return 0, insightsaccess.ErrNotFound
	}
	return users[0], nil
}
