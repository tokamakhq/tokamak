package invite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
)

// Service handles invite business logic
type Service struct {
	repo    Repository
	baseURL func() string
}

// NewService creates a new invite service. baseURL is a provider rather than
// a captured string because OAUTH_FRONTEND_URL is hot-reloadable: the DI
// layer injects a config.Runtime() read so invite links follow the current
// setting without a restart (and this domain package stays config-free).
func NewService(repo Repository, baseURL func() string) *Service {
	return &Service{
		repo:    repo,
		baseURL: baseURL,
	}
}

// base resolves the current frontend base URL, normalized without a trailing
// slash. Trimming happens per call because the underlying value can change.
func (s *Service) base() string {
	if s.baseURL == nil {
		return ""
	}
	return strings.TrimSuffix(s.baseURL(), "/")
}

// generateToken creates a secure random token for invites
func generateToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// GetUserRole determines the role based on email or invite status
func (s *Service) GetUserRole(ctx context.Context, email string) UserRole {
	if IsInternalEmail(email) {
		return RoleInternal
	}

	invite, err := s.repo.GetByEmail(ctx, email)
	if err == nil && invite != nil && invite.Status == StatusApproved {
		return RoleInvitedUser
	}

	return RoleInvitedUser
}

// CreateRequest creates a new invite request
func (s *Service) CreateRequest(ctx context.Context, req CreateInviteRequest) (*InviteRequest, error) {
	email := strings.ToLower(strings.TrimSpace(req.Email))

	existing, err := s.repo.GetByEmail(ctx, email)
	if err == nil && existing != nil {
		if existing.Status == StatusRejected {
			existing.Status = StatusPending
			existing.RequestedAt = time.Now()
			existing.ReviewedAt = nil
			existing.ReviewedBy = ""
			existing.InviteToken = ""
			existing.Notes = ""
			if err := s.repo.Update(ctx, existing); err != nil {
				return nil, err
			}
			return existing, nil
		}
		return nil, ErrInviteAlreadyExists
	}

	invite := &InviteRequest{
		ID:          uuid.New().String(),
		Email:       email,
		Status:      StatusPending,
		RequestedAt: time.Now(),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	if err := s.repo.Create(ctx, invite); err != nil {
		return nil, err
	}

	log.Info().
		Str("invite_id", invite.ID).
		Str("email", email).
		Msg("New invite request created")

	return invite, nil
}

// Approve approves an invite request and generates an invite token
func (s *Service) Approve(ctx context.Context, id string, adminID string, req ApproveInviteRequest) (*InviteRequest, error) {
	invite, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if invite == nil {
		return nil, ErrInviteNotFound
	}

	token, err := generateToken()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	invite.Status = StatusApproved
	invite.InviteToken = token
	invite.ReviewedAt = &now
	invite.ReviewedBy = adminID
	invite.Notes = req.Notes
	invite.UpdatedAt = now

	// Default to a 14-day expiry (336h) when admin doesn't specify. The audit
	// flagged "expires_at defaults to never" — an approved invite token that
	// never expires is a long-lived credential we can't easily revoke. 14
	// days is generous for normal onboarding, short enough to limit blast
	// radius if the email is compromised. Admins can still pass ExpiresIn
	// to override (including a deliberately long horizon for slow rollouts).
	expiresIn := req.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = DefaultInviteExpiryHours
	}
	expiresAt := now.Add(time.Duration(expiresIn) * time.Hour)
	invite.ExpiresAt = &expiresAt

	if err := s.repo.Update(ctx, invite); err != nil {
		return nil, err
	}

	log.Info().
		Str("invite_id", id).
		Str("email", invite.Email).
		Str("admin_id", adminID).
		Msg("Invite request approved")

	return invite, nil
}

// Reject rejects an invite request
func (s *Service) Reject(ctx context.Context, id string, adminID string, req RejectInviteRequest) (*InviteRequest, error) {
	invite, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if invite == nil {
		return nil, ErrInviteNotFound
	}

	now := time.Now()
	invite.Status = StatusRejected
	invite.ReviewedAt = &now
	invite.ReviewedBy = adminID
	invite.Notes = req.Notes
	invite.UpdatedAt = now

	if err := s.repo.Update(ctx, invite); err != nil {
		return nil, err
	}

	log.Info().
		Str("invite_id", id).
		Str("email", invite.Email).
		Str("admin_id", adminID).
		Msg("Invite request rejected")

	return invite, nil
}

// ValidateToken validates an invite token and returns the invite if valid
func (s *Service) ValidateToken(ctx context.Context, token string) (*InviteRequest, error) {
	invite, err := s.repo.GetByToken(ctx, token)
	if err != nil {
		return nil, err
	}
	if invite == nil {
		return nil, ErrInvalidToken
	}

	if invite.Status != StatusApproved {
		return nil, ErrInvalidToken
	}

	if invite.IsExpired() {
		return nil, ErrInviteExpired
	}

	if invite.IsUsed() {
		return nil, ErrInviteAlreadyUsed
	}

	return invite, nil
}

// MarkAsUsed marks an invite as used
func (s *Service) MarkAsUsed(ctx context.Context, id string) error {
	invite, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return err
	}
	if invite == nil {
		return ErrInviteNotFound
	}

	now := time.Now()
	invite.UsedAt = &now
	invite.UpdatedAt = now

	if err := s.repo.Update(ctx, invite); err != nil {
		return err
	}

	log.Info().
		Str("invite_id", id).
		Str("email", invite.Email).
		Msg("Invite marked as used")

	return nil
}

// GetByID retrieves an invite by ID
func (s *Service) GetByID(ctx context.Context, id string) (*InviteRequest, error) {
	return s.repo.GetByID(ctx, id)
}

// GetByEmail retrieves an invite by email
func (s *Service) GetByEmail(ctx context.Context, email string) (*InviteRequest, error) {
	return s.repo.GetByEmail(ctx, strings.ToLower(strings.TrimSpace(email)))
}

// List retrieves invites with filters
func (s *Service) List(ctx context.Context, req ListInvitesRequest) (*ListInvitesResponse, error) {
	if req.Limit <= 0 {
		req.Limit = 20
	}
	if req.Limit > 100 {
		req.Limit = 100
	}

	invites, total, err := s.repo.List(ctx, req)
	if err != nil {
		return nil, err
	}

	responses := make([]InviteResponse, len(invites))
	for i, inv := range invites {
		responses[i] = inv.ToResponse(s.base())
	}

	return &ListInvitesResponse{
		Invites: responses,
		Total:   total,
		Limit:   req.Limit,
		Offset:  req.Offset,
		HasMore: int64(req.Offset+len(invites)) < total,
	}, nil
}

// CountPending returns the count of pending invites
func (s *Service) CountPending(ctx context.Context) (int64, error) {
	return s.repo.CountPending(ctx)
}

// Delete removes an invite request
func (s *Service) Delete(ctx context.Context, id string) error {
	return s.repo.Delete(ctx, id)
}

// GetBaseURL returns the base URL for invite links
func (s *Service) GetBaseURL() string {
	return s.base()
}

// HasApprovedInvite checks if the given email has an approved invite.
// Implements the middlewares.InviteChecker interface.
func (s *Service) HasApprovedInvite(ctx context.Context, email string) bool {
	inv, err := s.repo.GetByEmail(ctx, strings.ToLower(strings.TrimSpace(email)))
	if err != nil || inv == nil {
		return false
	}
	return inv.Status == StatusApproved
}
