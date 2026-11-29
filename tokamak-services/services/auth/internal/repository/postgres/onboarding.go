package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"tokamak/contract/serviceruntime"
)

func (s *Store) PreserveOnboardingActiveOrganization(ctx context.Context, userID int64) error {
	return preserveOnboardingActiveOrganization(ctx, s.db, userID)
}

func preserveOnboardingActiveOrganization(ctx context.Context, executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, userID int64) error {
	_, err := executor.ExecContext(ctx, `
UPDATE users u SET active_organization_id = (
 SELECT o.id FROM organizations o
 JOIN memberships m ON m.organization_id = o.id AND m.user_id = u.id
 WHERE o.deleted_at IS NULL AND o.archived_at IS NULL
   AND m.deleted_at IS NULL AND m.status = 'active'
 ORDER BY (o.is_personal AND m.role_name = 'owner') DESC, o.name, o.id LIMIT 1
)
WHERE u.id = $1
 AND NOT EXISTS (
 SELECT 1 FROM org_provisioning_intents i WHERE i.owner_user_id = u.id
 AND i.state IN ('REQUESTED', 'PROVISIONED_CORE', 'PROVISIONED_BOTH', 'ACTIVE')
 )
 AND NOT EXISTS (
 SELECT 1 FROM memberships m JOIN organizations o ON o.id = m.organization_id
 WHERE m.user_id = u.id AND o.id = u.active_organization_id
 AND m.status = 'active' AND m.deleted_at IS NULL AND o.deleted_at IS NULL AND o.archived_at IS NULL
)`, userID)
	if err != nil {
		return fmt.Errorf("preserve onboarding active organization: %w", err)
	}
	return nil
}

func (s *Store) OnboardingEligible(ctx context.Context, userID int64) (bool, error) {
	user, found, err := s.FindUserByID(ctx, userID)
	if err != nil || !found || !user.EmailVerified || user.AuthProvider == "service_account" {
		return false, err
	}
	disabled, err := s.userDisabledByID(ctx, userID)
	if err != nil || disabled {
		return false, err
	}
	admin, err := s.IsPlatformAdmin(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, email := range strings.Split(serviceruntime.Env("SYSTEM_ADMIN_EMAIL", ""), ",") {
		admin = admin || strings.EqualFold(strings.TrimSpace(email), user.Email)
	}
	if admin {
		orgs, err := s.ListUserOrganizations(ctx, userID)
		if err != nil || len(orgs) == 0 {
			return false, err
		}
	}
	parts := strings.Split(strings.ToLower(strings.TrimSpace(user.Email)), "@")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false, nil
	}
	rawDomains := serviceruntime.Env("INTERNAL_EMAIL", "")
	domains := make([]string, 0)
	for _, domain := range strings.Split(rawDomains, ",") {
		if domain = strings.ToLower(strings.TrimSpace(domain)); domain != "" {
			domains = append(domains, domain)
		}
	}
	for _, domain := range domains {
		if parts[1] == domain {
			return true, nil
		}
	}
	if s.selfSignupEnabled != nil && s.selfSignupEnabled(ctx) {
		return true, nil
	}
	return s.HasApprovedInvite(ctx, user.Email)
}
