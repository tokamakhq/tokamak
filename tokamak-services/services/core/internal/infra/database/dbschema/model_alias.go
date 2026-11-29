package dbschema

import (
	"time"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(ModelAlias{})
}

// ModelAlias is the GORM schema for model_aliases: one
// client-visible second name per catalog model. Both columns are unique so a
// model has at most one alias and an alias names exactly one model.
type ModelAlias struct {
	ID            uint      `gorm:"primaryKey"`
	ModelPublicID string    `gorm:"size:128;not null;uniqueIndex:uq_model_aliases_model_public_id"`
	Alias         string    `gorm:"size:160;not null;uniqueIndex:uq_model_aliases_alias"`
	CreatedAt     time.Time `gorm:"not null;default:now()"`
	UpdatedAt     time.Time `gorm:"not null;default:now()"`
}

func (ModelAlias) TableName() string {
	return "model_aliases"
}

func (m *ModelAlias) EtoD() *domainmodel.ModelAlias {
	return &domainmodel.ModelAlias{
		ModelPublicID: m.ModelPublicID,
		Alias:         m.Alias,
		CreatedAt:     m.CreatedAt,
		UpdatedAt:     m.UpdatedAt,
	}
}

func NewSchemaModelAlias(d *domainmodel.ModelAlias) *ModelAlias {
	return &ModelAlias{
		ModelPublicID: d.ModelPublicID,
		Alias:         d.Alias,
	}
}
