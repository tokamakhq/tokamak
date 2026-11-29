package dbschema

import (
	"encoding/json"
	"time"

	"gorm.io/datatypes"

	domainmodel "tokamak/core/internal/domain/model"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(ProviderModel{})
}

type ProviderModel struct {
	BaseModel
	// OrganizationID is nullable — NULL means platform-wide, inherited from
	// the parent Provider (see dbschema/provider.go's OrganizationID doc).
	OrganizationID          *uint          `gorm:"column:organization_id;index"`
	ProviderID              uint           `gorm:"not null;index;index:idx_provider_model_active,priority:1;index:idx_provider_model_catalog_active,priority:1;uniqueIndex:ux_provider_model_public_id,priority:1"`
	PublicID                string         `gorm:"size:64;not null;uniqueIndex:provider_models_public_id_unique"`
	Kind                    string         `gorm:"size:64;not null;index"`
	ModelCatalogID          *uint          `gorm:"index;index:idx_provider_model_catalog_active,priority:2"`
	ModelPublicID           string         `gorm:"size:128;not null;index;uniqueIndex:ux_provider_model_public_id,priority:2"`
	ModelDisplayName        string         `gorm:"size:255;not null;default:''"`
	ProviderOriginalModelID string         `gorm:"size:255;not null"`
	Category                string         `gorm:"size:128;not null;default:'';index"`
	CategoryOrderNumber     int            `gorm:"not null;default:0;index"`
	ModelOrderNumber        int            `gorm:"not null;default:0;index"`
	Pricing                 datatypes.JSON `gorm:"type:jsonb;not null"`
	PricingSource           string         `gorm:"column:pricing_source;size:16;not null;default:'synced'"`
	TokenLimits             datatypes.JSON `gorm:"type:jsonb"`
	SupportsAutoMode        *bool          `gorm:"not null;default:false"`
	SupportsThinkingMode    *bool          `gorm:"not null;default:false"`
	DefaultConversationMode string         `gorm:"size:64;not null;default:'standard'"`
	ReasoningConfig         datatypes.JSON `gorm:"type:jsonb"`
	ProviderFlags           datatypes.JSON `gorm:"type:jsonb"`
	Active                  *bool          `gorm:"not null;default:true;index;index:idx_provider_model_active,priority:2;index:idx_provider_model_catalog_active,priority:3"`
	// The offering columns are mapped for reads only. NewSchemaProviderModel
	// leaves them zero, so Create takes NULL or the column default and a
	// struct Updates skips them; the dedicated repository methods are their
	// only writers.
	RoutePosition *int       `gorm:"column:route_position"`
	PausedAt      *time.Time `gorm:"column:paused_at"`
	PausedReason  *string    `gorm:"column:paused_reason;size:16"`
	MissedSyncs   int        `gorm:"column:missed_syncs;not null;default:0"`
	// LastMissListedAt is the listing time of the last missed sync applied.
	LastMissListedAt *time.Time `gorm:"column:last_miss_listed_at"`
}

func NewSchemaProviderModel(m *domainmodel.ProviderModel) (*ProviderModel, error) {

	pricingJSON, err := json.Marshal(m.Pricing)
	if err != nil {
		return nil, err
	}

	var tokenLimitsJSON datatypes.JSON
	if m.TokenLimits != nil {
		data, err := json.Marshal(m.TokenLimits)
		if err != nil {
			return nil, err
		}
		tokenLimitsJSON = datatypes.JSON(data)
	}

	supportsAuto := m.SupportsAutoMode
	supportsThinking := m.SupportsThinkingMode
	defaultMode := m.DefaultConversationMode

	var reasoningConfig datatypes.JSON
	if m.ReasoningConfig != nil {
		data, err := json.Marshal(m.ReasoningConfig)
		if err != nil {
			return nil, err
		}
		reasoningConfig = datatypes.JSON(data)
	}

	var providerFlags datatypes.JSON
	if len(m.ProviderFlags) > 0 {
		data, err := json.Marshal(m.ProviderFlags)
		if err != nil {
			return nil, err
		}
		providerFlags = datatypes.JSON(data)
	}
	active := m.Active

	return &ProviderModel{
		BaseModel: BaseModel{
			ID:        m.ID,
			CreatedAt: m.CreatedAt,
			UpdatedAt: m.UpdatedAt,
		},
		OrganizationID:          orgIDToPtr(m.OrganizationID),
		ProviderID:              m.ProviderID,
		PublicID:                m.PublicID,
		Kind:                    string(m.Kind),
		ModelCatalogID:          m.ModelCatalogID,
		ModelPublicID:           m.ModelPublicID,
		ModelDisplayName:        m.ModelDisplayName,
		ProviderOriginalModelID: m.ProviderOriginalModelID,
		Category:                m.Category,
		CategoryOrderNumber:     m.CategoryOrderNumber,
		ModelOrderNumber:        m.ModelOrderNumber,
		Pricing:                 datatypes.JSON(pricingJSON),
		PricingSource:           string(domainmodel.NormalizePricingSource(m.PricingSource)),
		TokenLimits:             tokenLimitsJSON,
		SupportsAutoMode:        &supportsAuto,
		SupportsThinkingMode:    &supportsThinking,
		DefaultConversationMode: defaultMode,
		ReasoningConfig:         reasoningConfig,
		ProviderFlags:           providerFlags,
		Active:                  &active,
	}, nil
}

