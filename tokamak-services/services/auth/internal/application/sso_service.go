package application

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/sso"
	"tokamak/auth/internal/infrastructure/keycloakdir"
)

// SSOProvider is the Keycloak admin surface a connection needs.
type SSOProvider interface {
	ImportProviderDocument(ctx context.Context, providerID string, document []byte) (map[string]string, error)
	GetIdentityProvider(ctx context.Context, alias string) (*keycloakdir.IdentityProvider, error)
	SaveIdentityProvider(ctx context.Context, idp keycloakdir.IdentityProvider) error
	DeleteIdentityProvider(ctx context.Context, alias string) error
	EnsureIdentityProviderMapper(ctx context.Context, m keycloakdir.IdentityProviderMapper) error
	EnsureIdentityProviderClaim(ctx context.Context) error
	FederatedIdentities(ctx context.Context, userID string) ([]string, error)
	UserAttribute(ctx context.Context, userID, name string) ([]string, error)
	UserProfileAttribute(ctx context.Context, name string) (*keycloakdir.UserProfileAttribute, error)
}

// MetadataFetcher reads a provider document from a tenant-supplied URL and
// vets the URLs the provider will have Keycloak call (infrastructure/ssofetch).
type MetadataFetcher interface {
	Fetch(ctx context.Context, rawURL string) ([]byte, error)
	CheckURL(ctx context.Context, rawURL string) error
}

// backchannelKeys are provider config entries Keycloak itself calls during a
// login (as opposed to URLs it only sends the browser to). They come from a
// tenant's document, so they get the same destination check as the document.
// Back-channel logout and SAML artifact resolution, the other two server-side
// calls a provider can ask for, are switched off in Save.
var backchannelKeys = []string{"tokenUrl", "userInfoUrl", "jwksUrl"}

// SSOService manages organization identity providers (domain/sso). Core
// calls it after checking the caller is the organization's admin and every
// domain is DNS-verified for that organization; auth trusts those two facts
// and owns everything Keycloak-side.
type SSOService struct {
	store       sso.Store
	provider    SSOProvider
	fetcher     MetadataFetcher
	realmIssuer string
}

// NewSSOService wires the service. realmIssuer is the realm's public issuer
// (http://host/realms/<realm>); broker endpoints hang off it. provider may be
// nil when Keycloak is not configured: reads and checks still work, writes
// answer ErrProvider.
func NewSSOService(store sso.Store, provider SSOProvider, fetcher MetadataFetcher, realmIssuer string) *SSOService {
	return &SSOService{store: store, provider: provider, fetcher: fetcher, realmIssuer: strings.TrimRight(realmIssuer, "/")}
}

// SSOInput is a connection as an organization admin submits it.
type SSOInput struct {
	Protocol     string   `json:"protocol"`
	DisplayName  string   `json:"display_name"`
	MetadataURL  string   `json:"metadata_url"`
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"`
	Domains      []string `json:"domains"`
	Enabled      bool     `json:"enabled"`
	Enforced     bool     `json:"enforced"`
	ActorUserID  int64    `json:"actor_user_id"`
}

// ServiceProviderInfo is what the organization registers at its IdP.
type ServiceProviderInfo struct {
	RedirectURI string `json:"redirect_uri"`
	EntityID    string `json:"entity_id"`
	ACSURL      string `json:"acs_url"`
	MetadataURL string `json:"metadata_url"`
}

// ServiceProvider returns the broker endpoints for an organization.
func (s *SSOService) ServiceProvider(organizationID int64) ServiceProviderInfo {
	endpoint := s.realmIssuer + "/broker/" + sso.AliasFor(organizationID) + "/endpoint"
	return ServiceProviderInfo{RedirectURI: endpoint, EntityID: s.realmIssuer, ACSURL: endpoint, MetadataURL: endpoint + "/descriptor"}
}

// Get returns the organization's connection, or (nil, nil).
func (s *SSOService) Get(ctx context.Context, organizationID int64) (*sso.Connection, error) {
	return s.store.GetSSOConnectionByOrganization(ctx, organizationID)
}

