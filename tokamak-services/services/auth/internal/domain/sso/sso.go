// Package sso is an organization's own identity provider: an OIDC or SAML
// connection brokered by the Keycloak realm, bound to email domains the
// organization has proven by DNS (core's verified domains).
//
// Two rules make a connection safe to offer and optional to require:
//
//   - Domain binding. A login brokered through a connection must carry an
//     email on one of the connection's domains. Without it, any organization
//     could configure an IdP that asserts a stranger's address and have
//     Tokamak create, rebind or enroll that account.
//   - Enforcement. An enforced connection is the only way in for its domains;
//     password, emailed-code and social sign-ins are refused for them.
package sso

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	ProtocolOIDC = "oidc"
	ProtocolSAML = "saml"

	// AliasPrefix starts every connection's Keycloak alias. A token whose
	// identity_provider claim carries it was brokered by a connection.
	AliasPrefix    = "tokamak-org-"
	PublicIDPrefix = "sso_"
	// ProvenanceAttribute is the Keycloak user attribute an organization's
	// provider sets, once, on an account it creates: the connection alias.
	// The realm's user profile must declare it with admin-only permissions,
	// so the account's owner can neither see nor change it.
	ProvenanceAttribute = "tokamak_sso_alias"
)

var (
	ErrInvalid  = errors.New("invalid SSO connection")
	ErrNotFound = errors.New("SSO connection not found")
	// ErrDomainTaken: another organization's connection already serves it.
	ErrDomainTaken = errors.New("domain already served by another SSO connection")
	// ErrDomainMismatch: a brokered login asserted an email outside the
	// connection's domains, or arrived through an unknown or disabled one.
	ErrDomainMismatch = errors.New("the identity provider asserted an email outside its organization's verified domains")
	// ErrRequired: the domain's organization requires its own SSO.
	ErrRequired = errors.New("this email domain must sign in with its organization's single sign-on")
	// ErrProvider: Keycloak refused or could not reach the provider metadata.
	ErrProvider = errors.New("identity provider configuration failed")
)

// Connection is one organization's identity provider.
type Connection struct {
	ID              int64
	PublicID        string
	OrganizationID  int64
	Alias           string
	Protocol        string
	DisplayName     string
	MetadataURL     string
	ClientID        string
	Domains         []string
	Enabled         bool
	Enforced        bool
	CreatedByUserID *int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// AliasFor is the Keycloak alias of an organization's connection.
func AliasFor(organizationID int64) string { return fmt.Sprintf("%s%d", AliasPrefix, organizationID) }

// IsConnectionAlias reports whether a token's identity_provider claim names a
// connection rather than a platform provider (google, microsoft).
func IsConnectionAlias(alias string) bool { return strings.HasPrefix(alias, AliasPrefix) }

// HasDomain reports whether domain is one of the connection's.
func (c *Connection) HasDomain(domain string) bool {
	for _, d := range c.Domains {
		if d == domain {
			return true
		}
	}
	return false
}

// EmailDomain returns the lower-cased domain of a single-'@' address, or "".
func EmailDomain(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return ""
	}
	return domain
}

// Store persists connections.
type Store interface {
	GetSSOConnectionByOrganization(ctx context.Context, organizationID int64) (*Connection, error)
	GetSSOConnectionByAlias(ctx context.Context, alias string) (*Connection, error)
	GetSSOConnectionByDomain(ctx context.Context, domain string) (*Connection, error)
	// SaveSSOConnection inserts or updates by organization and replaces the
	// domain set; ErrDomainTaken when a domain belongs to another connection.
	SaveSSOConnection(ctx context.Context, c *Connection) error
	DeleteSSOConnection(ctx context.Context, organizationID int64) error
	RemoveSSODomain(ctx context.Context, organizationID int64, domain string) error
	// RecordSSOAliasDomains appends domains to the alias's append-only
	// history. Save calls it before touching Keycloak, so a provider that
	// exists there is always covered by history even if the policy write
	// never happens.
	RecordSSOAliasDomains(ctx context.Context, alias string, domains []string) error
	// AnySSOProvenance reports whether any connection has ever existed, so a
	// deployment that never used SSO skips the account check entirely.
	AnySSOProvenance(ctx context.Context) (bool, error)
	// SSOAliasDomains returns every domain the alias has ever covered.
	SSOAliasDomains(ctx context.Context, alias string) ([]string, error)
}

// CheckLogin applies both rules to a sign-in. identityProvider is the token's
// identity_provider claim ("" for password and emailed-code sign-ins).
// The lookups return (nil, nil) when nothing matches.
func CheckLogin(ctx context.Context, store Store, email, identityProvider string) error {
	domain := EmailDomain(email)
	if IsConnectionAlias(identityProvider) {
		conn, err := store.GetSSOConnectionByAlias(ctx, identityProvider)
		if err != nil {
			return err
		}
		if conn == nil || !conn.Enabled || domain == "" || !conn.HasDomain(domain) {
			return ErrDomainMismatch
		}
		return nil
	}
	if domain == "" {
		return nil
	}
	conn, err := store.GetSSOConnectionByDomain(ctx, domain)
	if err != nil {
		return err
	}
	if conn != nil && conn.Enabled && conn.Enforced {
		return ErrRequired
	}
	return nil
}

// CheckAccountProvenance holds a realm account to its origin, whatever the
// current login used: for every organization alias the account is linked to
// or was created by (linked and provenance), the address must be on a domain
// that alias's connection has covered. The history is append-only, so
// deleting or replacing the connection, or unlinking the account, cannot
// lift the restriction.
func CheckAccountProvenance(ctx context.Context, store Store, email string, linked, provenance []string) error {
	domain := EmailDomain(email)
	seen := map[string]bool{}
	for _, alias := range append(append([]string{}, linked...), provenance...) {
		if !IsConnectionAlias(alias) || seen[alias] {
			continue
		}
		seen[alias] = true
		allowed, err := store.SSOAliasDomains(ctx, alias)
		if err != nil {
			return err
		}
		ok := false
		for _, d := range allowed {
			if d == domain {
				ok = true
				break
			}
		}
		if !ok {
			return ErrDomainMismatch
		}
	}
	return nil
}
