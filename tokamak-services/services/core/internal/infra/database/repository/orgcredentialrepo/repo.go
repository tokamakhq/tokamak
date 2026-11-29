// Package orgcredentialrepo persists domain/orgcredential on PostgreSQL. The
// tables and the two token_usage columns it reads are created by migration
// the schema; nothing here is auto-migrated.
package orgcredentialrepo

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/domain/orgcredential"
)

// PostgresRepository implements orgcredential.Repository.
type PostgresRepository struct {
	db *gorm.DB
}

// NewPostgresRepository wires the repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

var _ orgcredential.Repository = (*PostgresRepository)(nil)

type credentialRow struct {
	ID                 int64      `gorm:"column:id;primaryKey"`
	PublicID           string     `gorm:"column:public_id"`
	OrganizationID     uint       `gorm:"column:organization_id"`
	Kind               string     `gorm:"column:kind"`
	Alias              string     `gorm:"column:alias"`
	Ciphertext         string     `gorm:"column:ciphertext"`
	KeyID              string     `gorm:"column:key_id"`
	SecretHint         string     `gorm:"column:secret_hint"`
	AccountFingerprint string     `gorm:"column:account_fingerprint"`
	AccountLabel       *string    `gorm:"column:account_label"`
	Status             string     `gorm:"column:status"`
	InvalidReason      *string    `gorm:"column:invalid_reason"`
	LastErrorCode      *string    `gorm:"column:last_error_code"`
	LastErrorAt        *time.Time `gorm:"column:last_error_at"`
	LastUsedAt         *time.Time `gorm:"column:last_used_at"`
	Pinned             bool       `gorm:"column:pinned"`
	SortOrder          int        `gorm:"column:sort_order"`
	TemplateVersion    *string    `gorm:"column:template_version"`
	CreatedBy          *uint      `gorm:"column:created_by"`
	UpdatedBy          *uint      `gorm:"column:updated_by"`
	CreatedAt          time.Time  `gorm:"column:created_at"`
	UpdatedAt          time.Time  `gorm:"column:updated_at"`
	DeletedAt          *time.Time `gorm:"column:deleted_at"`
}

func (credentialRow) TableName() string { return "org_provider_credentials" }

