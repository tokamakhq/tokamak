package organizationrepo

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/orgdomain"
)

var _ orgdomain.Store = (*PostgresRepository)(nil)
var _ orgdomain.OrganizationReader = (*PostgresRepository)(nil)

// organizationDomainRow maps organization_domains.
type organizationDomainRow struct {
	ID                 uint       `gorm:"column:id;primaryKey"`
	PublicID           string     `gorm:"column:public_id"`
	OrganizationID     uint       `gorm:"column:organization_id"`
	Domain             string     `gorm:"column:domain"`
	Status             string     `gorm:"column:status"`
	VerificationMethod string     `gorm:"column:verification_method"`
	VerificationToken  string     `gorm:"column:verification_token"`
	AutoJoin           bool       `gorm:"column:auto_join"`
	CreatedByUserID    *uint      `gorm:"column:created_by_user_id"`
	VerifiedAt         *time.Time `gorm:"column:verified_at"`
	LastCheckedAt      *time.Time `gorm:"column:last_checked_at"`
	LastCheckError     *string    `gorm:"column:last_check_error"`
	FailingSince       *time.Time `gorm:"column:failing_since"`
	CreatedAt          time.Time  `gorm:"column:created_at;autoCreateTime"`
	UpdatedAt          time.Time  `gorm:"column:updated_at;autoUpdateTime"`
}

func (organizationDomainRow) TableName() string { return "organization_domains" }

func (r organizationDomainRow) toDomain() orgdomain.Domain {
	d := orgdomain.Domain{
		ID: r.ID, PublicID: r.PublicID, OrganizationID: r.OrganizationID, Domain: r.Domain,
		Status: r.Status, Method: r.VerificationMethod, Token: r.VerificationToken, AutoJoin: r.AutoJoin,
		CreatedByUserID: r.CreatedByUserID, VerifiedAt: r.VerifiedAt, LastCheckedAt: r.LastCheckedAt,
		FailingSince: r.FailingSince, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	if r.LastCheckError != nil {
		d.LastCheckError = *r.LastCheckError
	}
	return d
}

const (
	domainOrgUniqueIndex      = "organization_domains_org_domain_uq"
	domainVerifiedUniqueIndex = "organization_domains_verified_domain_uq"
)

func uniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505" && pgErr.ConstraintName == constraint
	}
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return string(pqErr.Code) == "23505" && pqErr.Constraint == constraint
	}
	return false
}

func domainRepoError(ctx context.Context, err error, msg, id string) error {
	return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, msg, id)
}

func (r *PostgresRepository) ListDomains(ctx context.Context, organizationID uint) ([]orgdomain.Domain, error) {
	var rows []organizationDomainRow
	if err := r.conn(ctx).WithContext(ctx).
		Where("organization_id = ?", organizationID).
		Order("status = 'verified' DESC, domain ASC").
		Find(&rows).Error; err != nil {
		return nil, domainRepoError(ctx, err, "failed to list organization domains", "0d1c3f8a-6e52-4c4b-9d7e-21a8f3b6c901")
	}
	out := make([]orgdomain.Domain, len(rows))
	for i := range rows {
		out[i] = rows[i].toDomain()
	}
	return out, nil
}

func (r *PostgresRepository) GetDomain(ctx context.Context, organizationID uint, publicID string) (*orgdomain.Domain, error) {
	var row organizationDomainRow
	err := r.conn(ctx).WithContext(ctx).
		Where("organization_id = ? AND public_id = ?", organizationID, publicID).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, orgdomain.ErrNotFound
	}
	if err != nil {
		return nil, domainRepoError(ctx, err, "failed to get organization domain", "5b0e7d24-93c1-4f0a-8e3b-6c2d9a1f7e45")
	}
	d := row.toDomain()
	return &d, nil
}

func (r *PostgresRepository) CreateDomain(ctx context.Context, d *orgdomain.Domain) error {
	row := organizationDomainRow{
		PublicID: d.PublicID, OrganizationID: d.OrganizationID, Domain: d.Domain, Status: d.Status,
		VerificationMethod: d.Method, VerificationToken: d.Token, AutoJoin: d.AutoJoin,
		CreatedByUserID: d.CreatedByUserID, VerifiedAt: d.VerifiedAt,
	}
	if err := r.conn(ctx).WithContext(ctx).Create(&row).Error; err != nil {
		if uniqueViolationOn(err, domainOrgUniqueIndex) {
			return orgdomain.ErrExists
		}
		if uniqueViolationOn(err, domainVerifiedUniqueIndex) {
			return orgdomain.ErrClaimed
		}
		return domainRepoError(ctx, err, "failed to create organization domain", "c7a51e93-2d4f-4b86-a0e9-3f15b8d2c674")
	}
	*d = row.toDomain()
	return nil
}

