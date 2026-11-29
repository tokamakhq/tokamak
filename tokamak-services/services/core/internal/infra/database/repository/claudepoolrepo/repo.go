// Package claudepoolrepo persists domain/claudepool on PostgreSQL. The tables
// (claude_pool_org_settings, claude_pool_credentials) and the two token_usage
// columns it reads are created by the schema; nothing here is
// auto-migrated.
package claudepoolrepo

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/claudepool"
)

// PostgresRepository implements claudepool.Repository.
type PostgresRepository struct {
	db *gorm.DB
}

// NewPostgresRepository wires the repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

var _ claudepool.Repository = (*PostgresRepository)(nil)

type settingsRow struct {
	OrganizationID  uint      `gorm:"column:organization_id;primaryKey"`
	Enabled         bool      `gorm:"column:enabled"`
	CredentialOrder string    `gorm:"column:credential_order"`
	UpdatedBy       *uint     `gorm:"column:updated_by"`
	UpdatedAt       time.Time `gorm:"column:updated_at"`
}

func (settingsRow) TableName() string { return "claude_pool_org_settings" }

type credentialRow struct {
	ID                 int64      `gorm:"column:id;primaryKey"`
	OrganizationID     uint       `gorm:"column:organization_id"`
	UserID             *uint      `gorm:"column:user_id"`
	Shared             bool       `gorm:"column:shared"`
	CreatedBy          uint       `gorm:"column:created_by"`
	ProviderKind       string     `gorm:"column:provider_kind"`
	TokenType          string     `gorm:"column:token_type"`
	Ciphertext         string     `gorm:"column:ciphertext"`
	KeyID              string     `gorm:"column:key_id"`
	TokenHint          *string    `gorm:"column:token_hint"`
	AccountFingerprint *string    `gorm:"column:account_fingerprint"`
	Alias              *string    `gorm:"column:alias"`
	Status             string     `gorm:"column:status"`
	RateLimitedUntil   *time.Time `gorm:"column:rate_limited_until"`
	Util5h             *float64   `gorm:"column:util_5h"`
	Util7d             *float64   `gorm:"column:util_7d"`
	UtilResetAt        *time.Time `gorm:"column:util_reset_at"`
	LastUsedAt         *time.Time `gorm:"column:last_used_at"`
	CreatedAt          time.Time  `gorm:"column:created_at"`
	UpdatedAt          time.Time  `gorm:"column:updated_at"`
	RevokedAt          *time.Time `gorm:"column:revoked_at"`
}

func (credentialRow) TableName() string { return "claude_pool_credentials" }

func (r credentialRow) toDomain() claudepool.Credential {
	c := claudepool.Credential{
		ID:               r.ID,
		OrganizationID:   r.OrganizationID,
		UserID:           r.UserID,
		Shared:           r.Shared,
		CreatedBy:        r.CreatedBy,
		ProviderKind:     r.ProviderKind,
		TokenType:        r.TokenType,
		Ciphertext:       r.Ciphertext,
		KeyID:            r.KeyID,
		Status:           r.Status,
		RateLimitedUntil: r.RateLimitedUntil,
		Util5h:           r.Util5h,
		Util7d:           r.Util7d,
		UtilResetAt:      r.UtilResetAt,
		LastUsedAt:       r.LastUsedAt,
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
		RevokedAt:        r.RevokedAt,
	}
	if r.TokenHint != nil {
		c.TokenHint = *r.TokenHint
	}
	if r.AccountFingerprint != nil {
		c.AccountFingerprint = *r.AccountFingerprint
	}
	if r.Alias != nil {
		c.Alias = *r.Alias
	}
	return c
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetOrgSettings implements claudepool.Repository.
func (r *PostgresRepository) GetOrgSettings(ctx context.Context, orgID uint) (*claudepool.OrgSettings, error) {
	var row settingsRow
	err := r.db.WithContext(ctx).Where("organization_id = ?", orgID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to read claude pool settings", "a1f0c2d3-4b5e-4f60-8a71-9c2d3e4f5a61")
	}
	return &claudepool.OrgSettings{
		OrganizationID:  row.OrganizationID,
		Enabled:         row.Enabled,
		CredentialOrder: claudepool.CredentialOrder(row.CredentialOrder),
		UpdatedBy:       row.UpdatedBy,
		UpdatedAt:       row.UpdatedAt,
	}, nil
}

// UpsertOrgSettings implements claudepool.Repository.
func (r *PostgresRepository) UpsertOrgSettings(ctx context.Context, s *claudepool.OrgSettings) error {
	err := r.db.WithContext(ctx).Exec(`
INSERT INTO claude_pool_org_settings (organization_id, enabled, credential_order, updated_by, updated_at)
VALUES (?, ?, ?, ?, NOW())
ON CONFLICT (organization_id) DO UPDATE SET
    enabled = EXCLUDED.enabled,
    credential_order = EXCLUDED.credential_order,
    updated_by = EXCLUDED.updated_by,
    updated_at = NOW()`,
		s.OrganizationID, s.Enabled, string(s.CredentialOrder), s.UpdatedBy).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to write claude pool settings", "b2e1d3c4-5a6f-4071-9b82-0d3e4f5a6b72")
	}
	return nil
}

