// Package modelrouterrepo persists domain/modelrouter policies on PostgreSQL.
// The table (model_router_policies) is created by the schema; nothing
// here is auto-migrated.
package modelrouterrepo

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"tokamak/contract/utils/platformerrors"
	"tokamak/core/internal/domain/modelrouter"
)

// PostgresRepository implements modelrouter.Repository.
type PostgresRepository struct {
	db *gorm.DB
}

// NewPostgresRepository wires the repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

var _ modelrouter.Repository = (*PostgresRepository)(nil)

type policyRow struct {
	ID                     uint            `gorm:"column:id;primaryKey"`
	OrganizationID         *uint           `gorm:"column:organization_id"`
	Enabled                bool            `gorm:"column:enabled"`
	ClassifierModel        string          `gorm:"column:classifier_model"`
	MinConfidence          decimal.Decimal `gorm:"column:min_confidence"`
	ClassifierTimeoutMS    int             `gorm:"column:classifier_timeout_ms"`
	FallbackTier           *string         `gorm:"column:fallback_tier"`
	Tiers                  []byte          `gorm:"column:tiers"`
	Tasks                  []byte          `gorm:"column:tasks"`
	TaskMinConfidence      decimal.Decimal `gorm:"column:task_min_confidence"`
	PreferNativeAPI        bool            `gorm:"column:prefer_native_api"`
	EscalateOnCorrection   bool            `gorm:"column:escalate_on_correction"`
	StickyMinContextTokens int             `gorm:"column:sticky_min_context_tokens"`
	Version                int             `gorm:"column:version"`
	UpdatedBy              *uint           `gorm:"column:updated_by"`
	CreatedAt              time.Time       `gorm:"column:created_at"`
	UpdatedAt              time.Time       `gorm:"column:updated_at"`
}

func (policyRow) TableName() string { return "model_router_policies" }

func (r policyRow) toDomain() (*modelrouter.Policy, error) {
	p := &modelrouter.Policy{
		ID:                     r.ID,
		OrganizationID:         r.OrganizationID,
		Enabled:                r.Enabled,
		ClassifierModel:        r.ClassifierModel,
		MinConfidence:          r.MinConfidence.InexactFloat64(),
		ClassifierTimeout:      time.Duration(r.ClassifierTimeoutMS) * time.Millisecond,
		TaskMinConfidence:      r.TaskMinConfidence.InexactFloat64(),
		PreferNativeAPI:        r.PreferNativeAPI,
		EscalateOnCorrection:   r.EscalateOnCorrection,
		StickyMinContextTokens: r.StickyMinContextTokens,
		Version:                r.Version,
		UpdatedBy:              r.UpdatedBy,
		CreatedAt:              r.CreatedAt,
		UpdatedAt:              r.UpdatedAt,
	}
	if r.FallbackTier != nil {
		p.FallbackTier = *r.FallbackTier
	}
	if len(r.Tiers) > 0 {
		if err := json.Unmarshal(r.Tiers, &p.Tiers); err != nil {
			return nil, err
		}
	}
	if len(r.Tasks) > 0 {
		if err := json.Unmarshal(r.Tasks, &p.Tasks); err != nil {
			return nil, err
		}
	}
	if len(p.Tasks) == 0 {
		p.Tasks = nil
	}
	return p, nil
}

const selectColumns = `id, organization_id, enabled, classifier_model, min_confidence, classifier_timeout_ms,
	fallback_tier, tiers, tasks, task_min_confidence, prefer_native_api, escalate_on_correction, sticky_min_context_tokens,
	version, updated_by, created_at, updated_at`

// Get implements modelrouter.Repository.
func (r *PostgresRepository) Get(ctx context.Context, organizationID *uint) (*modelrouter.Policy, error) {
	q := r.db.WithContext(ctx).Model(&policyRow{})
	if organizationID == nil {
		q = q.Where("organization_id IS NULL")
	} else {
		q = q.Where("organization_id = ?", *organizationID)
	}
	// Find, not Take: "no override" is the common answer on the routing path,
	// and Take reports it as an error gorm logs on every lookup.
	var rows []policyRow
	if err := q.Limit(1).Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to read model router policy", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a01")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	p, err := rows[0].toDomain()
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "stored model router policy has unreadable tiers", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a02")
	}
	return p, nil
}