func (r credentialRow) toDomain() orgcredential.Credential {
	return orgcredential.Credential{
		ID: r.ID, PublicID: r.PublicID, OrganizationID: r.OrganizationID, Kind: r.Kind, Alias: r.Alias,
		Ciphertext: r.Ciphertext, KeyID: r.KeyID, SecretHint: r.SecretHint, AccountFingerprint: r.AccountFingerprint,
		AccountLabel: r.AccountLabel, Status: r.Status, InvalidReason: r.InvalidReason, LastErrorCode: r.LastErrorCode,
		LastErrorAt: r.LastErrorAt, LastUsedAt: r.LastUsedAt, Pinned: r.Pinned, SortOrder: r.SortOrder,
		TemplateVersion: r.TemplateVersion, CreatedBy: r.CreatedBy, UpdatedBy: r.UpdatedBy,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

type modelRow struct {
	ID              int64      `gorm:"column:id;primaryKey"`
	CredentialID    int64      `gorm:"column:credential_id"`
	OrganizationID  uint       `gorm:"column:organization_id"`
	ModelPublicID   string     `gorm:"column:model_public_id"`
	UpstreamModelID string     `gorm:"column:upstream_model_id"`
	Enabled         bool       `gorm:"column:enabled"`
	Access          string     `gorm:"column:access"`
	AccessDetail    *string    `gorm:"column:access_detail"`
	VerifiedAt      *time.Time `gorm:"column:verified_at"`
	CreatedAt       time.Time  `gorm:"column:created_at"`
	UpdatedAt       time.Time  `gorm:"column:updated_at"`
}

func (modelRow) TableName() string { return "org_credential_models" }

func (r modelRow) toDomain() orgcredential.Model {
	return orgcredential.Model{ID: r.ID, CredentialID: r.CredentialID, OrganizationID: r.OrganizationID,
		ModelPublicID: r.ModelPublicID, UpstreamModelID: r.UpstreamModelID, Enabled: r.Enabled,
		Access: r.Access, AccessDetail: r.AccessDetail, VerifiedAt: r.VerifiedAt}
}

func modelRowOf(credentialID int64, orgID uint, m orgcredential.Model, now time.Time) modelRow {
	return modelRow{CredentialID: credentialID, OrganizationID: orgID, ModelPublicID: m.ModelPublicID,
		UpstreamModelID: m.UpstreamModelID, Enabled: m.Enabled, Access: m.Access, AccessDetail: m.AccessDetail,
		VerifiedAt: m.VerifiedAt, CreatedAt: now, UpdatedAt: now}
}

// ── Credentials ─────────────────────────────────────────────────────────────

func (p *PostgresRepository) ListCredentials(ctx context.Context, orgID uint) ([]orgcredential.Credential, error) {
	var rows []credentialRow
	if err := p.db.WithContext(ctx).Where("organization_id = ? AND deleted_at IS NULL", orgID).
		Order("sort_order, id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.Credential, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

func (p *PostgresRepository) GetCredential(ctx context.Context, orgID uint, publicID string) (*orgcredential.Credential, error) {
	var row credentialRow
	err := p.db.WithContext(ctx).Where("organization_id = ? AND public_id = ? AND deleted_at IS NULL", orgID, publicID).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c := row.toDomain()
	return &c, nil
}

func (p *PostgresRepository) CreateCredential(ctx context.Context, c *orgcredential.Credential, models []orgcredential.Model) error {
	now := time.Now()
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := credentialRow{
			PublicID: c.PublicID, OrganizationID: c.OrganizationID, Kind: c.Kind, Alias: c.Alias,
			Ciphertext: c.Ciphertext, KeyID: c.KeyID, SecretHint: c.SecretHint, AccountFingerprint: c.AccountFingerprint,
			AccountLabel: c.AccountLabel, Status: c.Status, Pinned: c.Pinned, SortOrder: c.SortOrder,
			TemplateVersion: c.TemplateVersion, CreatedBy: c.CreatedBy, UpdatedBy: c.UpdatedBy,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		c.ID, c.CreatedAt, c.UpdatedAt = row.ID, now, now
		if len(models) == 0 {
			return nil
		}
		rows := make([]modelRow, 0, len(models))
		for _, m := range models {
			rows = append(rows, modelRowOf(row.ID, c.OrganizationID, m, now))
		}
		return tx.Create(&rows).Error
	})
}

func (p *PostgresRepository) UpdateCredential(ctx context.Context, c *orgcredential.Credential) error {
	return p.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ? AND deleted_at IS NULL", c.ID).
		Updates(map[string]any{
			"alias": c.Alias, "ciphertext": c.Ciphertext, "key_id": c.KeyID, "secret_hint": c.SecretHint,
			"account_fingerprint": c.AccountFingerprint, "account_label": c.AccountLabel, "status": c.Status,
			"invalid_reason": c.InvalidReason, "last_error_code": c.LastErrorCode, "last_error_at": c.LastErrorAt,
			"pinned": c.Pinned, "sort_order": c.SortOrder, "updated_by": c.UpdatedBy, "updated_at": time.Now(),
		}).Error
}

func (p *PostgresRepository) SoftDeleteCredential(ctx context.Context, orgID uint, id int64) error {
	return p.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ? AND organization_id = ?", id, orgID).
		// The row stays for usage history; the secret does not.
		Updates(map[string]any{"deleted_at": time.Now(), "status": orgcredential.StatusDisabled, "ciphertext": "", "updated_at": time.Now()}).Error
}

func (p *PostgresRepository) ListForRekey(ctx context.Context, current string, decryptable []string, limit int) ([]orgcredential.Credential, error) {
	if len(decryptable) == 0 || limit <= 0 {
		return nil, nil
	}
	var rows []credentialRow
	if err := p.db.WithContext(ctx).
		Where("deleted_at IS NULL AND ciphertext <> '' AND key_id <> ? AND key_id IN ?", current, decryptable).
		Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.Credential, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

func (p *PostgresRepository) UpdateCiphertext(ctx context.Context, id int64, ciphertext, keyID string) error {
	return p.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ? AND deleted_at IS NULL", id).
		Updates(map[string]any{"ciphertext": ciphertext, "key_id": keyID, "updated_at": time.Now()}).Error
}

func (p *PostgresRepository) ActiveCredentialsAfter(ctx context.Context, afterID int64, limit int) ([]orgcredential.Credential, error) {
	var rows []credentialRow
	if err := p.db.WithContext(ctx).
		Where("id > ? AND status = ? AND deleted_at IS NULL", afterID, orgcredential.StatusActive).
		Order("id").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.Credential, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

type budgetSplitRow struct {
	PolicyID    int64     `gorm:"column:policy_id"`
	WindowStart time.Time `gorm:"column:window_start"`
	WindowEnd   time.Time `gorm:"column:window_end"`
	Used        string    `gorm:"column:used"`
	OrgKey      string    `gorm:"column:org_key"`
}

// BudgetSplit reads each shared organization or team budget's current window
// and sums the key-served usage inside it, under the budget's own scope and
// provider/model filters. The window's used cost is the budget's own figure;
// the org-key share is at the internal price, as the budget counted it.
func (p *PostgresRepository) BudgetSplit(ctx context.Context, orgID uint) ([]orgcredential.BudgetSplitLine, error) {
	var rows []budgetSplitRow
	if err := p.db.WithContext(ctx).Raw(`SELECT w.policy_id, w.window_start, w.window_end, w.used_cost_usd::text AS used,
	       COALESCE((SELECT sum(t.estimated_cost_usd) FROM token_usage t
	                  WHERE t.organization_id = ? AND t.credential_source = 'org_key'
	                    AND t.created_at >= w.window_start AND t.created_at < w.window_end
	                    AND (pol.scope_kind <> 'team' OR t.team_id = pol.scope_id)
	                    AND (pol.provider IS NULL OR lower(t.provider) = lower(pol.provider))
	                    AND (pol.model IS NULL OR lower(t.model) = lower(pol.model))), 0)::text AS org_key
	  FROM usage_limit_policies pol
	  JOIN usage_limit_windows w ON w.policy_id = pol.id
	 WHERE pol.enabled AND pol.allocation = 'shared' AND NOT pol.exclude_org_key
	   AND ((pol.scope_kind = 'organization' AND pol.scope_id = ?) OR (pol.scope_kind = 'team' AND pol.organization_id = ?))
	   AND w.window_start <= now() AND w.window_end > now()`, orgID, orgID, orgID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.BudgetSplitLine, 0, len(rows))
	for _, r := range rows {
		out = append(out, orgcredential.BudgetSplitLine{PolicyID: r.PolicyID, WindowStart: r.WindowStart, WindowEnd: r.WindowEnd,
			UsedCostUSD: r.Used, OrgKeyCostUSD: r.OrgKey})
	}
	return out, nil
}

func (p *PostgresRepository) StrictOrganizations(ctx context.Context) ([]uint, error) {
	var ids []uint
	err := p.db.WithContext(ctx).Raw(`SELECT DISTINCT c.organization_id FROM org_provider_credentials c
	  JOIN organizations o ON o.id = c.organization_id
	  LEFT JOIN org_byok_settings s ON s.organization_id = c.organization_id
	 WHERE c.deleted_at IS NULL
	   AND COALESCE(o.enabled_features->>'byok', 'false') = 'true'
	   AND (c.pinned OR s.precedence = 'org_only' OR s.allow_fallback = false)`).Scan(&ids).Error
	return ids, err
}

func (p *PostgresRepository) PlatformRoutable(ctx context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	var found []string
	if err := p.db.WithContext(ctx).Raw(`SELECT DISTINCT pm.model_public_id FROM provider_models pm
	  JOIN providers p ON p.id = pm.provider_id
	 WHERE pm.model_public_id IN ? AND pm.active AND pm.deleted_at IS NULL AND p.active AND p.deleted_at IS NULL`, ids).
		Scan(&found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		out[id] = true
	}
	return out, nil
}

func (p *PostgresRepository) CountCredentials(ctx context.Context, orgID uint) (int64, error) {
	var n int64
	err := p.db.WithContext(ctx).Model(&credentialRow{}).
		Where("organization_id = ? AND deleted_at IS NULL", orgID).Count(&n).Error
	return n, err
}

// ── Mappings ────────────────────────────────────────────────────────────────

func (p *PostgresRepository) ListModels(ctx context.Context, credentialIDs []int64) ([]orgcredential.Model, error) {
	if len(credentialIDs) == 0 {
		return nil, nil
	}
	var rows []modelRow
	if err := p.db.WithContext(ctx).Where("credential_id IN ?", credentialIDs).
		Order("credential_id, model_public_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.Model, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

func (p *PostgresRepository) ReplaceModels(ctx context.Context, credentialID int64, orgID uint, models []orgcredential.Model) error {
	now := time.Now()
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("credential_id = ?", credentialID).Delete(&modelRow{}).Error; err != nil {
			return err
		}
		if len(models) == 0 {
			return nil
		}
		rows := make([]modelRow, 0, len(models))
		for _, m := range models {
			rows = append(rows, modelRowOf(credentialID, orgID, m, now))
		}
		return tx.Create(&rows).Error
	})
}

func (p *PostgresRepository) SetModelAccess(ctx context.Context, credentialID int64, modelPublicID, access, detail string) error {
	updates := map[string]any{"access": access, "access_detail": detail, "updated_at": time.Now()}
	if access == orgcredential.AccessVerified {
		updates["verified_at"] = time.Now()
		updates["access_detail"] = nil
	}
	if access == orgcredential.AccessDenied || access == orgcredential.AccessUnlisted {
		// A denied or vanished mapping stops serving; the owner re-enables it
		// once the provider account has the model.
		updates["enabled"] = false
	}
	return p.db.WithContext(ctx).Model(&modelRow{}).
		Where("credential_id = ? AND model_public_id = ?", credentialID, modelPublicID).Updates(updates).Error
}

type candidateRow struct {
	Cred             credentialRow `gorm:"embedded"`
	MID              int64         `gorm:"column:m_id"`
	MModelPublicID   string        `gorm:"column:m_model_public_id"`
	MUpstreamModelID string        `gorm:"column:m_upstream_model_id"`
	MEnabled         bool          `gorm:"column:m_enabled"`
	MAccess          string        `gorm:"column:m_access"`
	MAccessDetail    *string       `gorm:"column:m_access_detail"`
	MVerifiedAt      *time.Time    `gorm:"column:m_verified_at"`
}

func (r candidateRow) toDomain() orgcredential.RouteCandidate {
	return orgcredential.RouteCandidate{
		Credential: r.Cred.toDomain(),
		Model: orgcredential.Model{ID: r.MID, CredentialID: r.Cred.ID, OrganizationID: r.Cred.OrganizationID,
			ModelPublicID: r.MModelPublicID, UpstreamModelID: r.MUpstreamModelID, Enabled: r.MEnabled,
			Access: r.MAccess, AccessDetail: r.MAccessDetail, VerifiedAt: r.MVerifiedAt},
	}
}

const candidateSelect = `SELECT c.*, m.id AS m_id, m.model_public_id AS m_model_public_id,
       m.upstream_model_id AS m_upstream_model_id, m.enabled AS m_enabled, m.access AS m_access,
       m.access_detail AS m_access_detail, m.verified_at AS m_verified_at
  FROM org_credential_models m JOIN org_provider_credentials c ON c.id = m.credential_id
 WHERE m.organization_id = ? AND m.enabled AND c.deleted_at IS NULL`

func (p *PostgresRepository) RouteCandidates(ctx context.Context, orgID uint, modelPublicID string) ([]orgcredential.RouteCandidate, error) {
	var rows []candidateRow
	if err := p.db.WithContext(ctx).Raw(candidateSelect+
		` AND m.model_public_id = ? ORDER BY c.sort_order, c.id`, orgID, modelPublicID).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.RouteCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

func (p *PostgresRepository) OrgModels(ctx context.Context, orgID uint) ([]orgcredential.RouteCandidate, error) {
	var rows []candidateRow
	if err := p.db.WithContext(ctx).Raw(candidateSelect+` ORDER BY c.sort_order, c.id, m.model_public_id`, orgID).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.RouteCandidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

// ── Health ──────────────────────────────────────────────────────────────────

func (p *PostgresRepository) MarkInvalid(ctx context.Context, credentialID int64, code, reason string) (bool, error) {
	now := time.Now()
	res := p.db.WithContext(ctx).Model(&credentialRow{}).
		Where("id = ? AND status = ? AND deleted_at IS NULL", credentialID, orgcredential.StatusActive).
		Updates(map[string]any{"status": orgcredential.StatusInvalid, "invalid_reason": truncate(reason, 200),
			"last_error_code": truncate(code, 80), "last_error_at": now, "updated_at": now})
	return res.RowsAffected > 0, res.Error
}

func (p *PostgresRepository) RecordError(ctx context.Context, credentialID int64, code string) error {
	return p.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ?", credentialID).
		UpdateColumns(map[string]any{"last_error_code": truncate(code, 80), "last_error_at": time.Now()}).Error
}

// TouchUsed deliberately leaves updated_at alone: the secret cache is keyed on
// it, and a use is not a change to the row.
func (p *PostgresRepository) TouchUsed(ctx context.Context, credentialID int64, at time.Time) error {
	return p.db.WithContext(ctx).Model(&credentialRow{}).Where("id = ?", credentialID).
		UpdateColumn("last_used_at", at).Error
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ── Events ──────────────────────────────────────────────────────────────────

type eventRow struct {
	ID             int64     `gorm:"column:id;primaryKey"`
	CredentialID   int64     `gorm:"column:credential_id"`
	OrganizationID uint      `gorm:"column:organization_id"`
	Kind           string    `gorm:"column:kind"`
	Detail         string    `gorm:"column:detail"`
	ActorUserID    *uint     `gorm:"column:actor_user_id"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (eventRow) TableName() string { return "org_credential_events" }

func (p *PostgresRepository) AppendEvent(ctx context.Context, e orgcredential.Event) error {
	row := eventRow{CredentialID: e.CredentialID, OrganizationID: e.OrganizationID, Kind: e.Kind,
		Detail: truncate(e.Detail, 400), ActorUserID: e.ActorUserID, CreatedAt: e.CreatedAt}
	if row.CreatedAt.IsZero() {
		row.CreatedAt = time.Now()
	}
	return p.db.WithContext(ctx).Create(&row).Error
}

func (p *PostgresRepository) ListEvents(ctx context.Context, credentialID int64, limit int) ([]orgcredential.Event, error) {
	var rows []eventRow
	if err := p.db.WithContext(ctx).Where("credential_id = ?", credentialID).Order("created_at DESC, id DESC").
		Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, orgcredential.Event{CredentialID: r.CredentialID, OrganizationID: r.OrganizationID,
			Kind: r.Kind, Detail: r.Detail, ActorUserID: r.ActorUserID, CreatedAt: r.CreatedAt})
	}
	return out, nil
}

// ── Settings ────────────────────────────────────────────────────────────────

type settingsRow struct {
	OrganizationID uint      `gorm:"column:organization_id"`
	Precedence     string    `gorm:"column:precedence"`
	FeeBPS         int       `gorm:"column:fee_bps"`
	AllowFallback  bool      `gorm:"column:allow_fallback"`
	AllowedKinds   string    `gorm:"column:allowed_kinds"`
	UpdatedBy      *uint     `gorm:"column:updated_by"`
	UpdatedAt      time.Time `gorm:"column:updated_at"`
}

func (p *PostgresRepository) GetSettings(ctx context.Context, orgID uint) (orgcredential.Settings, error) {
	var rows []settingsRow
	if err := p.db.WithContext(ctx).Raw(`SELECT organization_id, precedence, fee_bps, allow_fallback,
	        array_to_string(allowed_kinds, ',') AS allowed_kinds, updated_by, updated_at
	   FROM org_byok_settings WHERE organization_id = ?`, orgID).Scan(&rows).Error; err != nil {
		return orgcredential.Settings{}, err
	}
	if len(rows) == 0 {
		return orgcredential.DefaultSettings(orgID), nil
	}
	r := rows[0]
	kinds := []string{}
	for _, k := range strings.Split(r.AllowedKinds, ",") {
		if k = strings.TrimSpace(k); k != "" {
			kinds = append(kinds, k)
		}
	}
	return orgcredential.Settings{OrganizationID: r.OrganizationID, Precedence: r.Precedence, FeeBPS: r.FeeBPS,
		AllowFallback: r.AllowFallback, AllowedKinds: kinds, UpdatedBy: r.UpdatedBy, UpdatedAt: r.UpdatedAt}, nil
}

func (p *PostgresRepository) UpsertSettings(ctx context.Context, s orgcredential.Settings) error {
	return p.db.WithContext(ctx).Exec(`INSERT INTO org_byok_settings
	        (organization_id, precedence, fee_bps, allow_fallback, allowed_kinds, updated_by, updated_at)
	    VALUES (?, ?, ?, ?, string_to_array(?, ','), ?, now())
	    ON CONFLICT (organization_id) DO UPDATE SET precedence = EXCLUDED.precedence, fee_bps = EXCLUDED.fee_bps,
	        allow_fallback = EXCLUDED.allow_fallback, allowed_kinds = EXCLUDED.allowed_kinds,
	        updated_by = EXCLUDED.updated_by, updated_at = now()`,
		s.OrganizationID, s.Precedence, s.FeeBPS, s.AllowFallback, strings.Join(s.AllowedKinds, ","), s.UpdatedBy).Error
}

// ── Prices ──────────────────────────────────────────────────────────────────

type priceRow struct {
	OrganizationID uint      `gorm:"column:organization_id"`
	ModelPublicID  string    `gorm:"column:model_public_id"`
	Source         string    `gorm:"column:source"`
	DiscountBPS    *int      `gorm:"column:discount_bps"`
	Lines          string    `gorm:"column:lines"`
	Version        string    `gorm:"column:version"`
	EffectiveFrom  time.Time `gorm:"column:effective_from"`
	CreatedBy      *uint     `gorm:"column:created_by"`
}

func (r priceRow) toDomain() orgcredential.PriceOverride {
	var lines domainmodel.Pricing
	_ = json.Unmarshal([]byte(r.Lines), &lines)
	return orgcredential.PriceOverride{OrganizationID: r.OrganizationID, ModelPublicID: r.ModelPublicID, Source: r.Source,
		DiscountBPS: r.DiscountBPS, Lines: lines, Version: r.Version, EffectiveFrom: r.EffectiveFrom, CreatedBy: r.CreatedBy}
}

const priceSelect = `SELECT organization_id, model_public_id, source, discount_bps, lines::text AS lines, version,
       effective_from, created_by FROM org_model_prices WHERE organization_id = ? AND superseded_at IS NULL`

func (p *PostgresRepository) CurrentPrices(ctx context.Context, orgID uint) ([]orgcredential.PriceOverride, error) {
	var rows []priceRow
	if err := p.db.WithContext(ctx).Raw(priceSelect+` ORDER BY model_public_id`, orgID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.PriceOverride, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toDomain())
	}
	return out, nil
}

func (p *PostgresRepository) CurrentPrice(ctx context.Context, orgID uint, modelPublicID string) (*orgcredential.PriceOverride, error) {
	var rows []priceRow
	if err := p.db.WithContext(ctx).Raw(priceSelect+` AND model_public_id = ?`, orgID, modelPublicID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	o := rows[0].toDomain()
	return &o, nil
}

func (p *PostgresRepository) SetPrice(ctx context.Context, o orgcredential.PriceOverride) error {
	raw, err := json.Marshal(o.Lines)
	if err != nil {
		return err
	}
	return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE org_model_prices SET superseded_at = now()
		     WHERE organization_id = ? AND model_public_id = ? AND superseded_at IS NULL`,
			o.OrganizationID, o.ModelPublicID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO org_model_prices
		        (organization_id, model_public_id, source, discount_bps, lines, version, effective_from, created_by)
		    VALUES (?, ?, ?, ?, ?::jsonb, ?, ?, ?)`,
			o.OrganizationID, o.ModelPublicID, o.Source, o.DiscountBPS, string(raw), o.Version, o.EffectiveFrom, o.CreatedBy).Error
	})
}

func (p *PostgresRepository) ClearPrice(ctx context.Context, orgID uint, modelPublicID string) error {
	return p.db.WithContext(ctx).Exec(`UPDATE org_model_prices SET superseded_at = now()
	     WHERE organization_id = ? AND model_public_id = ? AND superseded_at IS NULL`, orgID, modelPublicID).Error
}

type listPriceRow struct {
	ModelPublicID string  `gorm:"column:model_public_id"`
	Pricing       string  `gorm:"column:pricing"`
	TokenLimits   *string `gorm:"column:token_limits"`
}

// ListPrices is Tokamak's list price per catalog id: the platform provider
// model's lines, preferring an active row. Platform rows only — BYOK never
// writes provider_models. An unpriced row stores {"lines": null} (a JSON null,
// not an SQL NULL), so the length is only taken of a real array.
func (p *PostgresRepository) ListPrices(ctx context.Context, ids []string) (map[string]orgcredential.ListPrice, error) {
	out := map[string]orgcredential.ListPrice{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []listPriceRow
	if err := p.db.WithContext(ctx).Raw(`SELECT DISTINCT ON (model_public_id) model_public_id,
	        pricing::text AS pricing, token_limits::text AS token_limits
	   FROM provider_models
	  WHERE model_public_id IN ? AND deleted_at IS NULL AND CASE WHEN jsonb_typeof(pricing->'lines') = 'array' THEN jsonb_array_length(pricing->'lines') > 0 ELSE false END
	  ORDER BY model_public_id, active DESC, id`, ids).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		lp := orgcredential.ListPrice{ModelPublicID: r.ModelPublicID}
		if err := json.Unmarshal([]byte(r.Pricing), &lp.Pricing); err != nil {
			continue
		}
		if r.TokenLimits != nil && *r.TokenLimits != "" && *r.TokenLimits != "null" {
			var tl domainmodel.TokenLimits
			if json.Unmarshal([]byte(*r.TokenLimits), &tl) == nil {
				lp.TokenLimits = &tl
			}
		}
		out[r.ModelPublicID] = lp
	}
	return out, nil
}

func (p *PostgresRepository) CatalogIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	var found []string
	if err := p.db.WithContext(ctx).Raw(`SELECT public_id FROM model_catalogs WHERE public_id IN ? AND deleted_at IS NULL
	    UNION SELECT model_public_id FROM provider_models WHERE model_public_id IN ? AND deleted_at IS NULL`, ids, ids).
		Scan(&found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		out[id] = true
	}
	return out, nil
}

// ── Usage reads ─────────────────────────────────────────────────────────────

type countRow struct {
	Key   int64  `gorm:"column:k"`
	Model string `gorm:"column:model"`
	N     int64  `gorm:"column:n"`
}

func (p *PostgresRepository) CredentialRequests(ctx context.Context, orgID uint, since time.Time) (map[int64]int64, error) {
	var rows []countRow
	if err := p.db.WithContext(ctx).Raw(`SELECT org_credential_id AS k, count(*) AS n FROM token_usage
	  WHERE organization_id = ? AND created_at >= ? AND org_credential_id IS NOT NULL GROUP BY 1`, orgID, since).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := map[int64]int64{}
	for _, r := range rows {
		out[r.Key] = r.N
	}
	return out, nil
}

func (p *PostgresRepository) ModelRequests(ctx context.Context, orgID uint, credentialID int64, since time.Time) (map[string]int64, error) {
	var rows []countRow
	// By organization and time first: token_usage has those indexes and no
	// index on org_credential_id.
	if err := p.db.WithContext(ctx).Raw(`SELECT model, count(*) AS n FROM token_usage
	  WHERE organization_id = ? AND created_at >= ? AND org_credential_id = ? GROUP BY 1`, orgID, since, credentialID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, r := range rows {
		out[r.Model] = r.N
	}
	return out, nil
}

type usageRow struct {
	Source       string    `gorm:"column:source"`
	CredentialID *int64    `gorm:"column:org_credential_id"`
	Model        string    `gorm:"column:model"`
	Day          time.Time `gorm:"column:day"`
	Requests     int64     `gorm:"column:requests"`
	UsageCostUSD string    `gorm:"column:usage_cost"`
	ListCostUSD  string    `gorm:"column:list_cost"`
	ChargedUSD   string    `gorm:"column:charged"`
}

// UsageRows reads the fact table: the split is by credential source, which the
// rollups do not carry.
func (p *PostgresRepository) UsageRows(ctx context.Context, orgID uint, since, until time.Time) ([]orgcredential.UsageRow, error) {
	var rows []usageRow
	if err := p.db.WithContext(ctx).Raw(`SELECT
	       CASE credential_source WHEN 'org_key' THEN 'org_key' WHEN 'org_key_fallback' THEN 'org_key_fallback' ELSE 'tokamak' END AS source,
	       org_credential_id, model,
	       date_trunc('day', created_at AT TIME ZONE 'UTC') AS day,
	       count(*) AS requests,
	       COALESCE(sum(estimated_cost_usd), 0)::text AS usage_cost,
	       COALESCE(sum(COALESCE(list_cost_usd, estimated_cost_usd)), 0)::text AS list_cost,
	       COALESCE(sum(estimated_cost_usd) FILTER (WHERE cost_basis = 'committed_charge'), 0)::text AS charged
	  FROM token_usage
	 WHERE organization_id = ? AND created_at >= ? AND created_at < ?
	 GROUP BY 1, 2, 3, 4`, orgID, since, until).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.UsageRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, orgcredential.UsageRow{Source: r.Source, CredentialID: r.CredentialID, Model: r.Model, Day: r.Day,
			Requests: r.Requests, UsageCostUSD: r.UsageCostUSD, ListCostUSD: r.ListCostUSD, ChargedUSD: r.ChargedUSD})
	}
	return out, nil
}

type memberUsageRow struct {
	UserID   string `gorm:"column:user_id"`
	Requests int64  `gorm:"column:requests"`
	ViaKey   int64  `gorm:"column:via_key"`
	Usage    string `gorm:"column:usage_cost"`
	Agent    bool   `gorm:"column:is_agent"`
	Name     string `gorm:"column:name"`
}

func (p *PostgresRepository) MemberUsage(ctx context.Context, orgID uint, since, until time.Time, limit int) ([]orgcredential.MemberUsageRow, error) {
	var rows []memberUsageRow
	// An agent's backing principal has no email: the row says it
	// is an agent and carries the agent's name instead.
	if err := p.db.WithContext(ctx).Raw(`SELECT m.*, COALESCE(u.auth_provider = 'service_account', false) AS is_agent,
	       COALESCE(u.name, '') AS name
	  FROM (SELECT user_id::text AS user_id, count(*) AS requests,
	       count(*) FILTER (WHERE credential_source = 'org_key') AS via_key,
	       COALESCE(sum(estimated_cost_usd), 0)::text AS usage_cost,
	       sum(estimated_cost_usd) AS cost_order
	  FROM token_usage
	 WHERE organization_id = ? AND created_at >= ? AND created_at < ?
	 GROUP BY 1 ORDER BY sum(estimated_cost_usd) DESC NULLS LAST LIMIT ?) m
	  LEFT JOIN users u ON u.id::text = m.user_id
	 ORDER BY m.cost_order DESC NULLS LAST`, orgID, since, until, limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.MemberUsageRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, orgcredential.MemberUsageRow{UserID: r.UserID, Requests: r.Requests, ViaKeyRequests: r.ViaKey, UsageCostUSD: r.Usage,
			Agent: r.Agent, AgentName: agentName(r.Agent, r.Name)})
	}
	return out, nil
}

// agentName is a member row's agent name, kept only for an agent: a person's
// row is labelled by email as before.
func agentName(agent bool, name string) string {
	if !agent {
		return ""
	}
	return name
}

type costRow struct {
	N        int64  `gorm:"column:n"`
	List     string `gorm:"column:list_cost"`
	Internal string `gorm:"column:internal_cost"`
}

func (p *PostgresRepository) ModelCost(ctx context.Context, orgID uint, modelPublicID string, since time.Time) (int64, string, string, error) {
	var r costRow
	err := p.db.WithContext(ctx).Raw(`SELECT count(*) AS n,
	       COALESCE(sum(list_cost_usd), 0)::text AS list_cost,
	       COALESCE(sum(estimated_cost_usd), 0)::text AS internal_cost
	  FROM token_usage WHERE organization_id = ? AND model = ? AND created_at >= ? AND org_credential_id IS NOT NULL`,
		orgID, strings.ToLower(modelPublicID), since).Scan(&r).Error
	return r.N, r.List, r.Internal, err
}

type emailRow struct {
	ID    uint   `gorm:"column:id"`
	Email string `gorm:"column:email"`
}

func (p *PostgresRepository) UserEmails(ctx context.Context, ids []uint) (map[uint]string, error) {
	out := map[uint]string{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []emailRow
	if err := p.db.WithContext(ctx).Raw(`SELECT id, COALESCE(email, '') AS email FROM users WHERE id IN ?`, ids).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.ID] = r.Email
	}
	return out, nil
}

type orgSummaryRow struct {
	ID          uint   `gorm:"column:id"`
	Name        string `gorm:"column:name"`
	Enabled     bool   `gorm:"column:byok_enabled"`
	Keys        int    `gorm:"column:keys"`
	InvalidKeys int    `gorm:"column:invalid_keys"`
	Requests    int64  `gorm:"column:requests"`
	Internal    string `gorm:"column:internal_value"`
	FeeBPS      int    `gorm:"column:fee_bps"`
	Fallback    string `gorm:"column:fallback"`
}

func (p *PostgresRepository) OrgSummaries(ctx context.Context, since time.Time) ([]orgcredential.OrgSummary, error) {
	var rows []orgSummaryRow
	if err := p.db.WithContext(ctx).Raw(`WITH u AS (
	    SELECT organization_id,
	           count(*) FILTER (WHERE credential_source = 'org_key') AS requests,
	           COALESCE(sum(estimated_cost_usd) FILTER (WHERE credential_source = 'org_key'), 0) AS internal_value,
	           COALESCE(sum(estimated_cost_usd) FILTER (WHERE credential_source = 'org_key_fallback'), 0) AS fallback
	      FROM token_usage WHERE created_at >= ? AND credential_source IN ('org_key', 'org_key_fallback')
	     GROUP BY 1),
	  k AS (
	    SELECT organization_id, count(*) AS keys, count(*) FILTER (WHERE status = 'invalid') AS invalid_keys
	      FROM org_provider_credentials WHERE deleted_at IS NULL GROUP BY 1)
	  SELECT o.id, o.name,
	         COALESCE((o.enabled_features->>'byok')::boolean, false) AS byok_enabled,
	         COALESCE(k.keys, 0) AS keys, COALESCE(k.invalid_keys, 0) AS invalid_keys,
	         COALESCE(u.requests, 0) AS requests, COALESCE(u.internal_value, 0)::text AS internal_value,
	         COALESCE(s.fee_bps, 0) AS fee_bps, COALESCE(u.fallback, 0)::text AS fallback
	    FROM organizations o
	    LEFT JOIN k ON k.organization_id = o.id
	    LEFT JOIN u ON u.organization_id = o.id
	    LEFT JOIN org_byok_settings s ON s.organization_id = o.id
	   WHERE o.archived_at IS NULL
	   ORDER BY byok_enabled DESC, keys DESC, o.name`, since).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]orgcredential.OrgSummary, 0, len(rows))
	for _, r := range rows {
		out = append(out, orgcredential.OrgSummary{OrganizationID: r.ID, Name: r.Name, BYOKEnabled: r.Enabled, Keys: r.Keys,
			InvalidKeys: r.InvalidKeys, Requests7d: r.Requests, InternalValueUSD: r.Internal, FeeBPS: r.FeeBPS, FallbackUSD: r.Fallback})
	}
	return out, nil
}
