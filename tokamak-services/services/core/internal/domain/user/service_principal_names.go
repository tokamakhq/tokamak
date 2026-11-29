package user

import (
	"context"
	"fmt"

	"tokamak/contract/serviceaccount"
)

type ServicePrincipalDirectory interface {
	ServicePrincipalNames(context.Context, uint) ([]serviceaccount.PrincipalName, error)
}

func (s *Service) RefreshServicePrincipalNames(ctx context.Context, directory ServicePrincipalDirectory) error {
	var after uint
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, err := directory.ServicePrincipalNames(ctx, after)
		if err != nil {
			return err
		}
		if len(names) > serviceaccount.NamePageSize {
			return fmt.Errorf("service principal name page exceeds limit")
		}
		for _, principal := range names {
			if principal.UserID <= after {
				return fmt.Errorf("service principal name cursor did not advance")
			}
			after = principal.UserID
			if !serviceaccount.ValidName(principal.Name) {
				continue
			}
			if err := s.repo.RenameServicePrincipal(ctx, principal.UserID, principal.Name); err != nil {
				return err
			}
		}
		if len(names) < serviceaccount.NamePageSize {
			return nil
		}
	}
}
