package application

import (
	"context"
	"tokamak/auth/internal/domain/apikey"
	"tokamak/auth/internal/domain/identity"
)

type CLICreateOptions struct {
	InstallationID string
	OrganizationID int64
	DefaultTeamID  int64
}

func workspaceRestricted(repo OrgBindingRepository) bool {
	configured, ok := repo.(interface{ WorkspaceOrganizationID() int64 })
	return ok && configured.WorkspaceOrganizationID() != 0
}

// ResolveCLIOrganization deliberately ignores the browser's active org when
// there are several memberships. The approval must name the payer explicitly.
func (s *APIKeyService) ResolveCLIOrganization(ctx context.Context, user identity.User, selected int64) (int64, error) {
	repo, ok := s.repo.(OrgBindingRepository)
	if !ok {
		return 0, ErrOrgBindingUnsupported
	}
	if selected < 0 {
		return 0, apikey.ErrInvalidRequest
	}
	if selected > 0 {
		member, err := repo.IsOrgMember(ctx, user.ID, selected)
		if err != nil {
			return 0, err
		}
		if !member {
			return 0, apikey.ErrNotOrgMember
		}
		return selected, nil
	}
	orgs, err := repo.ListUserOrganizations(ctx, user.ID)
	if err != nil {
		return 0, err
	}
	switch len(orgs) {
	case 0:
		if workspaceRestricted(repo) {
			return 0, apikey.ErrNotOrgMember
		}
		return 0, nil
	case 1:
		return orgs[0].ID, nil
	default:
		return 0, apikey.ErrOrganizationRequired
	}
}

func (s *CLILoginService) CreateKey(ctx context.Context, in CreateAPIKeyInput) (CreatedAPIKey, error) {
	org, err := s.apiKeys.ResolveCLIOrganization(ctx, in.User, in.OrganizationID)
	if err != nil {
		return CreatedAPIKey{}, err
	}
	in.User.ActiveOrganizationID = 0
	in.OrganizationID = org
	in.Source = apikey.SourceCLI
	in.Kind = apikey.KindInference
	in.IsSystem = false
	return s.apiKeys.Create(ctx, in)
}
