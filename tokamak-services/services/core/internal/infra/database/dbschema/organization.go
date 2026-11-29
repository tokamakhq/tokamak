package dbschema

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"time"

	"tokamak/core/internal/domain/organization"
	"tokamak/core/internal/infra/database"
)

// StringSliceJSON stores a string slice as JSONB.
type StringSliceJSON []string

func (s StringSliceJSON) Value() (driver.Value, error) {
	if s == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(s))
}

func (s *StringSliceJSON) Scan(value any) error {
	if value == nil {
		*s = nil
		return nil
	}
	var raw []byte
	switch v := value.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return errors.New("organization.StringSliceJSON: unsupported scan source")
	}
	if len(raw) == 0 {
		*s = nil
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	*s = out
	return nil
}

// FeatureMapJSON stores a feature key -> enabled map as JSONB.
type FeatureMapJSON map[string]bool

func (m FeatureMapJSON) Value() (driver.Value, error) {
	if m == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(map[string]bool(m))
}

func (m *FeatureMapJSON) Scan(value any) error {
	if value == nil {
		*m = nil
		return nil
	}
	var raw []byte
	switch v := value.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return errors.New("organization.FeatureMapJSON: unsupported scan source")
	}
	if len(raw) == 0 {
		*m = nil
		return nil
	}
	var out map[string]bool
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	*m = out
	return nil
}

func init() {
	database.RegisterSchemaForAutoMigrate(
		Organization{},
		OrganizationMember{},
	)
}

type Organization struct {
	ID                  uint            `gorm:"primarykey"`
	PublicID            string          `gorm:"size:32;not null;uniqueIndex"`
	Name                string          `gorm:"size:255;not null"`
	Slug                string          `gorm:"size:100;not null;uniqueIndex"`
	IsDefault           bool            `gorm:"not null;default:false;index"`
	AllowedEmailDomains StringSliceJSON `gorm:"column:allowed_email_domains;type:jsonb;not null;default:'[]'"`
	EnabledFeatures     FeatureMapJSON  `gorm:"column:enabled_features;type:jsonb;not null;default:'{}'"`
	InternalModel       string          `gorm:"column:internal_model;type:varchar(128);not null;default:''"`
	// OwnerID is the org's single owner. Nullable: the FK
	// is ON DELETE SET NULL, so deleting the owning user orphans the org
	// rather than cascading it away — recoverable via the platform
	// owner-assignment endpoint.
	OwnerID *uint `gorm:"column:owner_id;index"`
	// IsPersonal marks the D2 auto-provisioned personal org (
	// billing subject contract PP-8). Partial unique index
	// uq_organizations_personal_owner enforces one per owner (PP-4).
	IsPersonal bool       `gorm:"column:is_personal;not null;default:false"`
	ArchivedAt *time.Time `gorm:"column:archived_at;type:timestamptz;index"`
	CreatedAt  time.Time  `gorm:"not null;autoCreateTime"`
	UpdatedAt  time.Time  `gorm:"not null;autoUpdateTime"`
}

func (Organization) TableName() string { return "organizations" }

func (o *Organization) EtoD() *organization.Organization {
	return &organization.Organization{
		ID:                  o.ID,
		PublicID:            o.PublicID,
		Name:                o.Name,
		Slug:                o.Slug,
		IsDefault:           o.IsDefault,
		AllowedEmailDomains: []string(o.AllowedEmailDomains),
		EnabledFeatures:     map[string]bool(o.EnabledFeatures),
		InternalModel:       o.InternalModel,
		OwnerID:             o.OwnerID,
		IsPersonal:          o.IsPersonal,
		ArchivedAt:          o.ArchivedAt,
		CreatedAt:           o.CreatedAt,
		UpdatedAt:           o.UpdatedAt,
	}
}

type OrganizationMember struct {
	ID             uint   `gorm:"primarykey"`
	PublicID       string `gorm:"size:32;not null;uniqueIndex"`
	OrganizationID uint   `gorm:"not null;uniqueIndex:uq_org_member"`
	UserID         uint   `gorm:"not null;uniqueIndex:uq_org_member;index"`
	Role           string `gorm:"size:20;not null;default:'member'"`
	// DisabledAt / DisabledBy: per-organization disable.
	DisabledAt *time.Time `gorm:"column:disabled_at;type:timestamptz"`
	DisabledBy *uint      `gorm:"column:disabled_by"`
	JoinedAt   time.Time  `gorm:"not null;default:now()"`
	CreatedAt  time.Time  `gorm:"not null;autoCreateTime"`
	UpdatedAt  time.Time  `gorm:"not null;autoUpdateTime"`
}

func (OrganizationMember) TableName() string { return "organization_members" }

func (m *OrganizationMember) EtoD() *organization.Member {
	return &organization.Member{
		ID:             m.ID,
		PublicID:       m.PublicID,
		OrganizationID: m.OrganizationID,
		UserID:         m.UserID,
		Role:           organization.Role(m.Role),
		DisabledAt:     m.DisabledAt,
		DisabledBy:     m.DisabledBy,
		JoinedAt:       m.JoinedAt,
		CreatedAt:      m.CreatedAt,
		UpdatedAt:      m.UpdatedAt,
	}
}

func OrganizationMemberDtoE(m *organization.Member) *OrganizationMember {
	return &OrganizationMember{
		ID:             m.ID,
		PublicID:       m.PublicID,
		OrganizationID: m.OrganizationID,
		UserID:         m.UserID,
		Role:           string(m.Role),
		DisabledAt:     m.DisabledAt,
		DisabledBy:     m.DisabledBy,
		JoinedAt:       m.JoinedAt,
		CreatedAt:      m.CreatedAt,
		UpdatedAt:      m.UpdatedAt,
	}
}
