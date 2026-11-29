package application

import (
	"context"
	"errors"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/orgprovisioning"
)

var ErrUserHasOrganizations = errors.New("user already belongs to an organization; no personal org is provisioned")

var ErrOnboardingIneligible = errors.New("account is not eligible for customer onboarding")

type intentRequesterRepository interface {
	PreserveOnboardingActiveOrganization(ctx context.Context, userID int64) error
	OnboardingEligible(ctx context.Context, userID int64) (bool, error)
	ListUserOrganizations(ctx context.Context, userID int64) ([]identity.OrganizationMembership, error)
	EnsureLiveProvisioningIntent(ctx context.Context, userID int64, deadline time.Time) (orgprovisioning.Intent, error)
}

func (s *OrgProvisioningService) SetProvisioningEnabled(enabled bool) {
	if s != nil {
		s.provisioningEnabled = enabled
	}
}

func (s *OrgProvisioningService) EnsureIntentForUser(ctx context.Context, userID int64) (orgprovisioning.Intent, error) {
	if s == nil || s.repo == nil {
		return orgprovisioning.Intent{}, ErrProvisioningUnavailable
	}
	if userID <= 0 {
		return orgprovisioning.Intent{}, orgprovisioning.ErrNotFound
	}
	if !s.provisioningEnabled {
		return orgprovisioning.Intent{}, ErrOrgProvisioningNotWired
	}
	repo, ok := s.repo.(intentRequesterRepository)
	if !ok {
		return orgprovisioning.Intent{}, ErrProvisioningUnavailable
	}
	eligible, err := repo.OnboardingEligible(ctx, userID)
	if err != nil {
		return orgprovisioning.Intent{}, err
	}
	if !eligible {
		return orgprovisioning.Intent{}, ErrOnboardingIneligible
	}
	if err := repo.PreserveOnboardingActiveOrganization(ctx, userID); err != nil {
		return orgprovisioning.Intent{}, err
	}
	return repo.EnsureLiveProvisioningIntent(ctx, userID, time.Now().UTC().Add(s.provisioningDeadline))
}

func (s *OrgProvisioningService) OnboardingMemberships(ctx context.Context, userID int64) ([]identity.OrganizationMembership, error) {
	repo, ok := s.repo.(intentRequesterRepository)
	if !ok {
		return nil, ErrProvisioningUnavailable
	}
	return repo.ListUserOrganizations(ctx, userID)
}
