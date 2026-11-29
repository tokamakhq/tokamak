package postgres

import (
	"context"
	"fmt"
	"strings"
)

// SignInSettingKeys are the only switches the table can hold. Mirrored by the
// table's CHECK constraint; checked here too so a bad key is a clear error
// rather than a constraint violation.
var SignInSettingKeys = []string{"password", "email_code", "self_signup"}

func validSignInKey(key string) bool {
	for _, k := range SignInSettingKeys {
		if k == key {
			return true
		}
	}
	return false
}

// ListSignInOverrides returns every stored override, keyed by switch name.
func (s *Store) ListSignInOverrides(ctx context.Context) (map[string]bool, error) {
	if s == nil {
		return nil, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key, enabled FROM signin_settings`)
	if err != nil {
		return nil, fmt.Errorf("list sign-in overrides: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var key string
		var enabled bool
		if err := rows.Scan(&key, &enabled); err != nil {
			return nil, fmt.Errorf("scan sign-in override: %w", err)
		}
		out[key] = enabled
	}
	return out, rows.Err()
}

// SetSignInOverrides stores several overrides in one transaction, so a save
// that changes two switches never lands half-applied.
func (s *Store) SetSignInOverrides(ctx context.Context, values map[string]bool, updatedBy string) error {
	if s == nil {
		return ErrNoCredential
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sign-in override write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for key, enabled := range values {
		if !validSignInKey(key) {
			return fmt.Errorf("unknown sign-in setting %q", key)
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO signin_settings (key, enabled, updated_by, updated_at)
VALUES ($1, $2, $3, now())
ON CONFLICT (key) DO UPDATE SET enabled = EXCLUDED.enabled, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			key, enabled, strings.TrimSpace(updatedBy)); err != nil {
			return fmt.Errorf("write sign-in override: %w", err)
		}
	}
	return tx.Commit()
}

// ClearSignInOverrides removes the named overrides, or every override when no
// key is given. A cleared switch falls back to the env default.
func (s *Store) ClearSignInOverrides(ctx context.Context, keys ...string) error {
	if s == nil {
		return ErrNoCredential
	}
	if len(keys) == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM signin_settings`)
		if err != nil {
			return fmt.Errorf("clear sign-in overrides: %w", err)
		}
		return nil
	}
	for _, key := range keys {
		if !validSignInKey(key) {
			return fmt.Errorf("unknown sign-in setting %q", key)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM signin_settings WHERE key = $1`, key); err != nil {
			return fmt.Errorf("clear sign-in override: %w", err)
		}
	}
	return nil
}
