package orgprovisioning

import (
	"context"
	"errors"

	"github.com/rs/zerolog"

	"tokamak/core/internal/domain/organization"
)

var (
	ErrOnboardingIneligible = errors.New("account is not eligible for customer onboarding")
	ErrUserHasOrganizations = errors.New("orgprovisioning: user already belongs to an organization")
	ErrProvisioningDisabled = errors.New("orgprovisioning: personal-org provisioning is disabled on auth")
)

type IntentRequester interface {
	EnsureIntentForUser(ctx context.Context, userID uint) (Intent, error)
}

type OrgLister interface {
	ListOrganizationsForUser(ctx context.Context, userID uint) ([]organization.OrganizationMembershipView, error)
}

const (
	PersonalOrgPending     = "pending"
	PersonalOrgActive      = "active"
	PersonalOrgFailed      = "failed"
	PersonalOrgUnavailable = "unavailable"
)

type PersonalOrgStatus struct {
	State            string `json:"state"`
	IntentID         string `json:"intent_id,omitempty"`
	OrganizationID   uint   `json:"organization_id,omitempty"`
	BillingSubjectID string `json:"billing_subject_id,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

type BootstrapService struct {
	enabled bool
	orgs    OrgLister
	intents IntentRequester
	log     zerolog.Logger
}

func NewBootstrapService(enabled bool, orgs OrgLister, intents IntentRequester, log zerolog.Logger) *BootstrapService {
	return &BootstrapService{enabled: enabled, orgs: orgs, intents: intents, log: log}
}

func (b *BootstrapService) Enabled() bool {
	return b != nil && b.enabled && b.orgs != nil && b.intents != nil
}

func (b *BootstrapService) EnsurePersonalOrg(ctx context.Context, userID uint) (*PersonalOrgStatus, error) {
	if !b.Enabled() || userID == 0 {
		return &PersonalOrgStatus{State: PersonalOrgUnavailable}, nil
	}
	memberships, err := b.orgs.ListOrganizationsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	intent, err := b.intents.EnsureIntentForUser(ctx, userID)
	switch {
	case errors.Is(err, ErrUserHasOrganizations):
		return &PersonalOrgStatus{State: PersonalOrgUnavailable}, nil
	case err != nil:
		return nil, err
	}
	status := statusOf(intent)
	if status.State == PersonalOrgActive {
		mirrored := make(map[uint]OnboardingMembership, len(intent.Memberships))
		for _, membership := range intent.Memberships {
			mirrored[membership.ID] = membership
		}
		personal, exists := mirrored[intent.OrganizationID]
		if !exists || !personal.IsPersonal || personal.Role != "owner" {
			status.State = PersonalOrgPending
		}
		corePersonal := false
		for _, membership := range memberships {
			role := string(membership.Role)
			if owner := membership.Organization.OwnerID; owner != nil && *owner == userID {
				role = "owner"
				corePersonal = corePersonal || membership.Organization.ID == intent.OrganizationID && membership.Organization.IsPersonal
			}
			if mirror, exists := mirrored[membership.Organization.ID]; !exists || mirror.Role != role {
				status.State = PersonalOrgPending
			}
		}
		if !corePersonal {
			status.State = PersonalOrgPending
		}
	}
	return status, nil
}

func statusOf(intent Intent) *PersonalOrgStatus {
	out := &PersonalOrgStatus{
		IntentID:         intent.ID,
		OrganizationID:   intent.OrganizationID,
		BillingSubjectID: intent.BillingSubjectID,
	}
	switch intent.State {
	case StateActive:
		out.State = PersonalOrgActive
	case StateFailed, StateBlocked, StateAbandoned:
		out.State = PersonalOrgFailed
		out.Reason = string(intent.Reason)
	default:
		out.State = PersonalOrgPending
	}
	return out
}