func normalizeSSOInput(in *SSOInput) error {
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	if in.Protocol != sso.ProtocolOIDC && in.Protocol != sso.ProtocolSAML {
		return fmt.Errorf("%w: protocol must be oidc or saml", sso.ErrInvalid)
	}
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.DisplayName == "" {
		in.DisplayName = "Single sign-on"
	}
	if len(in.DisplayName) > 120 {
		return fmt.Errorf("%w: display name is longer than 120 characters", sso.ErrInvalid)
	}
	in.MetadataURL = strings.TrimSpace(in.MetadataURL)
	parsed, err := url.Parse(in.MetadataURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return fmt.Errorf("%w: metadata URL must be an absolute http(s) URL", sso.ErrInvalid)
	}
	in.ClientID = strings.TrimSpace(in.ClientID)
	if in.Protocol == sso.ProtocolOIDC && in.ClientID == "" {
		return fmt.Errorf("%w: an OIDC connection needs a client ID", sso.ErrInvalid)
	}
	seen := map[string]bool{}
	var domains []string
	for _, d := range in.Domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || seen[d] {
			continue
		}
		if strings.ContainsAny(d, "@/ ") || !strings.Contains(d, ".") {
			return fmt.Errorf("%w: %q is not a domain", sso.ErrInvalid, d)
		}
		seen[d] = true
		domains = append(domains, d)
	}
	if len(domains) == 0 {
		return fmt.Errorf("%w: choose at least one verified domain", sso.ErrInvalid)
	}
	sort.Strings(domains)
	in.Domains = domains
	return nil
}

