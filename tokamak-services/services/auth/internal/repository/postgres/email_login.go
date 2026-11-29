package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"tokamak/auth/internal/domain/emaillogin"
)

// CreateEmailLoginChallenge stores a new challenge. In the same transaction
// it supersedes every live challenge for the address — only the newest code
// works — and prunes a bounded batch of long-expired rows, so the table needs
// no separate sweeper.
func (s *Store) CreateEmailLoginChallenge(ctx context.Context, c emaillogin.Challenge) error {
	if s == nil {
		return ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin email login challenge: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
DELETE FROM email_login_challenges
WHERE id IN (
  SELECT id FROM email_login_challenges
  WHERE expires_at < now() - interval '1 day'
  LIMIT 200
)`); err != nil {
		return fmt.Errorf("prune email login challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE email_login_challenges SET consumed_at = now()
WHERE lower(email) = lower($1) AND consumed_at IS NULL`, c.Email); err != nil {
		return fmt.Errorf("supersede email login challenges: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO email_login_challenges (id, email, code_hash, link_hash, expires_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6)`,
		c.ID, c.Email, c.CodeHash, c.LinkHash, c.ExpiresAt, c.CreatedAt); err != nil {
		return fmt.Errorf("insert email login challenge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit email login challenge: %w", err)
	}
	return nil
}

// RedeemEmailLoginChallenge locks the challenge and lets the caller judge
// it. A challenge that is no longer usable is refused untouched; a wrong
// guess is counted (so a challenge spends itself after the attempt limit);
// a right guess consumes it. Every refusal is emaillogin.ErrInvalidCode.
//
// The row lock makes the check-and-consume atomic across replicas: two
// concurrent redemptions of one code cannot both succeed.
func (s *Store) RedeemEmailLoginChallenge(
	ctx context.Context,
	id string,
	usable func(emaillogin.Challenge) bool,
	matches func(emaillogin.Challenge) bool,
) (emaillogin.Challenge, error) {
	if s == nil {
		return emaillogin.Challenge{}, ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return emaillogin.Challenge{}, fmt.Errorf("begin email login redeem: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var c emaillogin.Challenge
	var consumed sql.NullTime
	err = tx.QueryRowContext(ctx, `
SELECT id, email, code_hash, link_hash, attempts, expires_at, consumed_at, created_at
FROM email_login_challenges
WHERE id = $1
FOR UPDATE`, id).Scan(&c.ID, &c.Email, &c.CodeHash, &c.LinkHash, &c.Attempts, &c.ExpiresAt, &consumed, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	if err != nil {
		return emaillogin.Challenge{}, fmt.Errorf("load email login challenge: %w", err)
	}
	if consumed.Valid {
		t := consumed.Time
		c.ConsumedAt = &t
	}
	if !usable(c) {
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	if !matches(c) {
		if _, err := tx.ExecContext(ctx, `UPDATE email_login_challenges SET attempts = attempts + 1 WHERE id = $1`, c.ID); err != nil {
			return emaillogin.Challenge{}, fmt.Errorf("count email login attempt: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return emaillogin.Challenge{}, fmt.Errorf("commit email login attempt: %w", err)
		}
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	if _, err := tx.ExecContext(ctx, `UPDATE email_login_challenges SET consumed_at = now() WHERE id = $1`, c.ID); err != nil {
		return emaillogin.Challenge{}, fmt.Errorf("consume email login challenge: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return emaillogin.Challenge{}, fmt.Errorf("commit email login redeem: %w", err)
	}
	return c, nil
}