// List implements modelrouter.Repository: the platform default first, then
// organizations by id.
func (r *PostgresRepository) List(ctx context.Context) ([]*modelrouter.Policy, error) {
	var rows []policyRow
	if err := r.db.WithContext(ctx).Order("organization_id NULLS FIRST").Find(&rows).Error; err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to list model router policies", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a03")
	}
	out := make([]*modelrouter.Policy, 0, len(rows))
	for _, row := range rows {
		p, err := row.toDomain()
		if err != nil {
			return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "stored model router policy has unreadable tiers", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a04")
		}
		out = append(out, p)
	}
	return out, nil
}

// upsertSQL writes one row, keyed on the partial unique index that matches
// it; %s is the conflict target. A replace advances version and keeps
// created_at.
const upsertSQL = `INSERT INTO model_router_policies
	(organization_id, enabled, classifier_model, min_confidence, classifier_timeout_ms, fallback_tier, tiers,
	 tasks, task_min_confidence, prefer_native_api, escalate_on_correction, sticky_min_context_tokens, updated_by)
VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, ?::jsonb, ?, ?, ?, ?, ?)
ON CONFLICT %s DO UPDATE SET
	enabled = EXCLUDED.enabled,
	classifier_model = EXCLUDED.classifier_model,
	min_confidence = EXCLUDED.min_confidence,
	classifier_timeout_ms = EXCLUDED.classifier_timeout_ms,
	fallback_tier = EXCLUDED.fallback_tier,
	tiers = EXCLUDED.tiers,
	tasks = EXCLUDED.tasks,
	task_min_confidence = EXCLUDED.task_min_confidence,
	prefer_native_api = EXCLUDED.prefer_native_api,
	escalate_on_correction = EXCLUDED.escalate_on_correction,
	sticky_min_context_tokens = EXCLUDED.sticky_min_context_tokens,
	updated_by = EXCLUDED.updated_by,
	version = model_router_policies.version + 1,
	updated_at = now()
RETURNING ` + selectColumns

const (
	conflictOrganization = `(organization_id) WHERE organization_id IS NOT NULL`
	conflictPlatform     = `((true)) WHERE organization_id IS NULL`
)

// Upsert implements modelrouter.Repository.
func (r *PostgresRepository) Upsert(ctx context.Context, p *modelrouter.Policy) (*modelrouter.Policy, error) {
	tiers, err := json.Marshal(p.Tiers)
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to encode model router tiers", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a05")
	}
	tasks := []byte("[]")
	if len(p.Tasks) > 0 {
		if tasks, err = json.Marshal(p.Tasks); err != nil {
			return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to encode model router tasks", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a09")
		}
	}
	var fallback *string
	if p.FallbackTier != "" {
		fallback = &p.FallbackTier
	}
	target := conflictPlatform
	if p.OrganizationID != nil {
		target = conflictOrganization
	}
	var row policyRow
	err = r.db.WithContext(ctx).Raw(fmt.Sprintf(upsertSQL, target),
		p.OrganizationID, p.Enabled, p.ClassifierModel, decimal.NewFromFloat(p.MinConfidence).Round(3),
		int(p.ClassifierTimeout/time.Millisecond), fallback, string(tiers),
		string(tasks), decimal.NewFromFloat(p.TaskMinConfidence).Round(3), p.PreferNativeAPI,
		p.EscalateOnCorrection, p.StickyMinContextTokens, p.UpdatedBy,
	).Scan(&row).Error
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "failed to save model router policy", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a06")
	}
	saved, err := row.toDomain()
	if err != nil {
		return nil, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, err, "saved model router policy has unreadable tiers", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a07")
	}
	return saved, nil
}

// Delete implements modelrouter.Repository.
func (r *PostgresRepository) Delete(ctx context.Context, organizationID uint) (bool, error) {
	res := r.db.WithContext(ctx).Where("organization_id = ?", organizationID).Delete(&policyRow{})
	if res.Error != nil {
		return false, platformerrors.AsErrorWithUUID(ctx, platformerrors.LayerRepository, res.Error, "failed to delete model router policy", "3e8c1a47-6b2d-4f09-a5e1-2c7b9d0f4a08")
	}
	return res.RowsAffected > 0, nil
}