// Save creates or replaces the organization's connection: it checks no other
// connection serves the domains, has Keycloak import the provider metadata,
// writes the brokered provider and its mappers, and records the policy.
func (s *SSOService) Save(ctx context.Context, organizationID int64, in SSOInput) (*sso.Connection, error) {
	if organizationID <= 0 {
		return nil, fmt.Errorf("%w: organization is required", sso.ErrInvalid)
	}
	if err := normalizeSSOInput(&in); err != nil {
		return nil, err
	}
	if s.provider == nil {
		return nil, fmt.Errorf("%w: Keycloak is not configured for this deployment", sso.ErrProvider)
	}
	for _, d := range in.Domains {
		other, err := s.store.GetSSOConnectionByDomain(ctx, d)
		if err != nil {
			return nil, err
		}
		if other != nil && other.OrganizationID != organizationID {
			return nil, fmt.Errorf("%w: %s", sso.ErrDomainTaken, d)
		}
	}
	existing, err := s.store.GetSSOConnectionByOrganization(ctx, organizationID)
	if err != nil {
		return nil, err
	}
	alias := sso.AliasFor(organizationID)
	current, err := s.provider.GetIdentityProvider(ctx, alias)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
	}
	if in.Protocol == sso.ProtocolOIDC && in.ClientSecret == "" &&
		(current == nil || current.ProviderID != sso.ProtocolOIDC || current.Config["clientSecret"] == "") {
		return nil, fmt.Errorf("%w: an OIDC connection needs a client secret", sso.ErrInvalid)
	}
	if s.fetcher == nil {
		return nil, fmt.Errorf("%w: no metadata fetcher is configured", sso.ErrProvider)
	}
	document, err := s.fetcher.Fetch(ctx, in.MetadataURL)
	if err != nil {
		return nil, fmt.Errorf("%w: could not read the provider metadata: %w", sso.ErrProvider, err)
	}
	config, err := s.provider.ImportProviderDocument(ctx, in.Protocol, document)
	if err != nil {
		return nil, fmt.Errorf("%w: could not read the provider metadata: %w", sso.ErrProvider, err)
	}
	for _, key := range backchannelKeys {
		if v := strings.TrimSpace(config[key]); v != "" {
			if err := s.fetcher.CheckURL(ctx, v); err != nil {
				return nil, fmt.Errorf("%w: the provider's %s is not allowed: %w", sso.ErrInvalid, key, err)
			}
		}
	}
	// Keycloak must not call the tenant's servers on its own beyond the
	// checked back-channel URLs: no metadata re-fetch, no back-channel
	// logout (logoutUrl stays a browser redirect), no SAML artifact binding.
	delete(config, "metadataDescriptorUrl")
	delete(config, "artifactResolutionServiceUrl")
	config["useMetadataDescriptorUrl"] = "false"
	config["backchannelSupported"] = "false"
	config["artifactBindingResponse"] = "false"
	config["syncMode"] = "FORCE"
	switch in.Protocol {
	case sso.ProtocolOIDC:
		config["clientId"] = in.ClientID
		if in.ClientSecret != "" {
			config["clientSecret"] = in.ClientSecret
		} else {
			// Keycloak returns the stored secret masked and keeps it when the
			// mask is written back.
			config["clientSecret"] = current.Config["clientSecret"]
		}
		config["clientAuthMethod"] = "client_secret_post"
		config["defaultScope"] = "openid email profile"
		config["pkceEnabled"] = "true"
		config["pkceMethod"] = "S256"
		// The address typed at Tokamak's sign-in is passed on, so the person
		// is not asked for it again.
		config["loginHint"] = "true"
	case sso.ProtocolSAML:
		config["nameIDPolicyFormat"] = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
		config["principalType"] = "SUBJECT"
		config["postBindingResponse"] = "true"
	}
	idp := keycloakdir.IdentityProvider{
		Alias: alias, DisplayName: in.DisplayName, ProviderID: in.Protocol, Enabled: in.Enabled,
		// Emails are trusted because auth binds every login through this
		// alias to the connection's DNS-verified domains (sso.CheckLogin).
		TrustEmail: true, HideOnLogin: true, FirstBrokerLoginFlowAlias: "first broker login", Config: config,
	}
	// History first: from here on a provider may exist in Keycloak, and an
	// account it creates must meet the provenance check (which is skipped
	// while history is empty) even if this request dies before the policy is
	// written.
	if err := s.store.RecordSSOAliasDomains(ctx, alias, in.Domains); err != nil {
		return nil, err
	}
	if err := s.provider.EnsureIdentityProviderClaim(ctx); err != nil {
		return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
	}
	if err := s.checkProvenanceAttribute(ctx); err != nil {
		return nil, err
	}
	if current != nil && current.ProviderID != in.Protocol {
		// Keycloak cannot change a provider's type in place. Replacing it
		// drops the links of people who signed in through the old protocol;
		// their next sign-in links again through first-broker login.
		if err := s.provider.DeleteIdentityProvider(ctx, alias); err != nil {
			return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
		}
	}
	if err := s.provider.SaveIdentityProvider(ctx, idp); err != nil {
		return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
	}
	// Stamp every account this provider creates with its alias, once (IMPORT),
	// so the account stays bound to the connection's domains after the
	// connection is deleted or replaced or the link removed.
	if err := s.provider.EnsureIdentityProviderMapper(ctx, keycloakdir.IdentityProviderMapper{
		Name: "tokamak provenance", IdentityProviderAlias: alias, IdentityProviderMapper: "hardcoded-attribute-idp-mapper",
		Config: map[string]string{"attribute": sso.ProvenanceAttribute, "attribute.value": alias, "syncMode": "IMPORT"},
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
	}
	if in.Protocol == sso.ProtocolSAML {
		for _, attr := range []struct{ name, user string }{{"email", "email"}, {"firstName", "firstName"}, {"lastName", "lastName"}} {
			if err := s.provider.EnsureIdentityProviderMapper(ctx, keycloakdir.IdentityProviderMapper{
				Name: "tokamak " + attr.user, IdentityProviderAlias: alias, IdentityProviderMapper: "saml-user-attribute-idp-mapper",
				Config: map[string]string{"attribute.name": attr.name, "user.attribute": attr.user, "syncMode": "INHERIT"},
			}); err != nil {
				return nil, fmt.Errorf("%w: %w", sso.ErrProvider, err)
			}
		}
	}
	conn := &sso.Connection{
		PublicID: sso.PublicIDPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")[:16], OrganizationID: organizationID,
		Alias: alias, Protocol: in.Protocol, DisplayName: in.DisplayName, MetadataURL: in.MetadataURL, ClientID: in.ClientID,
		Domains: in.Domains, Enabled: in.Enabled, Enforced: in.Enforced,
	}
	if in.ActorUserID > 0 {
		actor := in.ActorUserID
		conn.CreatedByUserID = &actor
	}
	if err := s.store.SaveSSOConnection(ctx, conn); err != nil {
		if existing == nil && !errors.Is(err, context.Canceled) {
			// Do not leave a provider behind that no policy covers.
			_ = s.provider.DeleteIdentityProvider(context.WithoutCancel(ctx), alias)
		}
		return nil, err
	}
	return s.store.GetSSOConnectionByOrganization(ctx, organizationID)
}

