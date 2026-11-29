package orgprovisioning

import (
	"context"
	"errors"
	"fmt"

	"tokamak/core/internal/domain/organization"
)

// OrgServiceProvisioner adapts the organization service onto OrgProvisioner.
//
// It lives here rather than in infra because it touches nothing outside the
// domain: the org service already owns creation, the public_id mint and the
// owner grant. Keeping it domain-side also means the driver's port stays
// narrow — two methods — instead of the driver depending on the whole
// organization service surface.
type OrgServiceProvisioner struct {
	orgs *organization.Service
}

var _ OrgProvisioner = (*OrgServiceProvisioner)(nil)

func NewOrgServiceProvisioner(orgs *organization.Service) *OrgServiceProvisioner {
	if orgs == nil {
		return nil
	}
	return &OrgServiceProvisioner{orgs: orgs}
}

// EnsurePersonalOrg delegates to the org service, whose idempotency keys are
// the intent-named org, then the intent-derived slug, then the owner's existing
// personal org (see organization/personal_org.go).
//
// It translates the domain's ErrPersonalOrgIncomplete into the driver's
// ErrOrgIncomplete so the driver can tell "no row exists" from "the row exists
// but its sync work did not finish" — the two demand opposite handling under
// PP-5.
func (p *OrgServiceProvisioner) EnsurePersonalOrg(ctx context.Context, intentID string, ownerUserID uint, knownOrgID uint) (OrgView, error) {
	if p == nil || p.orgs == nil {
		return OrgView{}, ErrProvisionerUnavailable
	}
	org, err := p.orgs.EnsurePersonalOrganization(ctx, intentID, ownerUserID, knownOrgID)
	if err != nil {
		if errors.Is(err, organization.ErrPersonalOrgIncomplete) {
			return viewOf(org), fmt.Errorf("%w: %w", ErrOrgIncomplete, err)
		}
		return OrgView{}, err
	}
	return viewOf(org), nil
}

// OrgByID reads core's own row for PP-3's read-back.
func (p *OrgServiceProvisioner) OrgByID(ctx context.Context, orgID uint) (OrgView, bool, error) {
	if p == nil || p.orgs == nil {
		return OrgView{}, false, ErrProvisionerUnavailable
	}
	org, err := p.orgs.FindOrganization(ctx, orgID)
	if err != nil {
		return OrgView{}, false, err
	}
	if org == nil {
		return OrgView{}, false, nil
	}
	return viewOf(org), true, nil
}

func viewOf(org *organization.Organization) OrgView {
	if org == nil {
		return OrgView{}
	}
	return OrgView{
		ID:               org.ID,
		BillingSubjectID: org.PublicID,
		Archived:         org.IsArchived(),
	}
}
