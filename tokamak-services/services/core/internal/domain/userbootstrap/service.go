package userbootstrap

import (
	"context"
	"strings"

	"tokamak/core/internal/domain/organization"
)

// Input describes the authenticated user to materialize after login.
type Input struct {
	UserID             uint
	Email              string
	Username           string
	EmailVerified      bool
	OnboardingEligible bool
}

// Result summarizes the idempotent post-login side effects.
type Result struct {
	UserID          uint
	OrgAutoEnrolled bool
}

// Service centralizes first-login materialization for invited/pre-assigned
// users: organization enrollment. These are BUSINESS facts — the RBAC grants
// they imply travel to the auth service (the single RBAC writer) through the
// auth-sync outbox the org service emits into. The platform Member baseline
// is granted by auth at user creation; core no longer seeds or syncs any
// RBAC state here.
//
// It intentionally contains no HTTP or DB dependencies; collaborators are
// domain services.
type Service struct {
	orgs *organization.Service
}

func NewService(orgs *organization.Service) *Service {
	return &Service{orgs: orgs}
}

// Materialize makes an authenticated user fully usable in Core: organization
// enrollment. Safe to call repeatedly.
func (s *Service) Materialize(ctx context.Context, in Input) (Result, error) {
	result := Result{UserID: in.UserID}
	if s == nil || in.UserID == 0 {
		return result, nil
	}
	email := strings.TrimSpace(in.Email)

	if s.orgs != nil && email != "" && in.EmailVerified && in.OnboardingEligible {
		enrolled, err := s.orgs.AutoEnrollIfAllowed(ctx, in.UserID, email)
		if err != nil {
			return result, err
		}
		result.OrgAutoEnrolled = enrolled
	}

	return result, nil
}
