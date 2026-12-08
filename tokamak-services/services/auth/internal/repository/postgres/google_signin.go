package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"tokamak/auth/internal/domain/identity"
)

var (
	ErrGoogleLinkRequired = errors.New("existing account must link Google with its password")
	ErrGoogleAccount      = errors.New("google identity cannot use this account")
)

// GoogleUser never rebinds a users row by email. A stable Google subject can
// only use the account it created or the one explicitly linked with a password.
func (s *Store) GoogleUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, error) {
	if user, linked, err := s.linkedGoogleUser(ctx, in); linked || err != nil {
		return user, err
	}
	user, err := s.createGoogleUser(ctx, in)
	if errors.Is(err, ErrGoogleLinkRequired) {
		// Two browser sessions can complete the first Google sign-in at once.
		// The winner may already have committed a link for this exact subject.
		if user, linked, lookupErr := s.linkedGoogleUser(ctx, in); linked || lookupErr != nil {
			return user, lookupErr
		}
	}
	return user, err
}

func (s *Store) linkedGoogleUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `SELECT user_id FROM google_signin_links WHERE subject = $1`, in.Subject).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, false, nil
	}
	if err != nil {
		return identity.User{}, false, err
	}
	user, found, err := s.FindUserByID(ctx, id)
	if err != nil {
		return identity.User{}, true, err
	}
	if !found || !user.EmailVerified || !strings.EqualFold(user.Email, in.Email) {
		return identity.User{}, true, ErrGoogleAccount
	}
	disabled, err := s.userDisabledByID(ctx, id)
	if err != nil {
		return identity.User{}, true, err
	}
	if disabled {
		return identity.User{}, true, ErrGoogleAccount
	}
	return user, true, nil
}

func (s *Store) createGoogleUser(ctx context.Context, in identity.ExternalIdentity) (identity.User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.User{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return identity.User{}, err
	}
	// Serialize with ordinary user writes and the local-account provisioning
	// path so neither can create a duplicate during the email collision check.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return identity.User{}, err
	}
	ids, err := localAccountIDs(ctx, tx, in.Email, noRowLock)
	if err != nil {
		return identity.User{}, err
	}
	if len(ids) != 0 {
		return identity.User{}, ErrGoogleLinkRequired
	}
	user := identity.User{AuthProvider: "google", Issuer: in.Issuer, Subject: in.Subject,
		Email: in.Email, Username: in.Email, Name: in.Name, EmailVerified: true}
	err = tx.QueryRowContext(ctx, `
INSERT INTO users (auth_provider, issuer, subject, username, email, name, email_verified)
VALUES ('google', $1, $2, $3, $3, NULLIF($4,''), true)
RETURNING id, public_id, created_at, updated_at`,
		in.Issuer, in.Subject, in.Email, in.Name).Scan(&user.ID, &user.PublicID, &user.CreatedAt, &user.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return identity.User{}, ErrGoogleAccount
		}
		return identity.User{}, err
	}
	if err := s.ensurePlatformMemberTx(ctx, tx, user.ID); err != nil {
		return identity.User{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO google_signin_links (subject, user_id) VALUES ($1, $2)`, in.Subject, user.ID); err != nil {
		return identity.User{}, err
	}
	return user, tx.Commit()
}

func (s *Store) LinkGoogleUser(ctx context.Context, in identity.ExternalIdentity, userID int64) error {
	return s.WithLockedLocalAccount(ctx, in.Email, userID, func(ctx context.Context, tx *sql.Tx) error {
		user, disabled, err := lockedLocalAccountTx(ctx, tx, userID, in.Email)
		if err != nil {
			return err
		}
		if disabled || !user.EmailVerified {
			return ErrGoogleAccount
		}
		var linkedID int64
		err = tx.QueryRowContext(ctx, `
INSERT INTO google_signin_links (subject, user_id) VALUES ($1, $2)
ON CONFLICT (subject) DO UPDATE SET user_id = google_signin_links.user_id
RETURNING user_id`, in.Subject, userID).Scan(&linkedID)
		if isUniqueViolation(err) || (err == nil && linkedID != userID) {
			return ErrGoogleAccount
		}
		return err
	})
}
