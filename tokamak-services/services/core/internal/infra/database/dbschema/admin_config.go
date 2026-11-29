package dbschema

import (
	"time"

	"tokamak/core/internal/domain/adminconfig"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(AdminConfig{})
}

// AdminConfig is the GORM schema for the admin_config table.
type AdminConfig struct {
	ID          uint      `gorm:"primaryKey"`
	ConfigKey   string    `gorm:"column:config_key;type:varchar(255);not null;uniqueIndex:ux_admin_config_key"`
	ConfigValue string    `gorm:"column:config_value;type:text;not null;default:''"`
	EnvValue    string    `gorm:"column:env_value;type:text;not null;default:''"`
	Source      string    `gorm:"column:source;type:varchar(20);not null;default:'env'"`
	IsSensitive *bool     `gorm:"column:is_sensitive;not null;default:false"`
	Category    string    `gorm:"column:category;type:varchar(100);not null;default:'general'"`
	Description string    `gorm:"column:description;type:text"`
	UpdatedBy   string    `gorm:"column:updated_by;type:varchar(255)"`
	CreatedAt   time.Time `gorm:"not null;default:now()"`
	UpdatedAt   time.Time `gorm:"not null;default:now()"`
}

// TableName specifies the table name for AdminConfig.
func (AdminConfig) TableName() string {
	return "admin_config"
}

// EtoD converts entity (database schema) to domain model.
func (e *AdminConfig) EtoD() *adminconfig.AdminConfigEntry {
	sensitive := false
	if e.IsSensitive != nil {
		sensitive = *e.IsSensitive
	}
	return &adminconfig.AdminConfigEntry{
		ID:          e.ID,
		ConfigKey:   e.ConfigKey,
		ConfigValue: e.ConfigValue,
		EnvValue:    e.EnvValue,
		Source:      adminconfig.ConfigSource(e.Source),
		IsSensitive: sensitive,
		Category:    e.Category,
		Description: e.Description,
		UpdatedBy:   e.UpdatedBy,
		CreatedAt:   e.CreatedAt,
		UpdatedAt:   e.UpdatedAt,
	}
}

// NewSchemaAdminConfig converts domain model to entity (database schema).
func NewSchemaAdminConfig(d *adminconfig.AdminConfigEntry) *AdminConfig {
	sensitive := d.IsSensitive
	return &AdminConfig{
		ID:          d.ID,
		ConfigKey:   d.ConfigKey,
		ConfigValue: d.ConfigValue,
		EnvValue:    d.EnvValue,
		Source:      string(d.Source),
		IsSensitive: &sensitive,
		Category:    d.Category,
		Description: d.Description,
		UpdatedBy:   d.UpdatedBy,
		CreatedAt:   d.CreatedAt,
		UpdatedAt:   d.UpdatedAt,
	}
}
