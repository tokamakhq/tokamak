package dbschema

import (
	"time"

	"gorm.io/gorm"

	"tokamak/core/internal/domain/invite"
)

// InviteRequest represents the database schema for invite requests
type InviteRequest struct {
	ID             string         `gorm:"type:varchar(36);primaryKey"`
	OrganizationID *uint          `gorm:"column:organization_id;index"`
	Email          string         `gorm:"type:varchar(320);not null;index:idx_invite_email"`
	Status         string         `gorm:"type:varchar(20);not null;default:'pending';index:idx_invite_status"`
	InviteToken    *string        `gorm:"type:varchar(255);uniqueIndex:idx_invite_token"`
	RequestedAt    time.Time      `gorm:"not null;default:now()"`
	ReviewedAt     *time.Time     `gorm:"type:timestamptz"`
	ReviewedBy     *string        `gorm:"type:varchar(36)"`
	ExpiresAt      *time.Time     `gorm:"type:timestamptz"`
	UsedAt         *time.Time     `gorm:"type:timestamptz"`
	Notes          *string        `gorm:"type:text"`
	CreatedBy      *uint          `gorm:"column:created_by;index"`
	CreatedAt      time.Time      `gorm:"not null;default:now()"`
	UpdatedAt      time.Time      `gorm:"not null;default:now()"`
	DeletedAt      gorm.DeletedAt `gorm:"index"`
}

// TableName returns the table name for invite requests
func (InviteRequest) TableName() string {
	return "invite_requests"
}

// NewSchemaInviteRequest converts a domain InviteRequest to database schema
func NewSchemaInviteRequest(inv *invite.InviteRequest) *InviteRequest {
	schema := &InviteRequest{
		ID:             inv.ID,
		OrganizationID: inv.OrganizationID,
		Email:          inv.Email,
		Status:         string(inv.Status),
		RequestedAt:    inv.RequestedAt,
		ReviewedAt:     inv.ReviewedAt,
		ExpiresAt:      inv.ExpiresAt,
		UsedAt:         inv.UsedAt,
		CreatedBy:      inv.CreatedBy,
		CreatedAt:      inv.CreatedAt,
		UpdatedAt:      inv.UpdatedAt,
	}

	if inv.InviteToken != "" {
		schema.InviteToken = &inv.InviteToken
	}
	if inv.ReviewedBy != "" {
		schema.ReviewedBy = &inv.ReviewedBy
	}
	if inv.Notes != "" {
		schema.Notes = &inv.Notes
	}

	return schema
}

// EtoD converts the database schema to domain InviteRequest (Entity to Domain)
func (i *InviteRequest) EtoD() *invite.InviteRequest {
	inv := &invite.InviteRequest{
		ID:             i.ID,
		OrganizationID: i.OrganizationID,
		Email:          i.Email,
		Status:         invite.Status(i.Status),
		RequestedAt:    i.RequestedAt,
		ReviewedAt:     i.ReviewedAt,
		ExpiresAt:      i.ExpiresAt,
		UsedAt:         i.UsedAt,
		CreatedBy:      i.CreatedBy,
		CreatedAt:      i.CreatedAt,
		UpdatedAt:      i.UpdatedAt,
	}

	if i.InviteToken != nil {
		inv.InviteToken = *i.InviteToken
	}
	if i.ReviewedBy != nil {
		inv.ReviewedBy = *i.ReviewedBy
	}
	if i.Notes != nil {
		inv.Notes = *i.Notes
	}

	return inv
}
