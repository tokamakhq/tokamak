// Package responserouterepo is the Postgres store for responseroute.Route.
package responserouterepo

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/responseroute"
)

// PostgresRepository implements responseroute.Repository over response_routes.
type PostgresRepository struct {
	db *gorm.DB
}

var _ responseroute.Repository = (*PostgresRepository)(nil)

// NewPostgresRepository creates the repository.
func NewPostgresRepository(db *gorm.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

type row struct {
	ResponseID     string    `gorm:"column:response_id;primaryKey"`
	ProviderID     *uint     `gorm:"column:provider_id"`
	UserID         uint      `gorm:"column:user_id;primaryKey"`
	OrganizationID *uint     `gorm:"column:organization_id"`
	ModelPublicID  *string   `gorm:"column:model_public_id"`
	OrgCredential  *int64    `gorm:"column:org_credential_id"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (row) TableName() string { return "response_routes" }

// Save records a route; a repeated (id, user) is ignored rather than
// overwritten, so the first provider that produced an id for this caller keeps it.
func (r *PostgresRepository) Save(ctx context.Context, rt responseroute.Route) error {
	// Exactly one owner: a provider row, or an organization's own key.
	if rt.ResponseID == "" || rt.UserID == 0 || (rt.ProviderID == 0) == (rt.OrgCredentialID == nil) {
		return nil
	}
	var provider *uint
	if rt.ProviderID != 0 {
		provider = &rt.ProviderID
	}
	created := rt.CreatedAt
	if created.IsZero() {
		created = time.Now()
	}
	var model *string
	if rt.ModelPublicID != "" {
		model = &rt.ModelPublicID
	}
	return r.db.WithContext(ctx).Exec(
		`INSERT INTO response_routes (response_id, provider_id, org_credential_id, user_id, organization_id, model_public_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (response_id, user_id) DO NOTHING`,
		rt.ResponseID, provider, rt.OrgCredentialID, rt.UserID, rt.OrganizationID, model, created,
	).Error
}

// Find resolves a response id for one caller, (nil, nil) when unknown.
func (r *PostgresRepository) Find(ctx context.Context, responseID string, userID uint) (*responseroute.Route, error) {
	var out row
	err := r.db.WithContext(ctx).Where("response_id = ? AND user_id = ?", responseID, userID).Take(&out).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	route := &responseroute.Route{
		ResponseID:      out.ResponseID,
		UserID:          out.UserID,
		OrganizationID:  out.OrganizationID,
		OrgCredentialID: out.OrgCredential,
		CreatedAt:       out.CreatedAt,
	}
	if out.ProviderID != nil {
		route.ProviderID = *out.ProviderID
	}
	if out.ModelPublicID != nil {
		route.ModelPublicID = *out.ModelPublicID
	}
	return route, nil
}

// Prune deletes routes created before the instant.
func (r *PostgresRepository) Prune(ctx context.Context, before time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Exec(`DELETE FROM response_routes WHERE created_at < ?`, before)
	return res.RowsAffected, res.Error
}
