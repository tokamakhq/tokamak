package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
)

// Local password credentials (TOKAMAK_AUTH_DIRECTORY=local, Tokamak Lite).
// The account is the ordinary users row; local_credentials holds only the
// argon2id hash and the lockout counters.

// ErrAmbiguousLocalEmail reports that more than one live person carries the
// address, so a password cannot be attached to "the" account.
var ErrAmbiguousLocalEmail = errors.New("more than one account uses this email address")

// LocalCredentialByEmail returns the credential of the live person whose
// address is email (already normalized by the caller).
func (s *Store) LocalCredentialByEmail(ctx context.Context, email string) (localpassword.Credential, bool, error) {
	if s == nil {
		return localpassword.Credential{}, false, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT c.user_id, c.password_hash, c.failed_attempts, c.locked_until, u.disabled_at IS NOT NULL
FROM local_credentials c
JOIN users u ON u.id = c.user_id
WHERE lower(u.email) = lower($1) AND u.deleted_at IS NULL AND u.principal_kind = 'human'
LIMIT 2`, strings.TrimSpace(email))
	if err != nil {
		return localpassword.Credential{}, false, fmt.Errorf("read local credential: %w", err)
	}
	defer rows.Close()
	var found []localpassword.Credential
	for rows.Next() {
		var c localpassword.Credential
		var locked sql.NullTime
		if err := rows.Scan(&c.UserID, &c.Hash, &c.FailedAttempts, &locked, &c.Disabled); err != nil {
			return localpassword.Credential{}, false, fmt.Errorf("scan local credential: %w", err)
		}
		if locked.Valid {
			t := locked.Time
			c.LockedUntil = &t
		}
		found = append(found, c)
	}
	if err := rows.Err(); err != nil {
		return localpassword.Credential{}, false, fmt.Errorf("read local credential: %w", err)
	}
	switch len(found) {
	case 0:
		return localpassword.Credential{}, false, nil
	case 1:
		return found[0], true, nil
	default:
		// SetLocalPassword refuses to create this state; never guess.
		return localpassword.Credential{}, false, ErrAmbiguousLocalEmail
	}
}

// RecordLocalLoginFailure counts a wrong password and locks the account for
// lockFor once maxAttempts consecutive failures are reached. Locking resets
// the counter, so the next window starts afresh.
func (s *Store) RecordLocalLoginFailure(ctx context.Context, userID int64, maxAttempts int, lockFor time.Duration) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE local_credentials SET
  locked_until = CASE WHEN failed_attempts + 1 >= $2 THEN now() + make_interval(secs => $3) ELSE locked_until END,
  failed_attempts = CASE WHEN failed_attempts + 1 >= $2 THEN 0 ELSE failed_attempts + 1 END,
  updated_at = now()
WHERE user_id = $1`, userID, maxAttempts, lockFor.Seconds())
	if err != nil {
		return fmt.Errorf("record local login failure: %w", err)
	}
	return nil
}

// RecordLocalLoginSuccess clears the failure counter and any expired lock.
func (s *Store) RecordLocalLoginSuccess(ctx context.Context, userID int64) error {
	if s == nil {
		return ErrNoCredential
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE local_credentials SET failed_attempts = 0, locked_until = NULL, updated_at = now()
WHERE user_id = $1 AND (failed_attempts <> 0 OR locked_until IS NOT NULL)`, userID)
	if err != nil {
		return fmt.Errorf("record local login success: %w", err)
	}
	return nil
}

// LocalPasswordInput sets one account's password.
type LocalPasswordInput struct {
	Email string // normalized
	Name  string
	Hash  string // argon2id PHC string
	// CreateIfMissing creates a local account when no live person has the
	// address; otherwise a missing account is ErrDirectoryUserNotFound-like
	// (sql.ErrNoRows).
	CreateIfMissing bool
}

// SetLocalPassword attaches the hash to the live person with the address,
// creating a local account when allowed and none exists. It clears any
// lockout and revokes the account's refresh tokens, so a password change
// ends existing sessions. It returns the account and whether it was created.
func (s *Store) SetLocalPassword(ctx context.Context, in LocalPasswordInput) (identity.User, bool, error) {
	if s == nil {
		return identity.User{}, false, ErrNoCredential
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email == "" || !strings.HasPrefix(in.Hash, "$argon2id$") {
		return identity.User{}, false, ErrInvalidCredential
	}
	var ids []int64
	rows, err := s.db.QueryContext(ctx, `
SELECT id FROM users
WHERE lower(email) = $1 AND deleted_at IS NULL AND principal_kind = 'human'
ORDER BY id LIMIT 2`, email)
	if err != nil {
		return identity.User{}, false, fmt.Errorf("find account for local password: %w", err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return identity.User{}, false, fmt.Errorf("scan account for local password: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return identity.User{}, false, fmt.Errorf("find account for local password: %w", err)
	}

	var user identity.User
	created := false
	switch len(ids) {
	case 0:
		if !in.CreateIfMissing {
			return identity.User{}, false, sql.ErrNoRows
		}
		username := email
		if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
			username = local
		}
		user, err = s.UpsertUser(ctx, identity.ExternalIdentity{
			Provider:      localpassword.Provider,
			Issuer:        localpassword.Issuer,
			Subject:       uuid.NewString(),
			Username:      username,
			Email:         email,
			EmailVerified: true,
			Name:          strings.TrimSpace(in.Name),
		})
		if err != nil {
			return identity.User{}, false, fmt.Errorf("create local account: %w", err)
		}
		created = true
	case 1:
		var found bool
		user, found, err = s.FindUserByID(ctx, ids[0])
		if err != nil {
			return identity.User{}, false, err
		}
		if !found {
			return identity.User{}, false, sql.ErrNoRows
		}
	default:
		return identity.User{}, false, ErrAmbiguousLocalEmail
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.User{}, false, fmt.Errorf("begin local password write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO local_credentials (user_id, password_hash)
VALUES ($1, $2)
ON CONFLICT (user_id) DO UPDATE SET
  password_hash = EXCLUDED.password_hash,
  failed_attempts = 0,
  locked_until = NULL,
  password_changed_at = now(),
  updated_at = now()`, user.ID, in.Hash); err != nil {
		return identity.User{}, false, fmt.Errorf("write local password: %w", err)
	}
	if !created {
		if _, err := tx.ExecContext(ctx, `
UPDATE refresh_tokens SET revoked_at = now()
WHERE revoked_at IS NULL AND user_id = $1`, user.ID); err != nil {
			return identity.User{}, false, fmt.Errorf("revoke sessions after password change: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return identity.User{}, false, fmt.Errorf("commit local password: %w", err)
	}
	return user, created, nil
}