// ListCredentials implements claudepool.Repository.
func (r *PostgresRepository) ListCredentials(ctx context.Context, orgID uint) ([]claudepool.Credential, error) {
	var rows []credentialRow
	if err := r.db.WithContext(ctx).
		Where("organization_id = ? AND status <> ?", orgID, claudepool.StatusRevoked).
		Order("created_at DESC, id DESC").
		Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list claude pool credentials", "c3f2e4d5-6b70-4182-8c93-1e4f5a6b7c83")
	}
	out := make([]claudepool.Credential, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

// ListSelectable implements claudepool.Repository: active rows, the caller's
// own first, then least recently used.
func (r *PostgresRepository) ListSelectable(ctx context.Context, orgID uint, userID uint) ([]claudepool.Credential, error) {
	var rows []credentialRow
	if err := r.db.WithContext(ctx).
		Where("organization_id = ? AND status = ? AND (shared = TRUE OR user_id = ?)", orgID, claudepool.StatusActive, userID).
		Order(gorm.Expr("CASE WHEN user_id = ? THEN 0 ELSE 1 END, last_used_at ASC NULLS FIRST, id ASC", userID)).
		Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list selectable claude pool credentials", "d4a3f5e6-7c81-4293-9da4-2f5a6b7c8d94")
	}
	out := make([]claudepool.Credential, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

// GetCredential implements claudepool.Repository.
func (r *PostgresRepository) GetCredential(ctx context.Context, orgID uint, id int64) (*claudepool.Credential, error) {
	var row credentialRow
	err := r.db.WithContext(ctx).Where("organization_id = ? AND id = ?", orgID, id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to read claude pool credential", "e5b4a6f7-8d92-43a4-8eb5-3a6b7c8d9ea5")
	}
	c := row.toDomain()
	return &c, nil
}

// CreateCredential implements claudepool.Repository.
func (r *PostgresRepository) CreateCredential(ctx context.Context, c *claudepool.Credential) error {
	row := credentialRow{
		OrganizationID:     c.OrganizationID,
		UserID:             c.UserID,
		CreatedBy:          c.CreatedBy,
		Shared:             c.Shared,
		ProviderKind:       c.ProviderKind,
		TokenType:          c.TokenType,
		Ciphertext:         c.Ciphertext,
		KeyID:              c.KeyID,
		TokenHint:          nullable(c.TokenHint),
		AccountFingerprint: nullable(c.AccountFingerprint),
		Alias:              nullable(c.Alias),
		Status:             c.Status,
		CreatedAt:          c.CreatedAt,
		UpdatedAt:          c.UpdatedAt,
	}
	if row.ProviderKind == "" {
		row.ProviderKind = "anthropic"
	}
	if err := r.db.WithContext(ctx).Create(&row).Error; err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to store claude pool credential", "f6c5b7a8-9ea3-44b5-9fc6-4b7c8d9eafb6")
	}
	c.ID = row.ID
	return nil
}

// SetStatus implements claudepool.Repository.
func (r *PostgresRepository) SetStatus(ctx context.Context, orgID uint, id int64, status string) error {
	updates := map[string]any{"status": status, "updated_at": gorm.Expr("NOW()")}
	if status == claudepool.StatusRevoked {
		updates["revoked_at"] = gorm.Expr("NOW()")
	}
	// The terminal guard is in the statement: a resume that raced a revoke
	// matches zero rows instead of resurrecting the credential.
	res := r.db.WithContext(ctx).Model(&credentialRow{}).
		Where("organization_id = ? AND id = ? AND status <> ?", orgID, id, claudepool.StatusRevoked).
		Updates(updates)
	if res.Error != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to update claude pool credential status", "07d6c8b9-afb4-45c6-8ad7-5c8d9eafb0c7")
	}
	if res.RowsAffected == 0 {
		return claudepool.ErrCredentialGone
	}
	return nil
}

// MarkRateLimited implements claudepool.Repository: the row and every active
// sibling on the same account fingerprint.
func (r *PostgresRepository) MarkRateLimited(ctx context.Context, id int64, until time.Time) error {
	err := r.db.WithContext(ctx).Exec(`
UPDATE claude_pool_credentials c
   SET rate_limited_until = GREATEST(rate_limited_until, ?), updated_at = NOW()
 WHERE c.id = ?
    OR (c.status = 'active'
        AND c.account_fingerprint IS NOT NULL
        AND c.account_fingerprint = (SELECT account_fingerprint FROM claude_pool_credentials WHERE id = ?))`,
		until, id, id).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to mark claude pool credential rate-limited", "29f8eadb-c1d6-47e8-8cf9-7eafb0c1d2e9")
	}
	return nil
}

