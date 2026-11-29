package dbschema

import (
	"encoding/json"
	"time"

	"gorm.io/datatypes"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(OfferingCost{})
}

// OfferingCost is one append-only cost version of an offering. It has no
// updated_at or deleted_at: a version is closed by setting SupersededAt, never
// edited or deleted.
type OfferingCost struct {
	ID              uint           `gorm:"column:id;primaryKey"`
	ProviderModelID uint           `gorm:"column:provider_model_id;not null"`
	Price           datatypes.JSON `gorm:"column:price;type:jsonb;not null"`
	Source          string         `gorm:"column:source;size:8;not null"`
	EffectiveFrom   time.Time      `gorm:"column:effective_from;not null"`
	SupersededAt    *time.Time     `gorm:"column:superseded_at"`
	CreatedBy       *uint          `gorm:"column:created_by"`
	Reason          string         `gorm:"column:reason;not null;default:''"`
}

func (OfferingCost) TableName() string { return "offering_costs" }

// NewSchemaOfferingCost converts a domain cost version.
func NewSchemaOfferingCost(v domainmodel.CostVersion) (*OfferingCost, error) {
	price, err := json.Marshal(v.Price)
	if err != nil {
		return nil, err
	}
	return &OfferingCost{
		ID:              v.ID,
		ProviderModelID: v.ProviderModelID,
		Price:           datatypes.JSON(price),
		Source:          string(v.Source),
		EffectiveFrom:   v.EffectiveFrom,
		SupersededAt:    v.SupersededAt,
		CreatedBy:       v.CreatedBy,
		Reason:          v.Reason,
	}, nil
}

// EtoD converts the row to its domain cost version.
func (c *OfferingCost) EtoD() (domainmodel.CostVersion, error) {
	var price domainmodel.Pricing
	if len(c.Price) > 0 {
		if err := json.Unmarshal(c.Price, &price); err != nil {
			return domainmodel.CostVersion{}, err
		}
	}
	return domainmodel.CostVersion{
		ID:              c.ID,
		ProviderModelID: c.ProviderModelID,
		Price:           price,
		Source:          domainmodel.CostSource(c.Source),
		EffectiveFrom:   c.EffectiveFrom,
		SupersededAt:    c.SupersededAt,
		CreatedBy:       c.CreatedBy,
		Reason:          c.Reason,
	}, nil
}
