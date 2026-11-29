package organizationrepo

import (
	"context"
	"strings"

	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/database/dbschema"
)

func (r *PostgresRepository) ListOrganizationsByEmailDomain(ctx context.Context, domain string) ([]organization.Organization, error) {
	var rows []dbschema.Organization
	err := r.conn(ctx).WithContext(ctx).
		Where("archived_at IS NULL AND is_personal = false").
		Where("EXISTS (SELECT 1 FROM organization_domains d WHERE d.organization_id = organizations.id AND d.domain = ? AND d.status = 'verified' AND d.auto_join)", domain).
		Order("id ASC").Find(&rows).Error
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to find domain organizations", "9e96c7ee-3d0a-4500-a333-749141b52252")
	}
	organizations := make([]organization.Organization, len(rows))
	for index := range rows {
		organizations[index] = *rows[index].EtoD()
	}
	return organizations, nil
}

func (r *PostgresRepository) EnrollOrganizationMember(ctx context.Context, member *organization.Member, email string, publish func(context.Context) error) (bool, error) {
	inserted := false
	err := r.db.WithinTransaction(ctx, func(ctx context.Context) error {
		var org dbschema.Organization
		if err := r.conn(ctx).WithContext(ctx).Clauses(clause.Locking{Strength: "SHARE"}).First(&org, member.OrganizationID).Error; err != nil {
			return err
		}
		if org.EtoD().IsArchived() || organization.IsPersonalOrg(org.EtoD()) {
			return nil
		}
		// The domain must still be verified with auto-join on. FOR SHARE holds
		// it against a concurrent unverify, auto-join switch-off or removal
		// until this membership commits.
		var allowed int64
		if err := r.conn(ctx).WithContext(ctx).Raw(`SELECT count(*) FROM (SELECT 1 FROM organization_domains
			WHERE organization_id = ? AND domain = ? AND status = 'verified' AND auto_join FOR SHARE) held`,
			org.ID, emailDomain(email)).Scan(&allowed).Error; err != nil {
			return err
		}
		if allowed == 0 {
			return nil
		}
		row := dbschema.OrganizationMemberDtoE(member)
		result := r.conn(ctx).WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "organization_id"}, {Name: "user_id"}}, DoNothing: true}).Create(row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		inserted = true
		return publish(ctx)
	})
	if err != nil {
		return false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to enroll organization member", "5f2cb06f-5818-47e1-9cf0-1b71a503ac44")
	}
	return inserted, nil
}

// emailDomain returns the lower-cased domain of a single-'@' address, or "".
func emailDomain(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return ""
	}
	return domain
}
