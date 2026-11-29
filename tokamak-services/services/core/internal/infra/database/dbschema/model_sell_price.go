package dbschema

import (
	"encoding/json"
	"time"

	"gorm.io/datatypes"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(ModelSellPrice{})
}

// ModelSellPrice is one append-only sell-price version of a model: the
// model's default when ProviderModelID is nil, or one offering's override.
type ModelSellPrice struct {
	ID              uint  `gorm:"column:id;primaryKey"`
	ModelCatalogID  uint  `gorm:"column:model_catalog_id;not null"`
	ProviderModelID *uint `gorm:"column:provider_model_id"`
	// OrganizationID is reserved for per-organization price books; a check
	// constraint keeps it NULL, and nothing writes it.
	OrganizationID *uint          `gorm:"column:organization_id;->"`
	Price          datatypes.JSON `gorm:"column:price;type:jsonb;not null"`
	EffectiveFrom  time.Time      `gorm:"column:effective_from;not null"`
	SupersededAt   *time.Time     `gorm:"column:superseded_at"`
	CreatedBy      *uint          `gorm:"column:created_by"`
	Reason         string         `gorm:"column:reason;not null;default:''"`
}

func (ModelSellPrice) TableName() string { return "model_sell_prices" }

// NewSchemaModelSellPrice converts a domain sell-price version.
func NewSchemaModelSellPrice(v domainmodel.SellPriceVersion) (*ModelSellPrice, error) {
	price, err := json.Marshal(v.Price)
	if err != nil {
		return nil, err
	}
	return &ModelSellPrice{
		ID:              v.ID,
		ModelCatalogID:  v.ModelCatalogID,
		ProviderModelID: v.ProviderModelID,
		Price:           datatypes.JSON(price),
		EffectiveFrom:   v.EffectiveFrom,
		SupersededAt:    v.SupersededAt,
		CreatedBy:       v.CreatedBy,
		Reason:          v.Reason,
	}, nil
}

// EtoD converts the row to its domain sell-price version.
func (p *ModelSellPrice) EtoD() (domainmodel.SellPriceVersion, error) {
	var price domainmodel.Pricing
	if len(p.Price) > 0 {
		if err := json.Unmarshal(p.Price, &price); err != nil {
			return domainmodel.SellPriceVersion{}, err
		}
	}
	return domainmodel.SellPriceVersion{
		ID:              p.ID,
		ModelCatalogID:  p.ModelCatalogID,
		ProviderModelID: p.ProviderModelID,
		Price:           price,
		EffectiveFrom:   p.EffectiveFrom,
		SupersededAt:    p.SupersededAt,
		CreatedBy:       p.CreatedBy,
		Reason:          p.Reason,
	}, nil
}
