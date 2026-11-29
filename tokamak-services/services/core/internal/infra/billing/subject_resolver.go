package billing

import (
	"context"
	"fmt"
	"sync"

	"tokamak/core/internal/domain/billingadmission"
	"tokamak/core/internal/domain/billingbreaker"
	"tokamak/core/internal/domain/billingroute"
	"tokamak/core/internal/domain/organization"
)

// OrgReader is the narrow read the subject resolver needs. Declared here rather
// than taking organization.Store whole so the resolver's dependency is one method
// wide and a test can satisfy it in three lines.
type OrgReader interface {
	GetOrganizationByID(ctx context.Context, id uint) (*organization.Organization, error)
}

// SubjectResolver translates the verified numeric organization id into the A0
// BS-1 billing subject id, once, at the admission boundary (BS-3).
//
// IT CACHES FOREVER, and that is exact rather than eventual. BS-1 makes the
// subject id immutable and BS-13 forbids a rename from touching it, so the
// mapping (numeric id -> public id) cannot change for the life of the row. The
// usual cache hazard — serving a value that has since changed — is not reachable
// here, which is why there is no TTL to tune and no staleness window to reason
// about.
//
// What it deliberately does NOT cache is a miss. An organization that does not
// exist yet is the A0 provisioning state (PP-2): the row may appear a moment
// later, and caching its absence would keep answering "not provisioned" after it
// arrived.
type SubjectResolver struct {
	orgs OrgReader

	mu    sync.RWMutex
	cache map[int64]string
}

var _ billingadmission.SubjectResolver = (*SubjectResolver)(nil)

// NewSubjectResolver builds the resolver.
func NewSubjectResolver(orgs OrgReader) *SubjectResolver {
	return &SubjectResolver{orgs: orgs, cache: map[int64]string{}}
}

// ErrSubjectUnresolvable means the principal's organization does not resolve to a
// billing subject.
//
// It is a sentinel because the gate answers it with the A0 PP-2 refusal
// (503 principal_provisioning) rather than a generic failure, and because the two
// readings of a missing org are opposite: "this deployment has no orgs" (proceed
// unbilled) and "this principal is mid-provisioning" (fail closed and retry). Only
// the caller knows which, from the activation ceiling.
var ErrSubjectUnresolvable = fmt.Errorf("billing: the principal's organization has no billing subject")

// BillingSubject returns the immutable subject id for an organization.
func (r *SubjectResolver) BillingSubject(ctx context.Context, organizationID int64) (string, error) {
	if r == nil || r.orgs == nil {
		// NOT ErrSubjectUnresolvable. That sentinel means "this credential carries no
		// organization", which is the plan §4.7 unbound-principal row and earns an
		// exemption from billing. A missing reader is a WIRING failure, and letting it
		// borrow the exemption would serve every request unbilled the moment the
		// dependency went missing.
		return "", fmt.Errorf("billing: no organization reader is configured, so no billing " +
			"subject can be resolved")
	}
	if organizationID <= 0 {
		// A zero org id is an UNBOUND principal (plan §4.7's "legacy unbound key"
		// row), not an error in the resolver. The sentinel lets the gate apply that
		// row's rule — free only, excluded from enrolment — rather than reporting an
		// internal failure for a request the pre-billing system served.
		return "", fmt.Errorf("%w: the principal carries no organization id", ErrSubjectUnresolvable)
	}

	r.mu.RLock()
	cached, ok := r.cache[organizationID]
	r.mu.RUnlock()
	if ok {
		return cached, nil
	}

	org, err := r.orgs.GetOrganizationByID(ctx, uint(organizationID))
	if err != nil {
		return "", fmt.Errorf("billing: resolve billing subject for organization %d: %w",
			organizationID, err)
	}
	if org == nil || org.PublicID == "" {
		// Also NOT the unbound-principal sentinel: the credential DOES name an
		// organization, and that organization either does not exist or has no public
		// id. Both are provisioning states (A0 PP-2), not "this key predates org
		// binding", so they must fail closed rather than take the exemption.
		return "", fmt.Errorf("billing: organization %d does not resolve to a billing subject",
			organizationID)
	}

	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[int64]string{}
	}
	r.cache[organizationID] = org.PublicID
	r.mu.Unlock()
	return org.PublicID, nil
}

// BreakerGate adapts the overage breaker to the coordinator's one-question port.
//
// The adapter exists so the DOMAIN packages stay independent of each other:
// billingadmission asks a three-string question and billingbreaker owns a durable
// store, a read cache and an ops surface, and wiring one to the other directly
// would put all of that on the admission path's dependency graph for the sake of a
// boolean.
type BreakerGate struct {
	breaker *billingbreaker.Breaker
}

var _ billingadmission.BreakerGate = (*BreakerGate)(nil)

// NewBreakerGate wraps a breaker.
func NewBreakerGate(b *billingbreaker.Breaker) *BreakerGate { return &BreakerGate{breaker: b} }

// Tripped implements billingadmission.BreakerGate.
func (g *BreakerGate) Tripped(ctx context.Context, k billingadmission.BreakerKey) (bool, error) {
	if g == nil || g.breaker == nil {
		// No breaker wired: nothing has ever been tripped, so there is nothing to
		// fail closed about. The error return exists for UNKNOWN state, not for
		// absence.
		return false, nil
	}
	return g.breaker.Tripped(ctx, billingbreaker.Key{
		Producer:       billingroute.Producer(k.Producer),
		Provider:       k.Provider,
		PricingVersion: k.PricingVersion,
	})
}