func (r *PostgresRepository) DomainVerifiedElsewhere(ctx context.Context, domain string, organizationID uint) (bool, error) {
	var count int64
	if err := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).
		Where("domain = ? AND status = 'verified' AND organization_id <> ?", domain, organizationID).
		Count(&count).Error; err != nil {
		return false, domainRepoError(ctx, err, "failed to check domain ownership", "9f3b2c71-0a8e-4d65-b4f2-7e1c6d9a3b08")
	}
	return count > 0, nil
}

func (r *PostgresRepository) MarkDomainVerified(ctx context.Context, id uint, method string, at time.Time) error {
	err := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).Where("id = ?", id).
		Updates(map[string]any{
			"status": orgdomain.StatusVerified, "verification_method": method, "verified_at": at,
			"last_checked_at": at, "last_check_error": nil, "failing_since": nil, "updated_at": gorm.Expr("NOW()"),
		}).Error
	if uniqueViolationOn(err, domainVerifiedUniqueIndex) {
		return orgdomain.ErrClaimed
	}
	if err != nil {
		return domainRepoError(ctx, err, "failed to verify organization domain", "2e8d4a96-7c13-4f5b-9a0d-81b6e3c5f427")
	}
	return nil
}

// observedCheck matches a row whose last_checked_at is still observed.
func observedCheck(q *gorm.DB, observed *time.Time) *gorm.DB {
	if observed == nil {
		return q.Where("last_checked_at IS NULL")
	}
	return q.Where("last_checked_at = ?", *observed)
}

func (r *PostgresRepository) RecordDomainCheck(ctx context.Context, id uint, observed *time.Time, at time.Time, checkErr string, failingSince *time.Time) (bool, error) {
	var errValue any
	if checkErr != "" {
		errValue = checkErr
	}
	result := observedCheck(r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).Where("id = ?", id), observed).
		Updates(map[string]any{
			"last_checked_at": at, "last_check_error": errValue, "failing_since": failingSince, "updated_at": gorm.Expr("NOW()"),
		})
	if result.Error != nil {
		return false, domainRepoError(ctx, result.Error, "failed to record domain check", "6a4f1d38-b2e7-4c09-8d5a-3f7e2b9c0164")
	}
	return result.RowsAffected > 0, nil
}

func (r *PostgresRepository) UnverifyDomain(ctx context.Context, id uint, observed *time.Time, at time.Time, reason string) (bool, error) {
	result := observedCheck(r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).Where("id = ? AND status = 'verified'", id), observed).
		Updates(map[string]any{
			"status": orgdomain.StatusPending, "verification_method": orgdomain.MethodDNSTXT, "auto_join": false,
			"verified_at": nil, "last_checked_at": at, "last_check_error": reason, "failing_since": nil,
			"updated_at": gorm.Expr("NOW()"),
		})
	if result.Error != nil {
		return false, domainRepoError(ctx, result.Error, "failed to unverify organization domain", "d5c2e0b7-41a9-4f83-b6e1-0a9f7c3d8e52")
	}
	return result.RowsAffected > 0, nil
}

func (r *PostgresRepository) SetDomainAutoJoin(ctx context.Context, id uint, autoJoin bool) error {
	q := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).Where("id = ?", id)
	if autoJoin {
		q = q.Where("status = 'verified'")
	}
	result := q.Updates(map[string]any{"auto_join": autoJoin, "updated_at": gorm.Expr("NOW()")})
	if result.Error != nil {
		return domainRepoError(ctx, result.Error, "failed to update domain auto-join", "84b7e3a1-5f26-4d90-a2c8-e1d0b6f9a375")
	}
	if result.RowsAffected == 0 {
		return orgdomain.ErrNotVerified
	}
	return nil
}

func (r *PostgresRepository) DeleteDomain(ctx context.Context, id uint) error {
	if err := r.conn(ctx).WithContext(ctx).Delete(&organizationDomainRow{}, id).Error; err != nil {
		return domainRepoError(ctx, err, "failed to delete organization domain", "f1e9a6c4-03b8-4d27-9e5f-b8c2d7a04e13")
	}
	return nil
}

