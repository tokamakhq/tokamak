// Package orgdomain owns an organization's verified email domains: the proof
// that an organization controls a domain before anything trusts that domain on
// its behalf. Email-domain auto-join reads only verified rows with auto_join
// set (organizationrepo.ListOrganizationsByEmailDomain), so an organization
// can no longer enroll the users of a domain it merely typed in.
//
// Proof is a DNS TXT record: `_tokamak-verification.<domain>` (or the domain
// apex) carrying `tokamak-domain-verification=<token>`. A verified domain
// belongs to one organization at a time (a partial unique index),
// and is re-checked periodically; a record that stays missing past the grace
// period returns the domain to pending and stops auto-join. Members already
// enrolled are kept either way: removing or losing a domain never removes
// anyone.
package orgdomain

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

const (
	StatusPending  = "pending"
	StatusVerified = "verified"

	MethodDNSTXT = "dns_txt"
	// MethodLegacy marks a domain carried over from the earlier-schema allow-list.
	// It was never proven; it is trusted because a platform operator or the
	// org had set it before verification existed. Proving it by DNS turns it
	// into dns_txt.
	MethodLegacy = "legacy"

	PublicIDPrefix = "odom_"
	// RecordLabel is the label the TXT record lives under.
	RecordLabel = "_tokamak-verification"
	// RecordPrefix prefixes the token inside the TXT value.
	RecordPrefix = "tokamak-domain-verification="
)

var (
	ErrInvalid        = errors.New("invalid domain")
	ErrNotFound       = errors.New("domain not found")
	ErrExists         = errors.New("domain already added")
	ErrClaimed        = errors.New("domain verified by another organization")
	ErrPublic         = errors.New("public email provider domains cannot be claimed")
	ErrNotVerified    = errors.New("domain is not verified")
	ErrNotEligible    = errors.New("this organization cannot claim domains")
	ErrDNSMismatch    = errors.New("verification record not found")
	ErrDNSUnavailable = errors.New("DNS lookup failed")
)

// Domain is one organization's claim on one email domain.
type Domain struct {
	ID              uint
	PublicID        string
	OrganizationID  uint
	Domain          string
	Status          string
	Method          string
	Token           string
	AutoJoin        bool
	CreatedByUserID *uint
	VerifiedAt      *time.Time
	LastCheckedAt   *time.Time
	LastCheckError  string
	FailingSince    *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Verified reports whether the claim is proven (or carried over).
func (d *Domain) Verified() bool { return d != nil && d.Status == StatusVerified }

// RecordName is the DNS name the org publishes the TXT record under.
func (d *Domain) RecordName() string { return RecordLabel + "." + d.Domain }

// RecordValue is the TXT value that proves the claim.
func (d *Domain) RecordValue() string { return RecordPrefix + d.Token }

// Store persists domain claims. Implementations must map a violation of the
// one-verified-owner index to ErrClaimed and of (organization, domain)
// uniqueness to ErrExists.
type Store interface {
	ListDomains(ctx context.Context, organizationID uint) ([]Domain, error)
	GetDomain(ctx context.Context, organizationID uint, publicID string) (*Domain, error)
	CreateDomain(ctx context.Context, domain *Domain) error
	DomainVerifiedElsewhere(ctx context.Context, domain string, organizationID uint) (bool, error)
	MarkDomainVerified(ctx context.Context, id uint, method string, at time.Time) error
	// RecordDomainCheck and UnverifyDomain write only while the row's
	// last_checked_at still equals observed (the value the lookup started
	// from) and report whether they did, so a stale result is discarded.
	RecordDomainCheck(ctx context.Context, id uint, observed *time.Time, at time.Time, checkErr string, failingSince *time.Time) (bool, error)
	UnverifyDomain(ctx context.Context, id uint, observed *time.Time, at time.Time, reason string) (bool, error)
	SetDomainAutoJoin(ctx context.Context, id uint, autoJoin bool) error
	DeleteDomain(ctx context.Context, id uint) error
	ListDomainsDueForRecheck(ctx context.Context, checkedBefore time.Time, limit int) ([]Domain, error)
	// WithOrganizationDomainLock runs fn in a transaction holding an
	// exclusive per-organization lock. Removal, revocation and SSO saves take
	// it, so none of them acts on a verified-domain set another is changing.
	WithOrganizationDomainLock(ctx context.Context, organizationID uint, fn func(ctx context.Context) error) error
}

// OrganizationReader answers the eligibility questions about the owning org.
type OrganizationReader interface {
	// DomainClaimEligible reports whether the organization exists, is not
	// archived and is not a personal account.
	DomainClaimEligible(ctx context.Context, organizationID uint) (bool, error)
}

// DomainReleaser drops a domain from everything else that trusts it for the
// organization (its SSO connection) before the domain stops being verified.
type DomainReleaser interface {
	ReleaseDomain(ctx context.Context, organizationID uint, domain string) error
}

// Resolver is the slice of net.Resolver verification needs.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// NewResolver returns the system resolver, or one that sends every query to
// server (host:port) when it is set — for split-horizon deployments and local
// stacks that serve test zones.
func NewResolver(server string) Resolver {
	server = strings.TrimSpace(server)
	if server == "" {
		return net.DefaultResolver
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, server)
		},
	}
}
