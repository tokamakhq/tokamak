package organizationrepo

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/database/dbschema"
)

// ListOrganizations returns all organizations, optionally including archived
// ones. Ordered with the default org first, then by name.
func (r *PostgresRepository) ListOrganizations(ctx context.Context, includeArchived bool) ([]organization.Organization, error) {
	q := r.conn(ctx).WithContext(ctx).Model(&dbschema.Organization{})
	if !includeArchived {
		q = q.Where("archived_at IS NULL")
	}
	var schemas []dbschema.Organization
	if err := q.Order("is_default DESC, name ASC").Find(&schemas).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list organizations", "2c7f0a1e-3b4d-4f9a-8c1d-6e2f9a4b7c10")
	}
	out := make([]organization.Organization, len(schemas))
	for i := range schemas {
		out[i] = *schemas[i].EtoD()
	}
	return out, nil
}

// GetOrganizationByID returns a single organization (including archived).
func (r *PostgresRepository) GetOrganizationByID(ctx context.Context, id uint) (*organization.Organization, error) {
	var schema dbschema.Organization
	err := r.conn(ctx).WithContext(ctx).Where("id = ?", id).First(&schema).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to get organization", "8d1b2c3e-4f5a-4b6c-9d8e-1a2b3c4d5e6f")
	}
	return schema.EtoD(), nil
}

// GetOrganizationByPublicID returns the organization carrying the given
// `org_…` public id, or nil when none does.
func (r *PostgresRepository) GetOrganizationByPublicID(ctx context.Context, publicID string) (*organization.Organization, error) {
	var schema dbschema.Organization
	err := r.conn(ctx).WithContext(ctx).Where("public_id = ?", publicID).First(&schema).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to get organization by public id", "5b0c7e21-3d9a-4f6e-8a1c-2e7d9b4f6a13")
	}
	return schema.EtoD(), nil
}

// GetOrganizationBySlug returns a single organization by its UNIQUE slug
// (including archived), or (nil, nil) when there is none.
//
// Reads through the unique index rather than scanning, and deliberately does
// NOT filter archived rows: the personal-org handshake uses this as its
// idempotency lookup, and an org archived by a failed owner-grant must still
// be found so the retry reuses it instead of minting a second public_id.
func (r *PostgresRepository) GetOrganizationBySlug(ctx context.Context, slug string) (*organization.Organization, error) {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return nil, nil
	}
	var schema dbschema.Organization
	// r.conn(ctx), not r.db: this is the personal-org handshake's idempotency
	// lookup, and it has to see the org the SAME transaction just inserted or the
	// retry mints a second public_id.
	err := r.conn(ctx).WithContext(ctx).Where("slug = ?", slug).First(&schema).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to get organization by slug", "b4e17c92-6d05-4a38-9f1b-2c8a05d7e463")
	}
	return schema.EtoD(), nil
}

// CreateOrganization inserts a new organization. The caller supplies PublicID
// and Slug; allowed_email_domains falls back to the column default.
func (r *PostgresRepository) CreateOrganization(ctx context.Context, org *organization.Organization) error {
	schema := dbschema.Organization{
		PublicID:            org.PublicID,
		Name:                org.Name,
		Slug:                org.Slug,
		IsDefault:           false,
		AllowedEmailDomains: dbschema.StringSliceJSON(org.AllowedEmailDomains),
		EnabledFeatures:     dbschema.FeatureMapJSON(org.EnabledFeatures),
		IsPersonal:          org.IsPersonal,
	}
	if err := r.conn(ctx).WithContext(ctx).Create(&schema).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to create organization", "5f6a7b8c-9d0e-4a1b-8c2d-3e4f5a6b7c8d")
	}
	org.ID = schema.ID
	org.CreatedAt = schema.CreatedAt
	org.UpdatedAt = schema.UpdatedAt
	return nil
}

// UpdateOrganizationName renames an organization.
func (r *PostgresRepository) UpdateOrganizationName(ctx context.Context, id uint, name string) error {
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.Organization{}).
		Where("id = ?", id).
		Updates(map[string]any{"name": name, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to update organization name", "9e0f1a2b-3c4d-4e5f-8a6b-7c8d9e0f1a2b")
	}
	return nil
}

// SetOrganizationOwner records the org's owner. ownerUserID must reference a
// live user — the FK rejects anything else, which is the
// point: a dangling owner would make the org look manageable when it isn't.
func (r *PostgresRepository) SetOrganizationOwner(ctx context.Context, organizationID, ownerUserID uint) error {
	// r.conn(ctx), not r.db: this repository joins the AMBIENT transaction when
	// there is one (billing Q5's org lifecycle commits the owner and the billing
	// subject's provisioning together), and r.db would open its own connection and
	// commit outside it.
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.Organization{}).
		Where("id = ?", organizationID).
		Updates(map[string]any{"owner_id": ownerUserID, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to set organization owner", "5b1d0c7e-9a24-4f38-8b6d-2c7e5a1f9034")
	}
	return nil
}

// SetOrganizationArchived sets or clears archived_at.
func (r *PostgresRepository) SetOrganizationArchived(ctx context.Context, id uint, archived bool) error {
	var archivedAt any
	if archived {
		archivedAt = time.Now()
	} else {
		archivedAt = nil
	}
	if err := r.conn(ctx).WithContext(ctx).
		Model(&dbschema.Organization{}).
		Where("id = ?", id).
		Updates(map[string]any{"archived_at": archivedAt, "updated_at": gorm.Expr("NOW()")}).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to set organization archived state", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d")
	}
	return nil
}

// GetUserIDByEmail resolves an active user's id by exact (case-insensitive) email.
func (r *PostgresRepository) GetUserIDByEmail(ctx context.Context, email string) (uint, bool, error) {
	var row struct{ ID uint }
	err := r.conn(ctx).WithContext(ctx).
		Table("users").
		Select("id").
		Where("deleted_at IS NULL AND lower(email) = lower(?)", email).
		Limit(1).
		Scan(&row).Error
	if err != nil {
		return 0, false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to look up user by email", "6b7c8d9e-0f1a-4b2c-8d3e-4f5a6b7c8d9e")
	}
	if row.ID == 0 {
		return 0, false, nil
	}
	return row.ID, true, nil
}
