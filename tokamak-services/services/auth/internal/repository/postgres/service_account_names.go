package postgres

import (
	"context"

	"tokamak/contract/serviceaccount"
	"tokamak/contract/utils/platformerrors"
)

func (s *Store) ServicePrincipalNames(ctx context.Context, after uint) ([]serviceaccount.PrincipalName, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT sa.principal_user_id, sa.name, sa.organization_id, sa.deleted_at IS NOT NULL
FROM service_accounts sa
JOIN users u ON u.id = sa.principal_user_id AND u.principal_kind = 'service'
WHERE sa.principal_user_id > $1
ORDER BY sa.principal_user_id
LIMIT $2`, after, serviceaccount.NamePageSize)
	if err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError,
			"failed to query service principal names", err, "e72c5ce2-c181-414b-b3a5-f5ac34a9c45b")
	}
	defer rows.Close()
	names := make([]serviceaccount.PrincipalName, 0)
	for rows.Next() {
		var name serviceaccount.PrincipalName
		if err := rows.Scan(&name.UserID, &name.Name, &name.OrganizationID, &name.Deleted); err != nil {
			return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError,
				"failed to scan service principal name", err, "596a4c2b-e085-4466-9884-a33f0be09568")
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, platformerrors.NewError(ctx, platformerrors.LayerRepository, platformerrors.ErrorTypeDatabaseError,
			"failed to read service principal names", err, "b2bfe0fc-fc27-47ac-a4d6-40f8b009cdd7")
	}
	return names, nil
}
