package contract

import "context"

// OrgInvite is one organization invitation as the invitation store reports it.
//
// Timestamps are RFC 3339 strings rather than time.Time: they cross a service
// boundary as JSON and are only ever rendered, never arithmetic'd, so parsing
// them into a time only to format them again would add a failure mode for no
// gain.
type OrgInvite struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	Status         string `json:"status"`
	Role           string `json:"role"`
	OrganizationID int64  `json:"organization_id"`
	// InviteToken is the single-use bearer credential for acceptance. It is
	// populated on create and deliberately empty everywhere else.
	InviteToken           string  `json:"invite_token,omitempty"`
	InvitedBy             *int64  `json:"invited_by_user_id,omitempty"`
	ExpiresAt             string  `json:"expires_at,omitempty"`
	UsedAt                string  `json:"used_at,omitempty"`
	CreatedAt             string  `json:"created_at"`
	TeamIDs               []int64 `json:"team_ids"`
	DeliveryStatus        string  `json:"delivery_status"`
	DeliveryAttempts      int     `json:"delivery_attempts"`
	DeliveryError         string  `json:"delivery_error,omitempty"`
	DeliveredAt           string  `json:"delivered_at,omitempty"`
	AcceptedByUserID      *int64  `json:"accepted_by_user_id,omitempty"`
	AcceptanceCompletedAt string  `json:"acceptance_completed_at,omitempty"`
}

// OrgInviteCoded is implemented by errors that carry the invitation store's
// stable error code, so handlers can map a failure to a status without
// matching on message text.
//
// Codes: invalid_email, invalid_role, invalid_organization, already_invited,
// already_used, expired, wrong_recipient, not_found.
type OrgInviteCoded interface {
	error
	OrgInviteCode() string
}

// OrgInviteDirectory is the narrow capability the core organization-invite
// handler needs from the invitation store, which lives in the auth service.
//
// The interface lives in contract because the handler sits under
// core/internal/handlers/, which the depguard fence forbids from importing
// core/internal/infra/auth/ — the same reason ImpersonationTokenIssuer exists.
// Wire binds the concrete auth-side client at the composition root.
//
// Note what is NOT here: granting the membership. Auth owns the invitation
// record; core owns the act of joining, because a membership means core's
// roster row AND auth's membership + RBAC rows, and the only path that writes
// all three is the organization service's member upsert with its outbox
// mirror. Acceptance binds the token here; core grants and then records completion.
type OrgInviteDirectory interface {
	// Create issues an invitation. The returned invitation carries its token.
	Create(ctx context.Context, orgID int64, email, role string, invitedBy int64, options OrgInviteOptions) (OrgInvite, error)

	// List returns an organization's invitations, without their tokens.
	List(ctx context.Context, orgID int64) ([]OrgInvite, error)

	// Revoke withdraws an invitation. orgID is enforced by the store, so an id
	// belonging to another organization cannot be revoked by guessing it.
	Revoke(ctx context.Context, orgID int64, id string) error

	// Lookup previews an invitation without consuming it.
	Lookup(ctx context.Context, token string) (OrgInvite, error)

	// Accept binds consumption to the recipient. Interrupted grants can be
	// resumed by that same user; completed grants must never be replayed.
	Accept(ctx context.Context, token, email string, userID int64) (OrgInvite, error)
	Complete(ctx context.Context, token string, userID int64) error
	UpdateTeams(ctx context.Context, orgID int64, id string, teamIDs []int64) (OrgInvite, error)
	Deliver(ctx context.Context, orgID int64, id string) (OrgInvite, error)
}

// OrgInviteOptions carries org-validated presentation and team selection.
type OrgInviteOptions struct {
	OrganizationName string
	TeamIDs          []int64
}
