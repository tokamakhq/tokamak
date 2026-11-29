package invite

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Status represents the state of an invite request
type Status string

const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusRejected Status = "rejected"
)

// UserRole represents the role assigned based on email or invite
type UserRole string

const (
	RoleInternal    UserRole = "internal"
	RoleInvitedUser UserRole = "invited_users"
)

// InternalEmailDomains is the built-in list of email domains that grant the
// internal role. It is empty: deployments opt in through INTERNAL_EMAIL.
var InternalEmailDomains = []string{}

// DefaultInviteExpiryHours is the fallback expiry applied to approved invites
// when the admin doesn't specify an ExpiresIn. 14 days is generous enough
// for normal onboarding while keeping the credential lifetime bounded.
const DefaultInviteExpiryHours = 14 * 24

// Errors
var (
	ErrInviteNotFound      = errors.New("invite not found")
	ErrInviteAlreadyExists = errors.New("invite request already exists for this email")
	ErrInvalidToken        = errors.New("invalid invite token")
	ErrInviteExpired       = errors.New("invite has expired")
	ErrInviteAlreadyUsed   = errors.New("invite has already been used")
)

// InviteRequest represents an invite request entity
type InviteRequest struct {
	ID             string
	OrganizationID *uint
	Email          string
	Status         Status
	InviteToken    string
	RequestedAt    time.Time
	ReviewedAt     *time.Time
	ReviewedBy     string
	ExpiresAt      *time.Time
	UsedAt         *time.Time
	Notes          string
	CreatedBy      *uint
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// IsExpired checks if the invite has expired
func (i *InviteRequest) IsExpired() bool {
	if i.ExpiresAt == nil {
		return false
	}
	return time.Now().After(*i.ExpiresAt)
}

// IsUsed checks if the invite has been used
func (i *InviteRequest) IsUsed() bool {
	return i.UsedAt != nil
}

// IsValid checks if the invite is valid for use
func (i *InviteRequest) IsValid() bool {
	return i.Status == StatusApproved && !i.IsExpired() && !i.IsUsed()
}

// InviteResponse represents the API response for an invite
type InviteResponse struct {
	ID          string     `json:"id"`
	Email       string     `json:"email"`
	Status      string     `json:"status"`
	InviteURL   string     `json:"invite_url,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	ReviewedAt  *time.Time `json:"reviewed_at,omitempty"`
	ReviewedBy  string     `json:"reviewed_by,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	UsedAt      *time.Time `json:"used_at,omitempty"`
	Notes       string     `json:"notes,omitempty"`
}

// ToResponse converts an InviteRequest to API response
func (i *InviteRequest) ToResponse(baseURL string) InviteResponse {
	resp := InviteResponse{
		ID:          i.ID,
		Email:       i.Email,
		Status:      string(i.Status),
		RequestedAt: i.RequestedAt,
		ReviewedAt:  i.ReviewedAt,
		ReviewedBy:  i.ReviewedBy,
		ExpiresAt:   i.ExpiresAt,
		UsedAt:      i.UsedAt,
		Notes:       i.Notes,
	}
	if i.InviteToken != "" && i.Status == StatusApproved {
		resp.InviteURL = baseURL + "/auth/invite/" + i.InviteToken
	}
	return resp
}

// CreateInviteRequest represents a request to create an invite
type CreateInviteRequest struct {
	Email string `json:"email" binding:"required,email"`
}

// ApproveInviteRequest represents a request to approve an invite
type ApproveInviteRequest struct {
	Notes     string `json:"notes,omitempty"`
	ExpiresIn int    `json:"expires_in,omitempty"` // Hours until expiration
}

// RejectInviteRequest represents a request to reject an invite
type RejectInviteRequest struct {
	Notes string `json:"notes,omitempty"`
}

// ListInvitesRequest represents query parameters for listing invites
type ListInvitesRequest struct {
	Status *Status `form:"status"`
	Search string  `form:"search"`
	Limit  int     `form:"limit"`
	Offset int     `form:"offset"`
}

// ListInvitesResponse represents the response for listing invites
type ListInvitesResponse struct {
	Invites []InviteResponse `json:"invites"`
	Total   int64            `json:"total"`
	Limit   int              `json:"limit"`
	Offset  int              `json:"offset"`
	HasMore bool             `json:"has_more"`
}

// Repository defines the interface for invite data operations
type Repository interface {
	Create(ctx context.Context, inv *InviteRequest) error
	GetByID(ctx context.Context, id string) (*InviteRequest, error)
	GetByEmail(ctx context.Context, email string) (*InviteRequest, error)
	GetByToken(ctx context.Context, token string) (*InviteRequest, error)
	Update(ctx context.Context, inv *InviteRequest) error
	Delete(ctx context.Context, id string) error
	List(ctx context.Context, req ListInvitesRequest) ([]InviteRequest, int64, error)
	CountPending(ctx context.Context) (int64, error)
}

// IsInternalEmail checks if the email belongs to an internal domain
func IsInternalEmail(email string) bool {
	email = strings.ToLower(email)
	parts := strings.Split(email, "@")
	if len(parts) != 2 {
		return false
	}
	domain := parts[1]

	for _, internalDomain := range InternalEmailDomains {
		if domain == internalDomain {
			return true
		}
	}
	return false
}