func (r *PostgresRepository) ListDomainsDueForRecheck(ctx context.Context, checkedBefore time.Time, limit int) ([]orgdomain.Domain, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows []organizationDomainRow
	if err := r.conn(ctx).WithContext(ctx).
		Where("status = 'verified' AND verification_method = ? AND (last_checked_at IS NULL OR last_checked_at < ?)", orgdomain.MethodDNSTXT, checkedBefore).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "last_checked_at"}}).
		Limit(limit).Find(&rows).Error; err != nil {
		return nil, domainRepoError(ctx, err, "failed to list domains due for recheck", "3c8a5e17-9d42-4b6f-a1e0-7f2d4c9b8a63")
	}
	out := make([]orgdomain.Domain, len(rows))
	for i := range rows {
		out[i] = rows[i].toDomain()
	}
	return out, nil
}

func (r *PostgresRepository) DomainClaimEligible(ctx context.Context, organizationID uint) (bool, error) {
	var count int64
	if err := r.conn(ctx).WithContext(ctx).Table("organizations").
		Where("id = ? AND archived_at IS NULL AND is_personal = false", organizationID).
		Count(&count).Error; err != nil {
		return false, domainRepoError(ctx, err, "failed to read organization", "b9d0f2a8-6e31-4c75-8a4b-2d1e9f7c6053")
	}
	return count > 0, nil
}

// ListAutoJoinDomains returns the organization's verified domains with
// auto-join on — the only domains enrollment honours.
func (r *PostgresRepository) ListAutoJoinDomains(ctx context.Context, organizationID uint) ([]string, error) {
	var domains []string
	if err := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).
		Where("organization_id = ? AND status = 'verified' AND auto_join", organizationID).
		Order("domain ASC").Pluck("domain", &domains).Error; err != nil {
		return nil, domainRepoError(ctx, err, "failed to list auto-join domains", "7e2b9c40-d5a1-4f86-b3e7-0c4f8a1d2e96")
	}
	return domains, nil
}

// SetAutoJoinDomains makes auto-join on exactly for the listed domains among
// the organization's verified ones. A listed domain that is not verified for
// this organization is returned and nothing is changed.
func (r *PostgresRepository) SetAutoJoinDomains(ctx context.Context, organizationID uint, domains []string) ([]string, error) {
	var notVerified []string
	err := r.db.WithinTransaction(ctx, func(ctx context.Context) error {
		var verified []string
		if err := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).
			Where("organization_id = ? AND status = 'verified'", organizationID).
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Pluck("domain", &verified).Error; err != nil {
			return err
		}
		known := make(map[string]bool, len(verified))
		for _, d := range verified {
			known[d] = true
		}
		for _, d := range domains {
			if !known[d] {
				notVerified = append(notVerified, d)
			}
		}
		if len(notVerified) > 0 {
			return nil
		}
		q := r.conn(ctx).WithContext(ctx).Model(&organizationDomainRow{}).Where("organization_id = ? AND status = 'verified'", organizationID)
		if len(domains) == 0 {
			return q.Updates(map[string]any{"auto_join": false, "updated_at": gorm.Expr("NOW()")}).Error
		}
		return q.Updates(map[string]any{"auto_join": gorm.Expr("domain IN ?", domains), "updated_at": gorm.Expr("NOW()")}).Error
	})
	if err != nil {
		return nil, domainRepoError(ctx, err, "failed to update auto-join domains", "a03d7f58-2c9e-4b14-8f6a-d9e1b5c7a204")
	}
	return notVerified, nil
}

// domainLockNamespace is the first key of the per-organization advisory lock
// (pg_advisory_xact_lock(namespace, organization id)).
const domainLockNamespace = 47147

// WithOrganizationDomainLock runs fn in a transaction holding the
// organization's domain lock until it commits or rolls back.
func (r *PostgresRepository) WithOrganizationDomainLock(ctx context.Context, organizationID uint, fn func(ctx context.Context) error) error {
	return r.db.WithinTransaction(ctx, func(ctx context.Context) error {
		if err := r.conn(ctx).WithContext(ctx).Exec("SELECT pg_advisory_xact_lock(?, ?)", domainLockNamespace, int64(organizationID)).Error; err != nil { //nolint:gosec // G115: database IDs are positive identity values far below 2^63
			return domainRepoError(ctx, err, "failed to lock organization domains", "e4b81f27-3a6c-4d95-9b02-7c5f1e8d3a46")
		}
		return fn(ctx)
	})
}