// Delete removes the provider from Keycloak and the policy from auth.
// Accounts created through it keep their Tokamak and Keycloak records.
func (s *SSOService) Delete(ctx context.Context, organizationID int64) error {
	conn, err := s.store.GetSSOConnectionByOrganization(ctx, organizationID)
	if err != nil {
		return err
	}
	if conn == nil {
		return sso.ErrNotFound
	}
	if s.provider != nil {
		if err := s.provider.DeleteIdentityProvider(ctx, conn.Alias); err != nil {
			return fmt.Errorf("%w: %w", sso.ErrProvider, err)
		}
	}
	return s.store.DeleteSSOConnection(ctx, organizationID)
}

// RemoveDomain drops a domain core no longer considers verified for the
// organization. A connection left with none is disabled, in Keycloak too.
func (s *SSOService) RemoveDomain(ctx context.Context, organizationID int64, domain string) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if err := s.store.RemoveSSODomain(ctx, organizationID, domain); err != nil {
		return err
	}
	conn, err := s.store.GetSSOConnectionByOrganization(ctx, organizationID)
	if err != nil || conn == nil || conn.Enabled || s.provider == nil {
		return err
	}
	idp, err := s.provider.GetIdentityProvider(ctx, conn.Alias)
	if err != nil || idp == nil || !idp.Enabled {
		return err
	}
	idp.Enabled = false
	return s.provider.SaveIdentityProvider(ctx, *idp)
}

// Discover returns the enabled connection serving email's domain, or nil.
func (s *SSOService) Discover(ctx context.Context, email string) (*sso.Connection, error) {
	domain := sso.EmailDomain(email)
	if domain == "" {
		return nil, nil
	}
	conn, err := s.store.GetSSOConnectionByDomain(ctx, domain)
	if err != nil || conn == nil || !conn.Enabled {
		return nil, err
	}
	return conn, nil
}

// CheckLogin applies the connection rules to a sign-in (sso.CheckLogin).
func (s *SSOService) CheckLogin(ctx context.Context, email, identityProvider string) error {
	if s == nil {
		return nil
	}
	return sso.CheckLogin(ctx, s.store, email, identityProvider)
}

// checkProvenanceAttribute refuses a save unless the realm user profile
// declares sso.ProvenanceAttribute and only administrators may edit it.
// Keycloak drops an undeclared attribute without an error, and one its owner
// can edit proves nothing.
func (s *SSOService) checkProvenanceAttribute(ctx context.Context) error {
	attr, err := s.provider.UserProfileAttribute(ctx, sso.ProvenanceAttribute)
	if err != nil {
		return fmt.Errorf("%w: cannot read the realm user profile: %w", sso.ErrProvider, err)
	}
	if attr == nil {
		return fmt.Errorf("%w: the realm user profile does not declare the %s attribute", sso.ErrProvider, sso.ProvenanceAttribute)
	}
	for _, who := range attr.Permissions.Edit {
		if who != "admin" {
			return fmt.Errorf("%w: the realm user profile lets %q edit the %s attribute; only admin may", sso.ErrProvider, who, sso.ProvenanceAttribute)
		}
	}
	return nil
}

// CheckAccountProvenance holds a realm account (Keycloak user id = token
// subject) to the domains of every organization provider that created it or
// that it is linked to (sso.CheckAccountProvenance). It costs Keycloak calls,
// so the store runs it only when a subject is new to Tokamak or its email
// changed, and it is skipped while no connection has ever existed. When
// Keycloak cannot answer, the login is refused rather than trusted.
func (s *SSOService) CheckAccountProvenance(ctx context.Context, subject, email string) error {
	if s == nil {
		return nil
	}
	any, err := s.store.AnySSOProvenance(ctx)
	if err != nil || !any {
		return err
	}
	if s.provider == nil {
		return fmt.Errorf("%w: cannot read the account's origin", sso.ErrProvider)
	}
	links, err := s.provider.FederatedIdentities(ctx, subject)
	if err != nil {
		return fmt.Errorf("%w: cannot read the account's provider links: %w", sso.ErrProvider, err)
	}
	origin, err := s.provider.UserAttribute(ctx, subject, sso.ProvenanceAttribute)
	if err != nil {
		return fmt.Errorf("%w: cannot read the account's origin: %w", sso.ErrProvider, err)
	}
	return sso.CheckAccountProvenance(ctx, s.store, email, links, origin)
}
