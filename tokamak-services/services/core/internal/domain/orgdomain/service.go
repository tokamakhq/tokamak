package orgdomain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/google/uuid"
)

// DefaultFailureGrace is how long a verified domain's record may stay missing
// before the domain returns to pending. DNS edits and provider outages are
// routine; three days covers a weekend.
const DefaultFailureGrace = 72 * time.Hour

const lookupTimeout = 10 * time.Second

// Service manages an organization's domain claims.
type Service struct {
	store        Store
	orgs         OrganizationReader
	resolver     Resolver
	failureGrace time.Duration
	now          func() time.Time
	releaser     DomainReleaser
}

// SetDomainReleaser wires the SSO side; nil leaves domains unshared.
func (s *Service) SetDomainReleaser(r DomainReleaser) {
	if s != nil {
		s.releaser = r
	}
}

func (s *Service) release(ctx context.Context, d *Domain) error {
	if s.releaser == nil {
		return nil
	}
	return s.releaser.ReleaseDomain(ctx, d.OrganizationID, d.Domain)
}

// NewService builds the service. failureGrace <= 0 uses DefaultFailureGrace.
func NewService(store Store, orgs OrganizationReader, resolver Resolver, failureGrace time.Duration) *Service {
	if failureGrace <= 0 {
		failureGrace = DefaultFailureGrace
	}
	if resolver == nil {
		resolver = NewResolver("")
	}
	return &Service{store: store, orgs: orgs, resolver: resolver, failureGrace: failureGrace, now: time.Now}
}

// List returns the organization's claims, verified first.
func (s *Service) List(ctx context.Context, organizationID uint) ([]Domain, error) {
	return s.store.ListDomains(ctx, organizationID)
}

