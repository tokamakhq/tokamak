package application

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"tokamak/auth/internal/domain/mcpgrant"
	"tokamak/auth/internal/domain/rbac"
	"tokamak/contract"
	"tokamak/contract/insightsaccess"
)

type MCPClient struct {
	ID           string   `json:"id"`
	RedirectURIs []string `json:"redirect_uris"`
}

type MCPConfig struct {
	PublicURL string
	AppURL    string
	Clients   []MCPClient
}

type MCPService struct {
	store  mcpgrant.Store
	config MCPConfig
	// applications reports a registered application id (appaccess); nil
	// when none are registered.
	applications func(string) bool
}

// SetApplications installs the registered-application check service tokens
// are issued against.
func (s *MCPService) SetApplications(known func(string) bool) {
	if s != nil {
		s.applications = known
	}
}

type MCPAuthorizeRequest struct {
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	ResponseType        string `json:"response_type"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Resource            string `json:"resource"`
	Scope               string `json:"scope"`
	State               string `json:"state"`
	OrganizationID      int64  `json:"organization_id"`
}

type MCPTokenRequest struct {
	GrantType    string
	ClientID     string
	Resource     string
	Code         string
	RedirectURI  string
	CodeVerifier string
	RefreshToken string
}

type MCPTokenResponse struct {
	UserID         int64  `json:"-"`
	AccessToken    string `json:"access_token"`
	TokenType      string `json:"token_type"`
	ExpiresIn      int    `json:"expires_in"`
	RefreshToken   string `json:"refresh_token"`
	Scope          string `json:"scope"`
	Email          string `json:"user_email"`
	OrganizationID int64  `json:"organization_id"`
	GrantID        string `json:"grant_id"`
}

var mcpVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func NewMCPService(store mcpgrant.Store, config MCPConfig) (*MCPService, error) {
	config.PublicURL = strings.TrimRight(config.PublicURL, "/")
	config.AppURL = strings.TrimRight(config.AppURL, "/")
	if config.PublicURL != "" || config.AppURL != "" {
		for _, raw := range []string{config.PublicURL, config.AppURL} {
			parsed, err := url.Parse(raw)
			if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") || !mcpSecureURL(parsed) {
				return nil, mcpgrant.ErrInvalidRequest
			}
		}
	}
	seen := map[string]bool{"tokamak-cli": true}
	for _, client := range config.Clients {
		if client.ID == "" || len(client.ID) > 128 || seen[client.ID] || len(client.RedirectURIs) == 0 {
			return nil, mcpgrant.ErrInvalidRequest
		}
		seen[client.ID] = true
		for _, raw := range client.RedirectURIs {
			parsed, err := url.Parse(raw)
			if err != nil || parsed.Host == "" || !mcpSecureURL(parsed) || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
				return nil, mcpgrant.ErrInvalidRequest
			}
		}
	}
	return &MCPService{store: store, config: config}, nil
}

func mcpSecureURL(parsed *url.URL) bool {
	return parsed.Scheme == "https" || (parsed.Scheme == "http" && (parsed.Hostname() == "127.0.0.1" || parsed.Hostname() == "localhost" || parsed.Hostname() == "::1"))
}

func (s *MCPService) Configured() bool {
	return s != nil && s.store != nil && s.config.PublicURL != "" && s.config.AppURL != ""
}

func (s *MCPService) Cleanup(ctx context.Context) error {
	if !s.Configured() {
		return nil
	}
	return s.store.CleanupMCPGrants(ctx, time.Now().UTC())
}
func (s *MCPService) Resource() string  { return s.config.PublicURL + insightsaccess.Endpoint }
func (s *MCPService) PublicURL() string { return s.config.PublicURL }
func (s *MCPService) AppURL() string    { return s.config.AppURL }

// ValidateAuthorization checks an authorization request. organization_id is
// optional here: a standard MCP client never sends one, and the member picks
// the organization on the consent page. Approval (Authorize) requires it.
func (s *MCPService) ValidateAuthorization(ctx context.Context, req MCPAuthorizeRequest) error {
	if !s.Configured() {
		return mcpgrant.ErrUnavailable
	}
	req.Scope = MCPRequestedScope(req.Scope)
	if req.ResponseType != "code" || req.CodeChallengeMethod != "S256" || !ValidCodeChallenge(req.CodeChallenge) || req.Resource != s.Resource() || len(req.State) < 16 || len(req.State) > 512 || req.OrganizationID < 0 || !insightsaccess.ValidScopes(strings.Fields(req.Scope)) {
		return mcpgrant.ErrInvalidRequest
	}
	valid, err := s.validRedirect(ctx, req.ClientID, req.RedirectURI)
	if err != nil {
		return err
	}
	if !valid {
		return mcpgrant.ErrInvalidRequest
	}
	return nil
}

// registeredClient reports whether clientID names a dynamically registered
// client: neither Tokamak's CLI nor an operator-configured client, and in the
// shape Register issues. Validation, approval and exchange classify a client
// through it alone, so a configured id in that shape stays a configured
// client everywhere.
func (s *MCPService) registeredClient(clientID string) bool {
	if clientID == "tokamak-cli" {
		return false
	}
	for _, client := range s.config.Clients {
		if client.ID == clientID {
			return false
		}
	}
	return ValidRegisteredClientID(clientID)
}

func (s *MCPService) validRedirect(ctx context.Context, clientID, raw string) (bool, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(raw, "#") || parsed.Opaque != "" {
		return false, nil
	}
	if clientID == "tokamak-cli" {
		port, err := strconv.Atoi(parsed.Port())
		return err == nil && port > 0 && port <= 65535 && parsed.Scheme == "http" && parsed.Hostname() == "127.0.0.1" && parsed.Path == "/callback" && parsed.RawQuery == "", nil
	}
	for _, client := range s.config.Clients {
		if client.ID == clientID {
			// Configured redirect URIs carry no query (NewMCPService).
			return slices.Contains(client.RedirectURIs, raw), nil
		}
	}
	if !s.registeredClient(clientID) {
		return false, nil
	}
	client, err := s.store.MCPClient(ctx, clientID)
	if errors.Is(err, mcpgrant.ErrNotFound) {
		// A registration that expired (or never existed): invalid_client,
		// so the MCP client knows to register again rather than retry.
		return false, mcpgrant.ErrInvalidClient
	}
	if err != nil {
		return false, mcpgrant.ErrUnavailable
	}
	for _, registered := range client.RedirectURIs {
		if registered == raw || loopbackRedirectMatches(registered, parsed) {
			return true, nil
		}
	}
	return false, nil
}

// MCPCallback appends OAuth response parameters to a validated redirect URI.
// A registered query is kept byte for byte (RFC 6749 §3.1.2); registration
// refuses one that names a response parameter, so nothing collides.
func MCPCallback(redirectURI string, params url.Values) string {
	redirect, err := url.Parse(redirectURI)
	if err != nil {
		return ""
	}
	if redirect.RawQuery != "" {
		redirect.RawQuery += "&" + params.Encode()
	} else {
		redirect.RawQuery = params.Encode()
	}
	return redirect.String()
}

// DefaultMCPScope is what a client that names no scope asks for: usage and
// insights, never generated summaries, which a client must request itself.
const DefaultMCPScope = insightsaccess.UsageRead + " " + insightsaccess.InsightsRead

// MCPRequestedScope applies DefaultMCPScope to an absent or blank scope. A
// scope that is present is kept as sent and validated as such.
func MCPRequestedScope(scope string) string {
	if strings.TrimSpace(scope) == "" {
		return DefaultMCPScope
	}
	return scope
}

func (s *MCPService) Authorize(ctx context.Context, userID int64, req MCPAuthorizeRequest) (string, error) {
	req.Scope = MCPRequestedScope(req.Scope)
	if err := s.ValidateAuthorization(ctx, req); err != nil {
		return "", err
	}
	if req.OrganizationID <= 0 {
		return "", mcpgrant.ErrInvalidRequest
	}
	settings, err := s.OrganizationSettings(ctx, userID, req.OrganizationID)
	if err != nil {
		return "", err
	}
	if !settings.Enabled {
		return "", mcpgrant.ErrDisabled
	}
	code, err := mcpSecret("tmcp_code_")
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	// A registered client's use is recorded in the grant's transaction
	// (CreateMCPGrant): only an approval that creates a grant extends the
	// registration's retention, and a client cleaned up since validation
	// gets no grant.
	grant := mcpgrant.Grant{RegisteredClient: s.registeredClient(req.ClientID), ID: uuid.NewString(), UserID: userID, OrganizationID: req.OrganizationID, ClientID: req.ClientID, Scopes: strings.Fields(req.Scope), Resource: req.Resource, RedirectURI: req.RedirectURI, CodeHash: mcpHash(code), CodeChallenge: req.CodeChallenge, CodeExpiresAt: now.Add(5 * time.Minute), CreatedAt: now, ExpiresAt: now.Add(30 * 24 * time.Hour)}
	if err := s.store.CreateMCPGrant(ctx, grant); err != nil {
		return "", err
	}
	return MCPCallback(req.RedirectURI, url.Values{"code": {code}, "state": {req.State}, "iss": {s.PublicURL()}}), nil
}

func (s *MCPService) Exchange(ctx context.Context, req MCPTokenRequest) (MCPTokenResponse, error) {
	if !s.Configured() {
		return MCPTokenResponse{}, mcpgrant.ErrUnavailable
	}
	if req.Resource != s.Resource() || req.ClientID == "" {
		return MCPTokenResponse{}, mcpgrant.ErrInvalidRequest
	}
	exchange := mcpgrant.Exchange{ClientID: req.ClientID, Resource: req.Resource}
	switch req.GrantType {
	case "authorization_code":
		if !mcpVerifierPattern.MatchString(req.CodeVerifier) || !validMCPSecret(req.Code, "tmcp_code_") {
			return MCPTokenResponse{}, mcpgrant.ErrInvalidRequest
		}
		if valid, err := s.validRedirect(ctx, req.ClientID, req.RedirectURI); err != nil {
			return MCPTokenResponse{}, err
		} else if !valid {
			return MCPTokenResponse{}, mcpgrant.ErrInvalidRequest
		}
		challenge := sha256.Sum256([]byte(req.CodeVerifier))
		exchange.Hash, exchange.Challenge, exchange.RedirectURI = mcpHash(req.Code), base64.RawURLEncoding.EncodeToString(challenge[:]), req.RedirectURI
	case "refresh_token":
		if !validMCPSecret(req.RefreshToken, "tmcp_refresh_") {
			return MCPTokenResponse{}, mcpgrant.ErrInvalidGrant
		}
		if s.registeredClient(req.ClientID) {
			if _, err := s.store.MCPClient(ctx, req.ClientID); errors.Is(err, mcpgrant.ErrNotFound) {
				return MCPTokenResponse{}, mcpgrant.ErrInvalidClient
			} else if err != nil {
				return MCPTokenResponse{}, mcpgrant.ErrUnavailable
			}
		}
		exchange.Hash, exchange.Refresh = mcpHash(req.RefreshToken), true
	default:
		return MCPTokenResponse{}, mcpgrant.ErrInvalidRequest
	}
	access, err := mcpSecret("tmcp_access_")
	if err != nil {
		return MCPTokenResponse{}, err
	}
	refresh, err := mcpSecret("tmcp_refresh_")
	if err != nil {
		return MCPTokenResponse{}, err
	}
	now := time.Now().UTC()
	grant, err := s.store.ExchangeMCPGrant(ctx, exchange, mcpgrant.Tokens{AccessHash: mcpHash(access), RefreshHash: mcpHash(refresh), AccessExpiresAt: now.Add(15 * time.Minute), Now: now})
	if err != nil {
		return MCPTokenResponse{}, err
	}
	if s.registeredClient(grant.ClientID) {
		// Best effort: a use keeps the registration from cleanup. The grant
		// itself is already issued; a failure here must not undo it.
		_, _ = s.store.TouchMCPClient(ctx, grant.ClientID, now)
	}
	expires := min(900, int(grant.ExpiresAt.Sub(now).Seconds()))
	return MCPTokenResponse{UserID: grant.UserID, AccessToken: access, TokenType: "Bearer", ExpiresIn: expires, RefreshToken: refresh, Scope: strings.Join(grant.Scopes, " "), Email: grant.Email, OrganizationID: grant.OrganizationID, GrantID: grant.ID}, nil
}

func (s *MCPService) Resolve(ctx context.Context, token string) (mcpgrant.Identity, error) {
	if !s.Configured() {
		return mcpgrant.Identity{}, mcpgrant.ErrUnavailable
	}
	if !validMCPSecret(token, "tmcp_access_") {
		return mcpgrant.Identity{}, mcpgrant.ErrInvalidGrant
	}
	return s.store.ResolveMCPAccess(ctx, mcpHash(token), s.Resource(), time.Now().UTC())
}

func (s *MCPService) List(ctx context.Context, userID, organizationID int64) ([]mcpgrant.Grant, error) {
	if s == nil || s.store == nil {
		return nil, mcpgrant.ErrUnavailable
	}
	if userID <= 0 || organizationID <= 0 {
		return nil, mcpgrant.ErrInvalidRequest
	}
	return s.store.ListMCPGrants(ctx, userID, organizationID)
}

func (s *MCPService) Revoke(ctx context.Context, userID int64, grantID string) error {
	if s == nil || s.store == nil {
		return mcpgrant.ErrUnavailable
	}
	if _, err := uuid.Parse(grantID); err != nil || userID <= 0 {
		return mcpgrant.ErrInvalidRequest
	}
	return s.store.RevokeMCPGrant(ctx, userID, grantID, time.Now().UTC())
}

func (s *MCPService) OrganizationSettings(ctx context.Context, userID, orgID int64) (mcpgrant.OrganizationSettings, error) {
	if s == nil || s.store == nil {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrUnavailable
	}
	if userID <= 0 || orgID <= 0 {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrInvalidRequest
	}
	return s.store.MCPOrganizationSettings(ctx, userID, orgID)
}

func (s *MCPService) SetOrganizationSettings(ctx context.Context, userID, orgID int64, enabled bool, snapshot rbac.Snapshot) (mcpgrant.OrganizationSettings, error) {
	if userID <= 0 || orgID <= 0 || snapshot.UserID != uint(userID) {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}, OrganizationID: orgID}
	if allowed, _ := rbac.Allows(snapshot, request, []string{mcpgrant.ManagePermission}); !allowed {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	if _, err := s.OrganizationSettings(ctx, userID, orgID); err != nil {
		return mcpgrant.OrganizationSettings{}, err
	}
	return s.store.SetMCPOrganizationSettings(ctx, userID, orgID, enabled)
}

// SetLegacyEmailActor turns the legacy email actor path on or off. It takes
// org.admin at that organization.
func (s *MCPService) SetLegacyEmailActor(ctx context.Context, userID, orgID int64, on bool, snapshot rbac.Snapshot) (mcpgrant.OrganizationSettings, error) {
	if userID <= 0 || orgID <= 0 || snapshot.UserID != uint(userID) {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}, OrganizationID: orgID}
	if allowed, _ := rbac.Allows(snapshot, request, []string{mcpgrant.ManagePermission}); !allowed {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	return s.store.SetMCPLegacyEmailActor(ctx, userID, orgID, on)
}

// SetIdentityDomains replaces the organization's identity domains. Like the
// MCP switch, it takes org.admin at that organization: the list decides which
// addresses a service token may treat as one person there.
func (s *MCPService) SetIdentityDomains(ctx context.Context, userID, orgID int64, domains []string, snapshot rbac.Snapshot) (mcpgrant.OrganizationSettings, error) {
	if userID <= 0 || orgID <= 0 || snapshot.UserID != uint(userID) {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	request := contract.AuthorizationCheckRequest{Scope: contract.ScopeRef{Kind: contract.ScopeOrg, ID: orgID}, OrganizationID: orgID}
	if allowed, _ := rbac.Allows(snapshot, request, []string{mcpgrant.ManagePermission}); !allowed {
		return mcpgrant.OrganizationSettings{}, mcpgrant.ErrForbidden
	}
	normalized, err := mcpgrant.NormalizeIdentityDomains(domains)
	if err != nil {
		return mcpgrant.OrganizationSettings{}, err
	}
	return s.store.SetMCPIdentityDomains(ctx, userID, orgID, normalized)
}

func mcpSecret(prefix string) (string, error) {
	var bytes [32]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(bytes[:]), nil
}

func validMCPSecret(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(value, prefix))
	return err == nil && len(decoded) == 32
}

func mcpHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}
