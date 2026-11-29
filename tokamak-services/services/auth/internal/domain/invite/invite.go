// Package invite owns the invite-request lifecycle in Auth.
//
// Pre-microservices-split, invite requests lived in `llm_api.invite_requests`
// and were managed by Core's adminusers handler. Phase 2 moves the canonical
// table to `tokamak_auth.invite_requests` so Auth owns the full identity
// surface. Core's existing handler stays in place behind
// `TOKAMAK_CORE_ENABLE_AUTH_COMPAT` until parity ships.
package invite

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"
)

// Status enumerates the persistable invite states. Mirrors the legacy Core
// strings so a future backfill is a column-for-column copy.
type Status string

const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
	StatusRejected Status = "rejected"
	StatusUsed     Status = "used"
)

// IsValid reports whether s is a known status.
func (s Status) IsValid() bool {
	switch s {
	case StatusPending, StatusApproved, StatusRejected, StatusUsed:
		return true
	}
	return false
}

// DefaultExpiry is the time-to-validate window applied when an invite is
// approved without an explicit expiry. Two weeks balances email latency
// with token-leak blast radius.
const DefaultExpiry = 14 * 24 * time.Hour

// Errors returned by the package. The HTTP layer maps these to status codes.
var (
	ErrInvalidEmail    = errors.New("invite: email is invalid")
	ErrInvalidStatus   = errors.New("invite: status is invalid")
	ErrNotFound        = errors.New("invite: not found")
	ErrAlreadyExists   = errors.New("invite: a pending request already exists for this email")
	ErrAlreadyReviewed = errors.New("invite: request has already been reviewed")
	ErrAlreadyUsed     = errors.New("invite: token has already been used")
	ErrExpired         = errors.New("invite: token has expired")
	ErrInvalidToken    = errors.New("invite: token is invalid")
)

// Role is the organization role an invitation confers on acceptance.
//
// 'owner' is deliberately not a member of this set. Ownership moves only
// through auth's atomic transfer-ownership endpoint, which promotes and
// demotes inside one transaction so the owner floor is never momentarily
// empty; an invitation that could mint a second owner would defeat that.
type Role string

const (
	RoleAdmin        Role = "admin"
	RoleBillingAdmin Role = "billing_admin"
	RoleMember       Role = "member"
)

// IsValid reports whether r is a role an invitation may confer.
func (r Role) IsValid() bool {
	switch r {
	case RoleAdmin, RoleBillingAdmin, RoleMember:
		return true
	}
	return false
}

// Invite is one row of tokamak_auth.invite_requests.
type Invite struct {
	ID          string     `json:"id"`
	Email       string     `json:"email"`
	Status      Status     `json:"status"`
	InviteToken string     `json:"invite_token,omitempty"`
	RequestedAt time.Time  `json:"requested_at"`
	ReviewedAt  *time.Time `json:"reviewed_at,omitempty"`
	ReviewedBy  *int64     `json:"reviewed_by,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	UsedAt      *time.Time `json:"used_at,omitempty"`
	Notes       string     `json:"notes,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`

	// OrganizationID is set when this row is an invitation INTO an
	// organization rather than a request for platform access. Nil keeps the
	// pre-existing access-request behaviour untouched.
	OrganizationID *int64 `json:"organization_id,omitempty"`
	// RoleName is the org role acceptance confers. Meaningless (and left at
	// its 'member' default) on a platform access request.
	RoleName Role `json:"role_name,omitempty"`
	// InvitedByUserID is the org admin who issued the invitation. Nil on a
	// self-submitted access request, and cleared if that account is deleted.
	InvitedByUserID       *int64     `json:"invited_by_user_id,omitempty"`
	OrganizationName      string     `json:"organization_name,omitempty"`
	TeamIDs               []int64    `json:"team_ids"`
	DeliveryStatus        string     `json:"delivery_status"`
	DeliveryAttempts      int        `json:"delivery_attempts"`
	DeliveryError         string     `json:"delivery_error,omitempty"`
	DeliveredAt           *time.Time `json:"delivered_at,omitempty"`
	AcceptedByUserID      *int64     `json:"accepted_by_user_id,omitempty"`
	AcceptanceCompletedAt *time.Time `json:"acceptance_completed_at,omitempty"`
}

// EmailSender is supplied by infrastructure. Delivery failure never erases the
// invitation; its persisted state lets the organizer retry the same link.
type EmailSender interface {
	SendInvitation(ctx context.Context, invitation Invite) error
}

// IsOrganizationInvite reports whether this row invites into an organization.
func (i Invite) IsOrganizationInvite() bool {
	return i.OrganizationID != nil && *i.OrganizationID > 0
}

// CreateRequestInput is the validated payload for the public submission
// endpoint.
type CreateRequestInput struct {
	Email string
	Notes string
}

// ApproveInput captures optional admin notes when approving an invite. The
// reviewer id is provided separately by the handler from the auth context.
type ApproveInput struct {
	ExpiresAt *time.Time
	Notes     string
}

// RejectInput captures optional notes when rejecting an invite.
type RejectInput struct {
	Notes string
}

// CreateOrgInviteInput is the validated payload for inviting an address into
// an organization. Unlike a platform access request — which the prospective
// user submits and an admin approves — this is issued BY an org admin and is
// therefore born approved: there is nobody left to approve it.
type CreateOrgInviteInput struct {
	Email            string
	OrganizationID   int64
	Role             Role
	InvitedBy        int64
	ExpiresAt        *time.Time
	OrganizationName string
	TeamIDs          []int64
}

// Errors specific to the organization-invite lifecycle.
var (
	ErrInvalidRole    = errors.New("invite: role must be admin, billing_admin or member")
	ErrInvalidOrg     = errors.New("invite: organization_id is required")
	ErrWrongRecipient = errors.New("invite: this invitation was issued to a different address")
	ErrNotOrgInvite   = errors.New("invite: not an organization invitation")
	ErrInvalidTeams   = errors.New("invite: choose at most 100 distinct positive team IDs")
)

// Validate normalises and validates the CreateOrgInviteInput. An empty role
// defaults to member — the least-privileged choice, so a caller that omits it
// cannot accidentally hand out admin.
func (in *CreateOrgInviteInput) Validate() error {
	email, err := NormalizeEmail(in.Email)
	if err != nil {
		return err
	}
	in.Email = email
	if in.OrganizationID <= 0 {
		return ErrInvalidOrg
	}
	if in.Role == "" {
		in.Role = RoleMember
	}
	if !in.Role.IsValid() {
		return ErrInvalidRole
	}
	if err := ValidateTeamIDs(in.TeamIDs); err != nil {
		return err
	}
	in.OrganizationName = strings.TrimSpace(in.OrganizationName)
	if len(in.OrganizationName) > 255 {
		return ErrInvalidOrg
	}
	return nil
}

func ValidateTeamIDs(ids []int64) error {
	if len(ids) > 100 {
		return ErrInvalidTeams
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return ErrInvalidTeams
		}
		seen[id] = true
	}
	return nil
}

// NormalizeEmail trims whitespace, lowercases, and validates the address.
func NormalizeEmail(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if value == "" {
		return "", ErrInvalidEmail
	}
	if _, err := mail.ParseAddress(value); err != nil {
		return "", ErrInvalidEmail
	}
	return value, nil
}

// Validate normalises and validates the CreateRequestInput.
func (in *CreateRequestInput) Validate() error {
	email, err := NormalizeEmail(in.Email)
	if err != nil {
		return err
	}
	in.Email = email
	in.Notes = strings.TrimSpace(in.Notes)
	return nil
}