// Add records a pending claim and its verification token. It refuses public
// mailbox providers, personal or archived organizations, and domains another
// organization has already verified.
func (s *Service) Add(ctx context.Context, organizationID, actorUserID uint, raw string) (*Domain, error) {
	name, err := Normalize(raw)
	if err != nil {
		return nil, err
	}
	if IsPublicProvider(name) {
		return nil, ErrPublic
	}
	if err := s.requireEligible(ctx, organizationID); err != nil {
		return nil, err
	}
	taken, err := s.store.DomainVerifiedElsewhere(ctx, name, organizationID)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, ErrClaimed
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	d := &Domain{
		PublicID:       PublicIDPrefix + strings.ReplaceAll(uuid.New().String(), "-", "")[:16],
		OrganizationID: organizationID,
		Domain:         name,
		Status:         StatusPending,
		Method:         MethodDNSTXT,
		Token:          token,
	}
	if actorUserID > 0 {
		id := actorUserID
		d.CreatedByUserID = &id
	}
	if err := s.store.CreateDomain(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

// Verify looks the TXT record up now. A found record verifies the claim
// (ErrClaimed if another organization won the race). A missing one is recorded
// on the row and returned as ErrDNSMismatch or ErrDNSUnavailable with the row,
// so the caller can show what was checked. On a DNS-verified claim a failed
// check counts toward the grace period exactly like a scheduled one, so
// checking by hand can never postpone the loss of verification.
func (s *Service) Verify(ctx context.Context, organizationID uint, publicID string) (*Domain, error) {
	d, err := s.store.GetDomain(ctx, organizationID, publicID)
	if err != nil {
		return nil, err
	}
	if err := s.requireEligible(ctx, organizationID); err != nil {
		return d, err
	}
	now := s.now()
	if checkErr := s.lookup(ctx, d); checkErr != nil {
		if _, err := s.applyFailure(ctx, d, now, checkErr); err != nil {
			return d, err
		}
		if fresh, err := s.store.GetDomain(ctx, organizationID, publicID); err == nil {
			d = fresh
		}
		return d, checkErr
	}
	if d.Verified() && d.Method == MethodDNSTXT {
		if _, err := s.store.RecordDomainCheck(ctx, d.ID, d.LastCheckedAt, now, "", nil); err != nil {
			return d, err
		}
	} else if err := s.store.MarkDomainVerified(ctx, d.ID, MethodDNSTXT, now); err != nil {
		return d, err
	}
	return s.store.GetDomain(ctx, organizationID, publicID)
}

// SetAutoJoin switches email-domain auto-join for a verified claim.
func (s *Service) SetAutoJoin(ctx context.Context, organizationID uint, publicID string, autoJoin bool) (*Domain, error) {
	d, err := s.store.GetDomain(ctx, organizationID, publicID)
	if err != nil {
		return nil, err
	}
	if autoJoin && !d.Verified() {
		return nil, ErrNotVerified
	}
	if err := s.store.SetDomainAutoJoin(ctx, d.ID, autoJoin); err != nil {
		return nil, err
	}
	d.AutoJoin = autoJoin
	return d, nil
}

// Remove deletes the claim, after releasing it from the organization's SSO
// connection. Members it enrolled keep their membership. It holds the
// organization's domain lock, so an SSO save cannot re-attach the domain
// between the release and the delete.
func (s *Service) Remove(ctx context.Context, organizationID uint, publicID string) error {
	return s.store.WithOrganizationDomainLock(ctx, organizationID, func(ctx context.Context) error {
		d, err := s.store.GetDomain(ctx, organizationID, publicID)
		if err != nil {
			return err
		}
		if err := s.release(ctx, d); err != nil {
			return err
		}
		return s.store.DeleteDomain(ctx, d.ID)
	})
}

// WithDomainLock runs fn holding the organization's domain lock — the lock
// Remove and un-verification take — so a caller that reads the verified
// domains and acts on them (an SSO save) sees no domain disappear meanwhile.
func (s *Service) WithDomainLock(ctx context.Context, organizationID uint, fn func(ctx context.Context) error) error {
	return s.store.WithOrganizationDomainLock(ctx, organizationID, fn)
}

// RecheckStats summarizes one re-verification pass.
type RecheckStats struct {
	Checked    int
	Passed     int
	Failing    int
	Unverified int
}

// RecheckDue re-verifies up to limit DNS-proven domains not checked since
// interval ago. A failure starts (or continues) the grace clock; one that
// outlasts the grace returns the domain to pending and turns auto-join off.
func (s *Service) RecheckDue(ctx context.Context, interval time.Duration, limit int) (RecheckStats, error) {
	var stats RecheckStats
	now := s.now()
	due, err := s.store.ListDomainsDueForRecheck(ctx, now.Add(-interval), limit)
	if err != nil {
		return stats, err
	}
	for i := range due {
		d := &due[i]
		stats.Checked++
		checkErr := s.lookup(ctx, d)
		if checkErr == nil {
			stats.Passed++
			if _, err := s.store.RecordDomainCheck(ctx, d.ID, d.LastCheckedAt, now, "", nil); err != nil {
				return stats, err
			}
			continue
		}
		outcome, err := s.applyFailure(ctx, d, now, checkErr)
		if err != nil {
			return stats, err
		}
		switch outcome {
		case failureUnverified:
			stats.Unverified++
		case failureRecorded:
			stats.Failing++
		default:
			// values not listed above need no handling here
		}
	}
	return stats, nil
}

type failureOutcome int

const (
	failureStale failureOutcome = iota
	failureRecorded
	failureUnverified
)

// applyFailure records a failed lookup on a claim. A pending or legacy claim
// only stores the error. A DNS-verified claim starts or continues its grace
// clock and, once the clock passes the grace, returns to pending. Every write
// is conditional on the row still having the last_checked_at this lookup
// started from, so a lookup that finishes after a newer check — a successful
// re-verification in particular — changes nothing (failureStale).
func (s *Service) applyFailure(ctx context.Context, d *Domain, now time.Time, checkErr error) (failureOutcome, error) {
	if !d.Verified() || d.Method != MethodDNSTXT {
		applied, err := s.store.RecordDomainCheck(ctx, d.ID, d.LastCheckedAt, now, checkErr.Error(), d.FailingSince)
		if err != nil || !applied {
			return failureStale, err
		}
		return failureRecorded, nil
	}
	since := now
	if d.FailingSince != nil {
		since = *d.FailingSince
	}
	if now.Sub(since) >= s.failureGrace {
		return s.revoke(ctx, d, now, since, checkErr)
	}
	applied, err := s.store.RecordDomainCheck(ctx, d.ID, d.LastCheckedAt, now, checkErr.Error(), &since)
	if err != nil || !applied {
		return failureStale, err
	}
	return failureRecorded, nil
}

// revoke returns a DNS-verified claim to pending under the organization's
// domain lock. SSO stops trusting the domain first; if that cannot be done
// now, the claim stays verified with the failure recorded and is retried.
func (s *Service) revoke(ctx context.Context, d *Domain, now, since time.Time, checkErr error) (failureOutcome, error) {
	outcome := failureStale
	err := s.store.WithOrganizationDomainLock(ctx, d.OrganizationID, func(ctx context.Context) error {
		current, err := s.store.GetDomain(ctx, d.OrganizationID, d.PublicID)
		if err != nil || !current.Verified() || !sameInstant(current.LastCheckedAt, d.LastCheckedAt) {
			return nil // removed, already pending, or checked again since
		}
		if err := s.release(ctx, d); err != nil {
			applied, recErr := s.store.RecordDomainCheck(ctx, d.ID, d.LastCheckedAt, now, "could not release from single sign-on: "+err.Error(), &since)
			if recErr == nil && applied {
				outcome = failureRecorded
			}
			return recErr
		}
		reason := fmt.Sprintf("verification record missing since %s: %s", since.UTC().Format(time.RFC3339), checkErr)
		applied, err := s.store.UnverifyDomain(ctx, d.ID, d.LastCheckedAt, now, reason)
		if err == nil && applied {
			outcome = failureUnverified
		}
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return failureStale, nil
	}
	return outcome, err
}

func sameInstant(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

func (s *Service) requireEligible(ctx context.Context, organizationID uint) error {
	ok, err := s.orgs.DomainClaimEligible(ctx, organizationID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotEligible
	}
	return nil
}

// lookup checks the dedicated label first, then the apex. A definitive "no
// such record" on both is ErrDNSMismatch; anything else is ErrDNSUnavailable.
func (s *Service) lookup(ctx context.Context, d *Domain) error {
	want := d.RecordValue()
	var unavailable error
	for _, name := range []string{d.RecordName(), d.Domain} {
		lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		// Fully qualified: a relative name would also be tried under the
		// resolver's search domains, and a server refusing those turns a
		// plain "no such record" into a lookup failure.
		records, err := s.resolver.LookupTXT(lctx, name+".")
		cancel()
		if err != nil {
			var dnsErr *net.DNSError
			if (!errors.As(err, &dnsErr) || !dnsErr.IsNotFound) && unavailable == nil {
				unavailable = err
			}
			continue
		}
		for _, r := range records {
			if strings.TrimSpace(r) == want {
				return nil
			}
		}
	}
	if unavailable != nil {
		return fmt.Errorf("%w: %w", ErrDNSUnavailable, unavailable)
	}
	return fmt.Errorf("%w: no TXT record %q at %s", ErrDNSMismatch, want, d.RecordName())
}

func newToken() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
