package dbschema

import (
	"time"

	"tokamak/core/internal/domain/domainmapping"
	"tokamak/core/internal/infra/database"
)

func init() {
	database.RegisterSchemaForAutoMigrate(DomainMapping{})
}

// DomainMapping is the GORM schema for the domain_mappings table.
type DomainMapping struct {
	ID              uint   `gorm:"primaryKey"`
	SourceDomain    string `gorm:"not null;uniqueIndex"`
	TargetDomain    string `gorm:"not null"`
	CreatedByUserID *uint
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// TableName specifies the fully-qualified table name for DomainMapping.
func (DomainMapping) TableName() string {
	return "domain_mappings"
}

// EtoD converts the GORM schema to the domain entity.
func (d *DomainMapping) EtoD() *domainmapping.DomainMapping {
	m := &domainmapping.DomainMapping{
		ID:           d.ID,
		SourceDomain: d.SourceDomain,
		TargetDomain: d.TargetDomain,
		CreatedAt:    d.CreatedAt,
		UpdatedAt:    d.UpdatedAt,
	}
	if d.CreatedByUserID != nil {
		m.CreatedByUserID = *d.CreatedByUserID
	}
	return m
}

// NewSchemaDomainMapping converts a domain entity to the GORM schema.
func NewSchemaDomainMapping(d *domainmapping.DomainMapping) *DomainMapping {
	var createdByUserID *uint
	if d.CreatedByUserID != 0 {
		v := d.CreatedByUserID
		createdByUserID = &v
	}
	return &DomainMapping{
		ID:              d.ID,
		SourceDomain:    d.SourceDomain,
		TargetDomain:    d.TargetDomain,
		CreatedByUserID: createdByUserID,
	}
}
