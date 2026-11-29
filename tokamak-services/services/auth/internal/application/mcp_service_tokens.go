package application

import (
	"context"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/contract/insightsaccess"
)

// MCPServiceTokenInput is a token request after HTTP decoding. Permissions
// are the caller's permissions at the organization among the ones a token may
// convey.
type MCPServiceTokenInput struct {
	OrganizationID int64
	ActorID        int64
	Name           string
	Scopes         []string
	ExpiresInDays  int
	Permissions    []string
	// ApplicationID issues the token to a registered application, which
	// may then act for members who delegated to it.
	ApplicationID string
}

// CreateServiceToken issues an MCP service token and returns its one-time
// secret. A token never conveys more than its issuer holds at issue time.
func (s *MCPService) CreateServiceToken(ctx context.Context, in MCPServiceTokenInput) (mcpgrant.ServiceToken, string, error) {
	if !s.Configured() {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrUnavailable
	}
	if in.OrganizationID <= 0 || in.ActorID <= 0 {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrInvalidRequest
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > mcpgrant.MaxServiceTokenName || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrServiceTokenName
	}
	days := in.ExpiresInDays
	if days == 0 {
		days = mcpgrant.DefaultServiceTokenDays
	}
	if days < 1 || days > mcpgrant.MaxServiceTokenDays {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrServiceTokenExpiry
	}
	scopes := slices.Clone(in.Scopes)
	slices.Sort(scopes)
	if !insightsaccess.ValidServiceScopes(scopes) {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrServiceTokenScope
	}
	for _, permission := range insightsaccess.ServicePermissions(scopes) {
		if !slices.Contains(in.Permissions, permission) {
			return mcpgrant.ServiceToken{}, "", mcpgrant.ErrServiceTokenIssuer
		}
	}
	if in.ApplicationID != "" && (s.applications == nil || !s.applications(in.ApplicationID)) {
		return mcpgrant.ServiceToken{}, "", mcpgrant.ErrInvalidRequest
	}
	secret, err := mcpSecret(insightsaccess.ServiceTokenPrefix)
	if err != nil {
		return mcpgrant.ServiceToken{}, "", err
	}
	now := time.Now().UTC()
	token, err := s.store.CreateMCPServiceToken(ctx, mcpgrant.ServiceToken{
		ID: uuid.NewString(), OrganizationID: in.OrganizationID, Name: name, Scopes: scopes,
		TokenHash: mcpHash(secret), CreatedBy: in.ActorID, CreatedAt: now, ExpiresAt: now.Add(time.Duration(days) * 24 * time.Hour),
		ApplicationID: in.ApplicationID,
	})
	if err != nil {
		return mcpgrant.ServiceToken{}, "", err
	}
	return token, secret, nil
}

// ListServiceTokens lists an organization's tokens.
func (s *MCPService) ListServiceTokens(ctx context.Context, organizationID int64) ([]mcpgrant.ServiceToken, error) {
	if s == nil || s.store == nil {
		return nil, mcpgrant.ErrUnavailable
	}
	if organizationID <= 0 {
		return nil, mcpgrant.ErrInvalidRequest
	}
	return s.store.ListMCPServiceTokens(ctx, organizationID)
}

// RevokeServiceToken revokes one of an organization's tokens. Revocation
// stays available while MCP is off or the deployment has no MCP endpoint.
func (s *MCPService) RevokeServiceToken(ctx context.Context, organizationID int64, tokenID string, actorID int64) error {
	if s == nil || s.store == nil {
		return mcpgrant.ErrUnavailable
	}
	if _, err := uuid.Parse(tokenID); err != nil || organizationID <= 0 {
		return mcpgrant.ErrServiceTokenNotFound
	}
	return s.store.RevokeMCPServiceToken(ctx, organizationID, tokenID, actorID)
}

// ResolveService answers a live service token presented on the MCP resource.
func (s *MCPService) ResolveService(ctx context.Context, token string) (mcpgrant.ServiceIdentity, error) {
	if !s.Configured() {
		return mcpgrant.ServiceIdentity{}, mcpgrant.ErrUnavailable
	}
	if !validMCPSecret(token, insightsaccess.ServiceTokenPrefix) {
		return mcpgrant.ServiceIdentity{}, mcpgrant.ErrInvalidGrant
	}
	return s.store.ResolveMCPServiceToken(ctx, mcpHash(token), time.Now().UTC())
}

// ResolveServiceMember answers the member a live service token was asked to
// act for, by the email its trusted caller sent, in the token's organization.
func (s *MCPService) ResolveServiceMember(ctx context.Context, identity mcpgrant.ServiceIdentity, email string) (mcpgrant.ServiceMember, error) {
	email = insightsaccess.NormalizeEmail(email)
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email || len(email) > 254 {
		return mcpgrant.ServiceMember{}, mcpgrant.ErrServiceMember
	}
	return s.store.ResolveMCPServiceMember(ctx, identity.Token.OrganizationID, email)
}

// IsServiceToken reports whether a bearer has the service-token shape.
func IsServiceToken(token string) bool {
	return strings.HasPrefix(token, insightsaccess.ServiceTokenPrefix)
}

// LegacyEmailActor reports whether the organization still accepts a member
// named by email.
func (s *MCPService) LegacyEmailActor(ctx context.Context, organizationID int64) (bool, error) {
	return s.store.MCPLegacyEmailActor(ctx, organizationID)
}

// ResolveDelegatedMember answers the member an application's token acts for
// by account id, under that member's live delegation.
func (s *MCPService) ResolveDelegatedMember(ctx context.Context, identity mcpgrant.ServiceIdentity, accountID string) (mcpgrant.DelegatedMember, error) {
	if identity.Token.ApplicationID == "" || !insightsaccess.ValidAccountID(accountID) {
		return mcpgrant.DelegatedMember{}, mcpgrant.ErrDelegation
	}
	return s.store.ResolveDelegatedMember(ctx, identity.Token.OrganizationID, identity.Token.ApplicationID, accountID, time.Now().UTC())
}