// EtoD converts a database provider model into its domain representation.
func (m *ProviderModel) EtoD() (*domainmodel.ProviderModel, error) {
	var pricing domainmodel.Pricing
	if len(m.Pricing) > 0 {
		if err := json.Unmarshal(m.Pricing, &pricing); err != nil {
			return nil, err
		}
	}

	var tokenLimits *domainmodel.TokenLimits
	if len(m.TokenLimits) > 0 {
		var limits domainmodel.TokenLimits
		if err := json.Unmarshal(m.TokenLimits, &limits); err != nil {
			return nil, err
		}
		tokenLimits = &limits
	}

	supportsAuto := false
	if m.SupportsAutoMode != nil {
		supportsAuto = *m.SupportsAutoMode
	}
	supportsThinking := false
	if m.SupportsThinkingMode != nil {
		supportsThinking = *m.SupportsThinkingMode
	}
	active := false
	if m.Active != nil {
		active = *m.Active
	}

	var reasoningConfig *domainmodel.ReasoningConfig
	if len(m.ReasoningConfig) > 0 {
		var config domainmodel.ReasoningConfig
		if err := json.Unmarshal(m.ReasoningConfig, &config); err != nil {
			return nil, err
		}
		reasoningConfig = &config
	}

	var providerFlags map[string]any
	if len(m.ProviderFlags) > 0 {
		if err := json.Unmarshal(m.ProviderFlags, &providerFlags); err != nil {
			return nil, err
		}
	}

	return &domainmodel.ProviderModel{
		ID:                      m.ID,
		OrganizationID:          orgIDFromPtr(m.OrganizationID),
		ProviderID:              m.ProviderID,
		PublicID:                m.PublicID,
		Kind:                    domainmodel.ProviderKind(m.Kind),
		ModelCatalogID:          m.ModelCatalogID,
		ModelPublicID:           m.ModelPublicID,
		ModelDisplayName:        m.ModelDisplayName,
		ProviderOriginalModelID: m.ProviderOriginalModelID,
		Category:                m.Category,
		CategoryOrderNumber:     m.CategoryOrderNumber,
		ModelOrderNumber:        m.ModelOrderNumber,
		Pricing:                 pricing,
		PricingSource:           domainmodel.NormalizePricingSource(domainmodel.PricingSource(m.PricingSource)),
		TokenLimits:             tokenLimits,
		SupportsAutoMode:        supportsAuto,
		SupportsThinkingMode:    supportsThinking,
		DefaultConversationMode: m.DefaultConversationMode,
		ReasoningConfig:         reasoningConfig,
		ProviderFlags:           providerFlags,
		Active:                  active,
		RoutePosition:           m.RoutePosition,
		PausedAt:                m.PausedAt,
		PausedReason:            derefString(m.PausedReason),
		MissedSyncs:             m.MissedSyncs,
		LastMissListedAt:        m.LastMissListedAt,
		CreatedAt:               m.CreatedAt,
		UpdatedAt:               m.UpdatedAt,
	}, nil
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
