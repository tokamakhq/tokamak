package ledger

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"tokamak/billing/internal/domain/billing"
)

func (s *Store) ReadPurchaseQuote(ctx context.Context, subjectID, clientKey string) (*billing.Deposit, error) {
	if err := billing.ValidateSubjectID(subjectID); err != nil {
		return nil, err
	}
	var depositID string
	err := s.pool.QueryRow(ctx, `SELECT deposit_id::text FROM purchase_operations
		WHERE org_public_id = $1 AND client_op_key = $2`, subjectID, clientKey).Scan(&depositID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, billing.ErrInternal("read scoped purchase quote", err)
	}
	dep, err := s.ReadDeposit(ctx, depositID)
	if err != nil {
		return nil, err
	}
	return &dep, nil
}