// MarkInvalid implements claudepool.Repository.
func (r *PostgresRepository) MarkInvalid(ctx context.Context, id int64) error {
	err := r.db.WithContext(ctx).Model(&credentialRow{}).
		Where("id = ? AND status IN ?", id, []string{claudepool.StatusActive, claudepool.StatusPaused}).
		Updates(map[string]any{"status": claudepool.StatusInvalid, "updated_at": gorm.Expr("NOW()")}).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to mark claude pool credential invalid", "3a09fbec-d2e7-48f9-9d0a-8fb0c1d2e3fa")
	}
	return nil
}

// RecordUse implements claudepool.Repository.
func (r *PostgresRepository) RecordUse(ctx context.Context, id int64, obs claudepool.Observation, at time.Time) error {
	updates := map[string]any{"last_used_at": at, "updated_at": gorm.Expr("NOW()")}
	if obs.Util5h != nil {
		updates["util_5h"] = *obs.Util5h
	}
	if obs.Util7d != nil {
		updates["util_7d"] = *obs.Util7d
	}
	if obs.UtilResetAt != nil {
		updates["util_reset_at"] = *obs.UtilResetAt
	}
	err := r.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ?", id).Updates(updates).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to record claude pool credential use", "4b1a0cfd-e3f8-490a-8e1b-90c1d2e3f40b")
	}
	return nil
}

// ListForRekey implements claudepool.Repository.
func (r *PostgresRepository) ListForRekey(ctx context.Context, currentKeyID string, decryptable []string, limit int) ([]claudepool.Credential, error) {
	if limit <= 0 {
		limit = 100
	}
	if len(decryptable) == 0 {
		return nil, nil
	}
	var rows []credentialRow
	if err := r.db.WithContext(ctx).
		Where("key_id <> ? AND key_id IN ? AND status NOT IN ?", currentKeyID, decryptable, []string{claudepool.StatusRevoked, claudepool.StatusInvalid}).
		Order("id ASC").Limit(limit).
		Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list claude pool credentials for rekey", "5c2b1d0e-f409-4a1b-9f2c-a1d2e3f4051c")
	}
	out := make([]claudepool.Credential, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.toDomain())
	}
	return out, nil
}

// UpdateCiphertext implements claudepool.Repository.
func (r *PostgresRepository) UpdateCiphertext(ctx context.Context, id int64, ciphertext, keyID string) error {
	err := r.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ?", id).
		Updates(map[string]any{"ciphertext": ciphertext, "key_id": keyID, "updated_at": gorm.Expr("NOW()")}).Error
	if err != nil {
		return platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to rekey claude pool credential", "6d3c2e1f-051a-4b2c-8a3d-b2e3f405162d")
	}
	return nil
}

// PooledUsageSince implements claudepool.Repository against token_usage.
func (r *PostgresRepository) PooledUsageSince(ctx context.Context, orgID uint, since time.Time) (claudepool.UsageSummary, map[int64]claudepool.UsageSummary, error) {
	type agg struct {
		PoolCredentialID *int64          `gorm:"column:pool_credential_id"`
		Requests         int64           `gorm:"column:requests"`
		Tokens           int64           `gorm:"column:tokens"`
		Cost             decimal.Decimal `gorm:"column:cost"`
	}
	var rows []agg
	err := r.db.WithContext(ctx).Raw(`
SELECT pool_credential_id,
       COUNT(*)                                   AS requests,
       COALESCE(SUM(total_tokens), 0)             AS tokens,
       COALESCE(SUM(estimated_cost_usd), 0)       AS cost
  FROM token_usage
 WHERE organization_id = ?
   AND created_at >= ?
   AND credential_source = 'pool'
 GROUP BY pool_credential_id`, int64(orgID), since).Scan(&rows).Error //nolint:gosec // G115: database IDs are positive identity values far below 2^63
	if err != nil {
		return claudepool.UsageSummary{}, nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to aggregate pooled usage", "7e4d3f20-162b-4c3d-9b4e-c3f40516273e")
	}
	total := claudepool.UsageSummary{CostUSD: "0"}
	totalCost := decimal.Zero
	per := make(map[int64]claudepool.UsageSummary, len(rows))
	for _, a := range rows {
		total.Requests += a.Requests
		total.Tokens += a.Tokens
		totalCost = totalCost.Add(a.Cost)
		if a.PoolCredentialID != nil {
			per[*a.PoolCredentialID] = claudepool.UsageSummary{
				Requests: a.Requests,
				Tokens:   a.Tokens,
				CostUSD:  a.Cost.String(),
			}
		}
	}
	total.CostUSD = totalCost.String()
	return total, per, nil
}
