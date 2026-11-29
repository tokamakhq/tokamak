package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func (s *Store) RotateRefreshToken(ctx context.Context, userID int64, oldHash, newHash string, expiresAt time.Time) error {
	if s == nil {
		return ErrNoCredential
	}
	transaction, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin refresh rotation: %w", err)
	}
	defer func() { _ = transaction.Rollback() }() // no-op once committed
	var activeID int64
	err = transaction.QueryRowContext(ctx, `
SELECT id FROM users
WHERE id = $1 AND deleted_at IS NULL AND disabled_at IS NULL
FOR SHARE`, userID).Scan(&activeID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredential
	}
	if err != nil {
		return fmt.Errorf("check refresh account: %w", err)
	}
	var consumedID int64
	err = transaction.QueryRowContext(ctx, `
UPDATE refresh_tokens SET revoked_at = now()
WHERE token_hash = $1 AND user_id = $2 AND revoked_at IS NULL AND expires_at > now()
RETURNING user_id`, oldHash, userID).Scan(&consumedID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredential
	}
	if err != nil {
		return fmt.Errorf("consume refresh token: %w", err)
	}
	_, err = transaction.ExecContext(ctx, `
INSERT INTO refresh_tokens (user_id, token_hash, expires_at)
VALUES ($1, $2, $3)`, consumedID, newHash, expiresAt)
	if err != nil {
		return fmt.Errorf("store rotated refresh token: %w", err)
	}
	if err := transaction.Commit(); err != nil {
		return fmt.Errorf("commit refresh rotation: %w", err)
	}
	return nil
}
