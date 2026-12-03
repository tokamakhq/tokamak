package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
)

// Local password credentials (Tokamak Lite): the auth service runs with
// TOKAMAK_AUTH_PASSWORD_DIRECTORY=local (config key PASSWORD_DIRECTORY).
// The account is the ordinary users row; local_credentials holds only the
// argon2id hash and the lockout counters.

// ErrAmbiguousLocalEmail reports that more than one live person carries the
// address, so it does not identify "the" account: no password is attached
// to it and no sign-in is accepted for it. It is localpassword's domain
// error, so the verifier can recognise it without importing this package.
var ErrAmbiguousLocalEmail = localpassword.ErrAmbiguousEmail

// LocalCredentialByEmail returns the credential of the live person whose
// address is email (already normalized by the caller).
//
// Uniqueness is decided across ALL live human accounts carrying the
// address, in one statement, not only those with a local password: an
// address two people share is ErrAmbiguousLocalEmail even when only one of
// them has a password, exactly as provisioning decides it. found is false
// when no live human has the address, or the one who does has no local
// password.
func (s *Store) LocalCredentialByEmail(ctx context.Context, email string) (localpassword.Credential, bool, error) {
	if s == nil {
		return localpassword.Credential{}, false, ErrNoCredential
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT u.id, c.user_id IS NOT NULL, COALESCE(c.password_hash, ''), COALESCE(c.failed_attempts, 0),
       c.locked_until, u.disabled_at IS NOT NULL
FROM users u
LEFT JOIN local_credentials c ON c.user_id = u.id
WHERE lower(u.email) = lower($1) AND u.deleted_at IS NULL AND u.principal_kind = 'human'
ORDER BY u.id
LIMIT 2`, strings.TrimSpace(email))
	if err != nil {
		return localpassword.Credential{}, false, fmt.Errorf("read local credential: %w", err)
	}
	defer rows.Close()
	var found []localpassword.Credential
	var hasCredential []bool
	for rows.Next() {
		var c localpassword.Credential
		var has bool
		var locked sql.NullTime
		if err := rows.Scan(&c.UserID, &has, &c.Hash, &c.FailedAttempts, &locked, &c.Disabled); err != nil {
			return localpassword.Credential{}, false, fmt.Errorf("scan local credential: %w", err)
		}
		if locked.Valid {
			t := locked.Time
			c.LockedUntil = &t
		}
		found = append(found, c)
		hasCredential = append(hasCredential, has)
	}
	if err := rows.Err(); err != nil {
		return localpassword.Credential{}, false, fmt.Errorf("read local credential: %w", err)
	}
	switch {
	case len(found) == 0:
		return localpassword.Credential{}, false, nil
	case len(found) > 1:
		// Never guess between people.
		return localpassword.Credential{}, false, ErrAmbiguousLocalEmail
	case !hasCredential[0]:
		return localpassword.Credential{}, false, nil
	default:
		return found[0], true, nil
	}
}

// RecordLocalLoginFailure counts a wrong password and locks the account for
// lockFor once maxAttempts consecutive failures are reached. Locking resets
// the counter, so the next window starts afresh.
//
// The attempt is charged only to the credential it was checked against: the
// row must still carry checkedHash and be under no ACTIVE lock. counted is
// false for a stale attempt (the password was replaced meanwhile, or another
// request locked the account), which charges nothing; the sign-in is refused
// either way.
func (s *Store) RecordLocalLoginFailure(ctx context.Context, userID int64, checkedHash string, maxAttempts int, lockFor time.Duration) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE local_credentials SET
  locked_until = CASE WHEN failed_attempts + 1 >= $3 THEN now() + make_interval(secs => $4) ELSE locked_until END,
  failed_attempts = CASE WHEN failed_attempts + 1 >= $3 THEN 0 ELSE failed_attempts + 1 END,
  updated_at = now()
WHERE user_id = $1 AND password_hash = $2
  AND (locked_until IS NULL OR locked_until <= now())`, userID, checkedHash, maxAttempts, lockFor.Seconds())
	if err != nil {
		return false, fmt.Errorf("record local login failure: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record local login failure: %w", err)
	}
	return n > 0, nil
}

// FinalizeLocalLogin records a verified sign-in, atomically with the checks
// that make it valid: the credential must still carry the hash the caller
// verified (an operator reset in between makes the attempt stale), must not
// be under an ACTIVE lock (a concurrent wrong password may have installed
// one since the credential was read), and the account must still be live and
// enabled. Only then is the failure counter reset and an EXPIRED lock
// cleared. ok is false when any check fails; success never clears a live lock.
func (s *Store) FinalizeLocalLogin(ctx context.Context, userID int64, verifiedHash string) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	var id int64
	err := s.db.QueryRowContext(ctx, `
UPDATE local_credentials c SET failed_attempts = 0, locked_until = NULL, updated_at = now()
FROM users u
WHERE c.user_id = $1 AND c.password_hash = $2
  AND (c.locked_until IS NULL OR c.locked_until <= now())
  AND u.id = c.user_id AND u.deleted_at IS NULL AND u.disabled_at IS NULL
RETURNING c.user_id`, userID, verifiedHash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("finalize local login: %w", err)
	}
	return true, nil
}

// LocalCredentialStillCurrent reports whether the account's credential still
// carries verifiedHash. It reads under a share lock, so it waits for an
// in-flight password replacement (which holds the row lock until it has
// revoked the account's refresh tokens and committed) and sees its result.
// The verifier calls it after storing a session: a session stored before the
// replacement's revocation statement is revoked by it, and one stored after
// is caught here.
func (s *Store) LocalCredentialStillCurrent(ctx context.Context, userID int64, verifiedHash string) (bool, error) {
	if s == nil {
		return false, ErrNoCredential
	}
	var current string
	err := s.db.QueryRowContext(ctx, `
SELECT password_hash FROM local_credentials WHERE user_id = $1 FOR SHARE`, userID).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("recheck local credential: %w", err)
	}
	return current == verifiedHash, nil
}

// LocalPasswordInput sets one account's password.
type LocalPasswordInput struct {
	Email string // normalized
	Name  string
	Hash  string // argon2id PHC string
	// CreateIfMissing creates a local account when no live person has the
	// address; otherwise a missing account is sql.ErrNoRows.
	CreateIfMissing bool
	// OnlyIfMissing leaves an account that already has a local password
	// unchanged (LocalPasswordUnchanged). It is decided under the
	// provisioning lock, so two concurrent runs cannot both write.
	OnlyIfMissing bool
	// bootstrap is the first-administrator mode: it fails with
	// ErrLocalPasswordExists when the account already has a local password
	// (bootstrap never adopts one) and with ErrLocalAccountDisabled when the
	// account is disabled (it could never sign in).
	bootstrap bool
}

var (
	// ErrLocalPasswordExists reports that bootstrap found an account that
	// already has a local password it did not set, and refused to adopt it.
	ErrLocalPasswordExists = errors.New("this address already has a local password that bootstrap did not set")
	// ErrLocalAccountUnverified reports a target account that is an external
	// identity whose address was never verified.
	ErrLocalAccountUnverified = errors.New("the account with this address is an external identity whose email address is not verified")
	// ErrLocalAccountDisabled reports a disabled bootstrap target.
	ErrLocalAccountDisabled = errors.New("the account with this address is disabled")
	// ErrLocalAccountChanged reports that the selected account no longer
	// matches the address (renamed, deleted or reclassified meanwhile).
	ErrLocalAccountChanged = errors.New("the account changed while its password was being set; retry")
)

// LocalPasswordOutcome says what SetLocalPassword did.
type LocalPasswordOutcome int

const (
	// LocalPasswordUpdated replaced or attached the password of an existing account.
	LocalPasswordUpdated LocalPasswordOutcome = iota
	// LocalPasswordCreated created the account and its password.
	LocalPasswordCreated
	// LocalPasswordUnchanged left an account that already had a password (OnlyIfMissing).
	LocalPasswordUnchanged
)

// localPasswordLockKey namespaces the provisioning advisory locks by schema,
// so two auth schemas in one database never serialize against each other.
//
// Two keys are used, always in this order: the deployment key
// (localDeploymentLock), held SHARED by every ordinary password write and
// EXCLUSIVE by the first-administrator bootstrap, then the per-address key.
const localPasswordLockKey = `hashtextextended(current_schema() || ':tokamak-auth:local-password:' || $1, 0)`

const localDeploymentLock = "*"

// SetLocalPassword attaches the hash to the live person with the address,
// creating a local account when allowed and none exists. It clears any
// lockout and revokes the account's refresh tokens, so no existing session
// can be renewed after a password change; access tokens already issued stay
// valid until they expire (JWT_ACCESS_TOKEN_TTL).
//
// Everything happens in one transaction holding the deployment lock in
// shared mode (so it serializes against BootstrapLocalAdmin) and an exclusive
// lock on the normalized address, so concurrent runs cannot create two
// accounts for one address or both pass an OnlyIfMissing check. The
// credential row is locked before the refresh tokens are revoked; a sign-in
// that verified the old hash rechecks it under a share lock after storing its
// session (LocalCredentialStillCurrent).
func (s *Store) SetLocalPassword(ctx context.Context, in LocalPasswordInput) (identity.User, LocalPasswordOutcome, error) {
	if s == nil {
		return identity.User{}, 0, ErrNoCredential
	}
	email, err := validLocalPasswordInput(in)
	if err != nil {
		return identity.User{}, 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return identity.User{}, 0, fmt.Errorf("begin local password write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(`+localPasswordLockKey+`)`, localDeploymentLock); err != nil {
		return identity.User{}, 0, fmt.Errorf("lock local accounts: %w", err)
	}
	user, outcome, err := setLocalPasswordTx(ctx, tx, email, in)
	if err != nil || outcome == LocalPasswordUnchanged {
		return user, outcome, err
	}
	if outcome == LocalPasswordCreated {
		if err := s.grantNewLocalAccountBaseline(ctx, tx, user.ID); err != nil {
			return identity.User{}, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return identity.User{}, 0, fmt.Errorf("commit local password: %w", err)
	}
	return user, outcome, nil
}

func validLocalPasswordInput(in LocalPasswordInput) (string, error) {
	// The same address rule sign-in applies: an address login would reject
	// must never receive a password (or complete a bootstrap).
	email, err := passwordauth.NormalizeEmail(in.Email)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidCredential, err)
	}
	// A string that merely starts with "$argon2id$" passes the column's
	// CHECK but would refuse every sign-in: store only a hash Verify can read.
	if _, err := localpassword.ParseHash(in.Hash); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidCredential, err)
	}
	return email, nil
}

// grantNewLocalAccountBaseline grants the platform Member baseline every new
// principal holds (the role UpsertUser's insert branch grants), inside the
// transaction that creates the local account. The account and its baseline
// therefore commit together, and the grant uses the caller's connection: the
// bootstrap, which holds one pinned connection and the exclusive deployment
// lock, never needs a second connection from the pool for it. Unlike the
// sign-in path's best-effort grant, a failure here fails the provisioning.
func (s *Store) grantNewLocalAccountBaseline(ctx context.Context, tx *sql.Tx, userID int64) error {
	if err := s.ensurePlatformMemberTx(ctx, tx, userID); err != nil {
		return fmt.Errorf("grant platform member baseline to new local account: %w", err)
	}
	return nil
}

type localAccountQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Row-lock clauses for localAccountIDs.
const (
	noRowLock     = ""
	rowLockUpdate = " FOR UPDATE"
	// rowLockShare blocks renames and deletions (which take FOR NO KEY
	// UPDATE or stronger) of the selected account while its approval and
	// grant are written. Those writes now run in the same transaction as the
	// lock, so FOR SHARE is simply the weakest lock that keeps the row
	// stable; it also leaves other sessions' foreign-key checks (FOR KEY
	// SHARE) unblocked.
	rowLockShare = " FOR SHARE"
)

// localAccountIDs returns up to two live human accounts carrying the
// address: the one candidate set every local-password path selects from.
// Inside a transaction, lock row-locks the rows it returns; under READ
// COMMITTED a row changed while the lock was awaited is re-checked against
// the predicates and dropped if it no longer matches.
func localAccountIDs(ctx context.Context, q localAccountQuerier, email, lock string) ([]int64, error) {
	rows, err := q.QueryContext(ctx, `
SELECT id FROM users
WHERE lower(email) = $1 AND deleted_at IS NULL AND principal_kind = 'human'
ORDER BY id LIMIT 2`+lock, email)
	if err != nil {
		return nil, fmt.Errorf("find account for local password: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan account for local password: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("find account for local password: %w", err)
	}
	return ids, nil
}

// ResolveLocalAccount returns the one live person the provisioning store
// would attach a local password to for email: sql.ErrNoRows when there is
// none, ErrAmbiguousLocalEmail when more than one carries the address. Role
// grants made by the operator CLI target this account's ID, never the email.
func (s *Store) ResolveLocalAccount(ctx context.Context, email string) (identity.User, error) {
	if s == nil {
		return identity.User{}, ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	ids, err := localAccountIDs(ctx, s.db, email, noRowLock)
	if err != nil {
		return identity.User{}, err
	}
	switch len(ids) {
	case 0:
		return identity.User{}, sql.ErrNoRows
	case 1:
		user, found, err := s.FindUserByID(ctx, ids[0])
		if err != nil {
			return identity.User{}, err
		}
		if !found {
			return identity.User{}, sql.ErrNoRows
		}
		return user, nil
	default:
		return identity.User{}, ErrAmbiguousLocalEmail
	}
}

// unverifiedExternal reports an account bound to an external identity whose
// address that identity provider never verified: no local-password path
// adopts, approves or promotes it on the strength of an email match.
func unverifiedExternal(u identity.User) bool {
	return u.Issuer != localpassword.Issuer && !u.EmailVerified
}

// ErrLocalAccountRebound reports that the address stopped resolving to
// exactly the selected account before the approval and grant committed. Under
// the users table lock this cannot happen; it is a defence, and since the
// writes share the transaction, nothing is committed when it fires.
var ErrLocalAccountRebound = errors.New("the address no longer resolves to exactly the account that was granted")

// WithLockedLocalAccount runs fn (the operator CLI's approval and Owner grant
// for an account it just resolved) INSIDE the transaction that holds the
// email-to-account binding stable, so the writes commit together with the
// verification or not at all.
//
// The transaction takes SHARE ROW EXCLUSIVE on users (bounded by a 5s
// lock_timeout), as bootstrap does, so no insert, rename, restore or delete
// of ANY user can change which accounts carry the address; it then confirms
// that email resolves to exactly userID (live, human, not an unverified
// external identity) and holds a FOR SHARE lock on that row. fn receives the
// transaction and must write through it (EnsureApprovedInviteTx,
// EnsurePlatformOwnerTx). If the session is lost, or anything fails, nothing
// is committed: no approval and no grant without the verified binding.
//
// The binding is checked again after fn, in the same transaction, as a
// defence (ErrLocalAccountRebound).
func (s *Store) WithLockedLocalAccount(ctx context.Context, email string, userID int64, fn func(context.Context, *sql.Tx) error) error {
	if s == nil {
		return ErrNoCredential
	}
	email = strings.ToLower(strings.TrimSpace(email))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("lock local account: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return fmt.Errorf("lock local account: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("lock users (retry when user writes are idle): %w", err)
	}
	check := func() error {
		ids, err := localAccountIDs(ctx, tx, email, rowLockShare)
		if err != nil {
			return err
		}
		switch {
		case len(ids) > 1:
			return fmt.Errorf("%s: %w", email, ErrAmbiguousLocalEmail)
		case len(ids) == 0 || ids[0] != userID:
			return fmt.Errorf("%w: %s, user %d", ErrLocalAccountChanged, email, userID)
		}
		user, _, err := lockedLocalAccountTx(ctx, tx, userID, email)
		if err != nil {
			return err
		}
		if unverifiedExternal(user) {
			return fmt.Errorf("%s (user %d): %w", email, userID, ErrLocalAccountUnverified)
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	// Each statement in READ COMMITTED sees the latest commits: a newcomer
	// that took the address while fn ran is visible here.
	if err := check(); err != nil {
		return fmt.Errorf("%w (%w); review the approval and the role granted to user %d", ErrLocalAccountRebound, err, userID)
	}
	return tx.Commit()
}

// setLocalPasswordTx is SetLocalPassword's body inside the caller's
// transaction, which already holds the deployment lock (shared or exclusive).
// It takes the per-address lock itself. The caller commits.
func setLocalPasswordTx(ctx context.Context, tx *sql.Tx, email string, in LocalPasswordInput) (identity.User, LocalPasswordOutcome, error) {
	// Freeze which accounts carry the address until the password commits,
	// including the no-match/create path: row locks would cover only the
	// rows that already match, while an insert, rename or restore elsewhere
	// could add a match after the selection. SHARE ROW EXCLUSIVE on users
	// blocks every user write for the few statements this transaction takes
	// (bounded by lock_timeout; a busy table fails the command fast). Lock
	// order is always: deployment advisory lock, users table, address
	// advisory lock.
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return identity.User{}, 0, fmt.Errorf("lock local account: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return identity.User{}, 0, fmt.Errorf("lock users (retry when user writes are idle): %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(`+localPasswordLockKey+`)`, "email:"+email); err != nil {
		return identity.User{}, 0, fmt.Errorf("lock local account address: %w", err)
	}

	// Select AND row-lock the matching account, so its address cannot change
	// under the password write, approval and grant that follow.
	ids, err := localAccountIDs(ctx, tx, email, rowLockUpdate)
	if err != nil {
		return identity.User{}, 0, err
	}

	var user identity.User
	created := false
	switch len(ids) {
	case 0:
		if !in.CreateIfMissing {
			return identity.User{}, 0, sql.ErrNoRows
		}
		user, err = insertLocalUser(ctx, tx, email, in.Name)
		if err != nil {
			return identity.User{}, 0, err
		}
		created = true
	case 1:
		var disabled bool
		user, disabled, err = lockedLocalAccountTx(ctx, tx, ids[0], email)
		if err != nil {
			return identity.User{}, 0, err
		}
		if in.bootstrap && disabled {
			return identity.User{}, 0, ErrLocalAccountDisabled
		}
		// Selecting by email alone does not prove the person given this
		// password controls an external identity already bound to the row:
		// no local-password write (set-password, with or without --create or
		// --if-missing, or bootstrap) adopts one whose address that identity
		// provider has not verified. A verified external account, or a local
		// one, is the operator's stated target and may be adopted.
		if unverifiedExternal(user) {
			return identity.User{}, 0, ErrLocalAccountUnverified
		}
	default:
		return identity.User{}, 0, ErrAmbiguousLocalEmail
	}

	if localPasswordWriteHook != nil {
		localPasswordWriteHook()
	}

	// Lock the credential row (when there is one) before anything is revoked.
	hasCredential := false
	var oldHash string
	switch err := tx.QueryRowContext(ctx, `
SELECT password_hash FROM local_credentials WHERE user_id = $1 FOR UPDATE`, user.ID).Scan(&oldHash); {
	case err == nil:
		hasCredential = true
	case errors.Is(err, sql.ErrNoRows):
	default:
		return identity.User{}, 0, fmt.Errorf("lock local credential: %w", err)
	}
	if in.bootstrap && hasCredential {
		return identity.User{}, 0, ErrLocalPasswordExists
	}
	if in.OnlyIfMissing && hasCredential {
		return user, LocalPasswordUnchanged, nil
	}

	// An operator giving this address a password is the verification of the
	// address on a deployment with no mail: record it on the account in the
	// same transaction, so the sessions it issues and the sign-in response
	// (both read users.email_verified) agree. A new local account is
	// inserted verified already.
	// The account a PENDING bootstrap is bound to keeps the credential that
	// bootstrap recorded until bootstrap completes: replacing it would make
	// the resume refuse (fingerprint mismatch) with no way forward. The
	// caller holds the deployment lock (shared for set-password), and the
	// pending row is only written under it exclusively, so this read is
	// stable. Bootstrap's own provisioning never reaches here with a row.
	if !in.bootstrap && hasCredential {
		var pendingEmail string
		switch err := tx.QueryRowContext(ctx, `
SELECT email FROM local_bootstrap WHERE id = 1 AND state = 'pending' AND user_id = $1`, user.ID).Scan(&pendingEmail); {
		case err == nil:
			return identity.User{}, 0, fmt.Errorf("%w (%s); finish it first with `bootstrap-admin --email %s`, "+
				"then reset the password", ErrBootstrapPendingForAccount, pendingEmail, pendingEmail)
		case !errors.Is(err, sql.ErrNoRows):
			return identity.User{}, 0, fmt.Errorf("check pending bootstrap: %w", err)
		}
	}

	if !created && !user.EmailVerified {
		if _, err := tx.ExecContext(ctx, `
UPDATE users SET email_verified = true, updated_at = now() WHERE id = $1`, user.ID); err != nil {
			return identity.User{}, 0, fmt.Errorf("mark address verified: %w", err)
		}
		user.EmailVerified = true
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO local_credentials (user_id, password_hash)
VALUES ($1, $2)
ON CONFLICT (user_id) DO UPDATE SET
  password_hash = EXCLUDED.password_hash,
  failed_attempts = 0,
  locked_until = NULL,
  password_changed_at = now(),
  updated_at = now()`, user.ID, in.Hash); err != nil {
		return identity.User{}, 0, fmt.Errorf("write local password: %w", err)
	}
	if !created {
		if _, err := tx.ExecContext(ctx, `
UPDATE refresh_tokens SET revoked_at = now()
WHERE revoked_at IS NULL AND user_id = $1`, user.ID); err != nil {
			return identity.User{}, 0, fmt.Errorf("revoke sessions after password change: %w", err)
		}
		return user, LocalPasswordUpdated, nil
	}
	return user, LocalPasswordCreated, nil
}

// BootstrapAdminInput names the deployment's first administrator.
type BootstrapAdminInput struct {
	Email string // normalized
	Name  string
	Hash  string // argon2id PHC string
	// InviteID is the id used if the address needs a new approved invite
	// (the internal/invited gate); an existing invite is reused.
	InviteID string
}

// BootstrapAdminResult says what BootstrapLocalAdmin did.
type BootstrapAdminResult struct {
	// AlreadyCompleted: a previous bootstrap finished; nothing was done.
	AlreadyCompleted bool
	// CompletedEmail is the address recorded by the bootstrap that finished.
	CompletedEmail string
	User           identity.User
	// Created: this run created the account (otherwise it attached the
	// password to an existing account that had none).
	Created bool
	// Resumed: this run completed an interrupted bootstrap of the same
	// address; that run's account and password were kept and the password
	// supplied now was not used.
	Resumed         bool
	OwnerNewlyGiven bool
}

// ErrBootstrapNeedsPassword reports a bootstrap with no record to resume and
// no password to provision a new one with.
var ErrBootstrapNeedsPassword = errors.New("no bootstrap is pending: a password is required to start one")

// ErrBootstrapPendingForAccount reports a password write to the account a
// pending bootstrap is bound to: replacing its credential would make the
// bootstrap unresumable (its fingerprint would no longer match).
var ErrBootstrapPendingForAccount = errors.New("a pending first-administrator bootstrap is bound to this account's password")

// ErrBootstrapPendingOther reports an interrupted bootstrap for a different
// address. Bootstrap resumes only the identity it recorded.
var ErrBootstrapPendingOther = errors.New("an interrupted bootstrap for another address is pending")

// Bootstrap states reported by LocalBootstrapStatus.
const (
	BootstrapStateNone     = "none"
	BootstrapStatePending  = "pending"
	BootstrapStateComplete = "complete"
)

// LocalBootstrapStatus reports the first-administrator bootstrap's state
// (none, pending or complete) and, when pending, the address it will resume
// for. It takes no lock; it is for the installer to decide what to run.
func (s *Store) LocalBootstrapStatus(ctx context.Context) (state, email string, err error) {
	if s == nil {
		return "", "", ErrNoCredential
	}
	err = s.db.QueryRowContext(ctx, `SELECT state, email FROM local_bootstrap WHERE id = 1`).Scan(&state, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return BootstrapStateNone, "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read local bootstrap record: %w", err)
	}
	return state, email, nil
}

// localPasswordWriteHook, when set (tests only), runs inside the credential
// transaction after the target is selected and before the password is
// written.
var localPasswordWriteHook func()

// errBootstrapInterrupted is the test seam for an interrupted bootstrap.
var errBootstrapInterrupted = errors.New("bootstrap interrupted")

// bootstrapFailpoint, when set (tests only), runs between the steps of a
// bootstrap and may fail it there.
var bootstrapFailpoint func(step string) error

// bootstrapTxFailpoint, when set (tests only), runs at the steps inside the
// verifying transaction and receives that transaction, so a test can act on
// exactly that session (for example terminate its own backend).
var bootstrapTxFailpoint func(step string, tx *sql.Tx) error

// LocalBootstrapCompleted reports whether the first-administrator bootstrap
// has completed, and for which address. It takes no lock: callers use it only
// to skip work early; BootstrapLocalAdmin rechecks under its lock.
func (s *Store) LocalBootstrapCompleted(ctx context.Context) (string, bool, error) {
	if s == nil {
		return "", false, ErrNoCredential
	}
	var email string
	err := s.db.QueryRowContext(ctx, `SELECT email FROM local_bootstrap WHERE id = 1 AND state = 'complete'`).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read local bootstrap record: %w", err)
	}
	return email, true, nil
}

// BootstrapLocalAdmin performs the installer's one-time first-administrator
// bootstrap, tracked by the single local_bootstrap row:
//
//   - complete: nothing is done, whatever accounts exist or were removed.
//   - pending (an interrupted run): resumed only for the SAME address, and
//     with the user ID and credential that run recorded; another address is
//     refused (ErrBootstrapPendingOther).
//   - absent: the account and password are provisioned and the pending row,
//     bound to that user ID and a fingerprint of that credential, is written
//     in ONE transaction. An address that already has a local password, that
//     several people share, or whose account is disabled is refused:
//     bootstrap never adopts a credential it did not set and never creates a
//     second account beside an existing one.
//
// A run therefore has exactly two commit boundaries, both on the locking
// session:
//
//  1. Provisioning (only when no row exists): the account, its password, a
//     new account's platform Member baseline and the 'pending' row commit
//     together.
//  2. Completion: one transaction takes the users table lock and verifies the
//     target (the address still resolves to exactly the recorded user, who is
//     live, human, enabled and not an unverified external identity, and whose
//     credential is still the one bootstrap provisioned; otherwise
//     ErrBootstrapTargetChanged and friends). In that SAME transaction it
//     writes the approval (EnsureApprovedInviteTx), the durable platform
//     Owner grant with its version bump and audit row (EnsurePlatformOwnerTx,
//     not Admin and not an expiring one) and marks the row 'complete'. Either
//     all of it commits or none of it does.
//
// An interruption between the two leaves the row 'pending'; the next run for
// the same address resumes at step 2 without a password.
//
// The deployment lock is held EXCLUSIVELY for the whole run, on one dedicated
// session; every ordinary password write holds it shared.
func (s *Store) BootstrapLocalAdmin(ctx context.Context, in BootstrapAdminInput) (out BootstrapAdminResult, err error) {
	if s == nil {
		return BootstrapAdminResult{}, ErrNoCredential
	}
	// The hash is needed only to provision a NEW bootstrap; resuming a
	// pending one uses the credential it recorded and needs none.
	email, err := passwordauth.NormalizeEmail(in.Email)
	if err != nil {
		return BootstrapAdminResult{}, fmt.Errorf("%w: %w", ErrInvalidCredential, err)
	}
	if in.Hash != "" {
		if _, err := localpassword.ParseHash(in.Hash); err != nil {
			return BootstrapAdminResult{}, fmt.Errorf("%w: %w", ErrInvalidCredential, err)
		}
	}
	if strings.TrimSpace(in.InviteID) == "" {
		return BootstrapAdminResult{}, errors.New("bootstrap admin: an invite id is required")
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return BootstrapAdminResult{}, fmt.Errorf("bootstrap admin: connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(`+localPasswordLockKey+`)`, localDeploymentLock); err != nil {
		return BootstrapAdminResult{}, fmt.Errorf("bootstrap admin: lock local accounts: %w", err)
	}
	defer func() {
		// A session lock outlives the statement: release it before the
		// connection returns to the pool, or discard the connection.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, uerr := conn.ExecContext(uctx, `SELECT pg_advisory_unlock(`+localPasswordLockKey+`)`, localDeploymentLock); uerr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	var recEmail, recState, recFingerprint string
	var recUserID int64
	switch err := conn.QueryRowContext(ctx, `
SELECT email, user_id, credential_fingerprint, state FROM local_bootstrap WHERE id = 1`).Scan(&recEmail, &recUserID, &recFingerprint, &recState); {
	case errors.Is(err, sql.ErrNoRows):
		// 1. Provision the account and record the pending bootstrap together.
		// Only this path needs a password.
		if in.Hash == "" {
			return BootstrapAdminResult{}, ErrBootstrapNeedsPassword
		}
		user, outcome, fingerprint, err := s.provisionBootstrapAccount(ctx, conn, email, in)
		if err != nil {
			return BootstrapAdminResult{}, err
		}
		out = BootstrapAdminResult{User: user, Created: outcome == LocalPasswordCreated}
		recUserID, recFingerprint = user.ID, fingerprint
	case err != nil:
		return BootstrapAdminResult{}, fmt.Errorf("bootstrap admin: read state: %w", err)
	case recState == "complete":
		return BootstrapAdminResult{AlreadyCompleted: true, CompletedEmail: recEmail}, nil
	case recEmail != email:
		return BootstrapAdminResult{}, fmt.Errorf("%w: %s (bootstrap only resumes that address)", ErrBootstrapPendingOther, recEmail)
	default:
		out = BootstrapAdminResult{Resumed: true}
	}
	if err := runBootstrapFailpoint("after-account"); err != nil {
		return out, err
	}

	// 2. Verify the target, under locks kept until completion.
	//
	// Row locks keep the selected account from being renamed or deleted, but
	// they cannot stop ANOTHER account from acquiring the address (an insert,
	// a rename or a restore elsewhere in users) after the uniqueness check.
	// So the transaction also takes SHARE ROW EXCLUSIVE on users: every user
	// write waits until this bootstrap has approved, granted and recorded
	// completion. That is acceptable because bootstrap runs once, at
	// installer start-up, and the hold is a few short statements; the
	// bounded lock_timeout makes a busy users table fail this run fast (the
	// pending record survives and the next run resumes). The approval, the
	// Owner grant and the completion are written in this same transaction
	// (steps 3-5), so nothing here waits on another session.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("bootstrap admin: begin verification: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s'`); err != nil {
		return out, fmt.Errorf("bootstrap admin: lock timeout: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return out, fmt.Errorf("bootstrap admin: lock users (retry when user writes are idle): %w", err)
	}
	user, err := verifyBootstrapTarget(ctx, tx, email, recUserID, recFingerprint)
	if err != nil {
		return out, err
	}
	out.User = user
	if err := runBootstrapFailpointTx("after-verify", tx); err != nil {
		return out, err
	}

	// 3. Approval of the address, in the verifying transaction.
	if _, err := s.EnsureApprovedInviteTx(ctx, tx, in.InviteID, email, 0); err != nil {
		return out, fmt.Errorf("bootstrap admin: approve %s: %w", email, err)
	}
	if err := runBootstrapFailpointTx("after-approval", tx); err != nil {
		return out, err
	}

	// 4. Durable platform Owner, exactly, for the recorded account: the
	// audited write (version bump and audit row) in the same transaction.
	if out.OwnerNewlyGiven, err = s.EnsurePlatformOwnerTx(ctx, tx, user.ID); err != nil {
		return out, fmt.Errorf("bootstrap admin: grant platform owner: %w", err)
	}
	if err := runBootstrapFailpointTx("after-owner", tx); err != nil {
		return out, err
	}

	// 5. Complete, last, while the verification locks are still held.
	res, err := tx.ExecContext(ctx, `
UPDATE local_bootstrap SET state = 'complete', completed_at = now()
WHERE id = 1 AND state = 'pending' AND user_id = $1 AND credential_fingerprint = $2`, user.ID, recFingerprint)
	if err != nil {
		return out, fmt.Errorf("bootstrap admin: record completion: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return out, fmt.Errorf("bootstrap admin: record completion: %w", err)
	}
	if n != 1 {
		return out, fmt.Errorf("bootstrap admin: record completion: pending record changed (%d rows)", n)
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("bootstrap admin: commit completion: %w", err)
	}
	return out, nil
}

// ErrBootstrapTargetChanged reports that a pending bootstrap's account no
// longer matches what bootstrap recorded.
var ErrBootstrapTargetChanged = errors.New("the pending bootstrap's account changed")

// credentialFingerprintSQL fingerprints the stored PHC string (never the
// password) so bootstrap can tell its own credential from a replacement.
const credentialFingerprintSQL = `encode(sha256(convert_to(password_hash, 'UTF8')), 'hex')` //nolint:gosec // G101: a SQL expression over the stored hash column, not a credential

// verifyBootstrapTarget checks, under row locks held by tx, that email still
// resolves to exactly userID (live, human), that the account is enabled, and
// that its credential is still the one bootstrap provisioned.
func verifyBootstrapTarget(ctx context.Context, tx *sql.Tx, email string, userID int64, fingerprint string) (identity.User, error) {
	ids, err := localAccountIDs(ctx, tx, email, rowLockShare)
	if err != nil {
		return identity.User{}, fmt.Errorf("bootstrap admin: verify: %w", err)
	}
	if len(ids) != 1 || ids[0] != userID {
		return identity.User{}, fmt.Errorf("%w: %s no longer resolves to exactly user %d; "+
			"resolve the accounts with this address before retrying", ErrBootstrapTargetChanged, email, userID)
	}
	user, disabled, err := lockedLocalAccountTx(ctx, tx, userID, email)
	if errors.Is(err, ErrLocalAccountChanged) {
		return identity.User{}, fmt.Errorf("%w: user %d no longer carries %s", ErrBootstrapTargetChanged, userID, email)
	}
	if err != nil {
		return identity.User{}, fmt.Errorf("bootstrap admin: verify: %w", err)
	}
	if disabled {
		// A pending bootstrap resumes only for its recorded address, so
		// "choose another address" would only lead to ErrBootstrapPendingOther.
		return identity.User{}, fmt.Errorf("bootstrap admin: the pending bootstrap's account %s (user %d): %w; "+
			"re-enable that account, then rerun bootstrap-admin with --email %s", email, userID, ErrLocalAccountDisabled, email)
	}
	if unverifiedExternal(user) {
		return identity.User{}, fmt.Errorf("bootstrap admin: the pending bootstrap's account %s (user %d): %w; "+
			"verify the address with its identity provider, then rerun bootstrap-admin with --email %s", email, userID, ErrLocalAccountUnverified, email)
	}
	var current string
	switch err := tx.QueryRowContext(ctx, `
SELECT `+credentialFingerprintSQL+` FROM local_credentials WHERE user_id = $1 FOR SHARE`, userID).Scan(&current); {
	case errors.Is(err, sql.ErrNoRows):
		return identity.User{}, fmt.Errorf("%w: user %d no longer has the local password bootstrap set", ErrBootstrapTargetChanged, userID)
	case err != nil:
		return identity.User{}, fmt.Errorf("bootstrap admin: verify credential: %w", err)
	case current != fingerprint:
		return identity.User{}, fmt.Errorf("%w: the local password of %s was replaced after bootstrap set it", ErrBootstrapTargetChanged, email)
	}
	return user, nil
}

// provisionBootstrapAccount creates (or attaches a password to) the
// bootstrap account and records the pending bootstrap, bound to the user and
// a fingerprint of the credential, in one transaction on the locking
// session. It never adopts an existing local password and never targets a
// disabled account.
func (s *Store) provisionBootstrapAccount(ctx context.Context, conn *sql.Conn, email string, in BootstrapAdminInput) (identity.User, LocalPasswordOutcome, string, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	user, outcome, err := setLocalPasswordTx(ctx, tx, email, LocalPasswordInput{
		Email: email, Name: in.Name, Hash: in.Hash, CreateIfMissing: true, bootstrap: true,
	})
	switch {
	case errors.Is(err, ErrLocalPasswordExists):
		// No pending record exists here, so another address is a valid way on.
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: %s already has a local password that bootstrap did not set; "+
			"refusing to adopt it. To finish installer setup, configure a first-administrator address that has no "+
			"local password and rerun bootstrap-admin. (set-password --platform-owner would make this existing account "+
			"an Owner, but it does not complete bootstrap: the installer would keep refusing this address.)", email)
	case errors.Is(err, ErrLocalAccountDisabled):
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: %s: %w; enable that account, or configure a different "+
			"first-administrator address, and rerun bootstrap-admin", email, err)
	case errors.Is(err, ErrLocalAccountUnverified):
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: %s: %w; bootstrap will not adopt it, because a password "+
			"does not prove control of that identity. Verify the address with its identity provider or resolve that account, "+
			"or configure a different first-administrator address, and rerun bootstrap-admin", email, err)
	case errors.Is(err, ErrAmbiguousLocalEmail):
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: %s: %w", email, err)
	case err != nil:
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: account: %w", err)
	}
	var fingerprint string
	if err := tx.QueryRowContext(ctx, `
INSERT INTO local_bootstrap (id, email, user_id, credential_fingerprint, state)
SELECT 1, $1, $2, `+credentialFingerprintSQL+`, 'pending' FROM local_credentials WHERE user_id = $2
RETURNING credential_fingerprint`, email, user.ID).Scan(&fingerprint); err != nil {
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: record pending: %w", err)
	}
	// The new account's Member baseline, on this pinned session and in this
	// transaction: no second pool connection is needed while the exclusive
	// deployment lock is held.
	if outcome == LocalPasswordCreated {
		if err := s.grantNewLocalAccountBaseline(ctx, tx, user.ID); err != nil {
			return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return identity.User{}, 0, "", fmt.Errorf("bootstrap admin: commit account: %w", err)
	}
	return user, outcome, fingerprint, nil
}

func runBootstrapFailpointTx(step string, tx *sql.Tx) error {
	if err := runBootstrapFailpoint(step); err != nil {
		return err
	}
	if bootstrapTxFailpoint == nil {
		return nil
	}
	return bootstrapTxFailpoint(step, tx)
}

func runBootstrapFailpoint(step string) error {
	if bootstrapFailpoint == nil {
		return nil
	}
	return bootstrapFailpoint(step)
}

// insertLocalUser creates the users row of a new local account inside the
// provisioning transaction, with the values UpsertUser's insert branch sets
// for a new identity: provider local, issuer tokamak-local, a fresh UUID
// subject (so UpsertUser's refresh and rebind paths could never have matched
// it), the address's local part as username and a verified email.
func insertLocalUser(ctx context.Context, tx *sql.Tx, email, name string) (identity.User, error) {
	username := email
	if local, _, ok := strings.Cut(email, "@"); ok && local != "" {
		username = local
	}
	var u identity.User
	err := tx.QueryRowContext(ctx, `
INSERT INTO users (auth_provider, issuer, subject, username, email, name, picture, updated_at, email_verified)
VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), NULL, now(), NULLIF($5, '') IS NOT NULL)
`+upsertUserReturning,
		localpassword.Provider, localpassword.Issuer, uuid.NewString(), username, email, strings.TrimSpace(name)).Scan(
		&u.ID, &u.PublicID, &u.AuthProvider, &u.Issuer, &u.Subject,
		&u.Username, &u.Email, &u.Name, &u.Picture,
		&u.ActiveOrganizationID, &u.CreatedAt, &u.UpdatedAt, &u.EmailVerified,
	)
	if err != nil {
		return identity.User{}, fmt.Errorf("create local account: %w", err)
	}
	return u, nil
}

// lockedLocalAccountTx re-reads, inside the caller's transaction, an account
// selected by localAccountIDs under a row lock, and requires it to still
// match the selection predicates (the address, live, human). The row lock
// was taken by the selecting query, so the account cannot be renamed,
// deleted or reclassified until the transaction ends; a mismatch here means
// it changed between selection and lock (ErrLocalAccountChanged). disabled
// reports the account's disabled state, which only bootstrap refuses.
func lockedLocalAccountTx(ctx context.Context, tx *sql.Tx, id int64, email string) (identity.User, bool, error) {
	var u identity.User
	var disabled bool
	err := tx.QueryRowContext(ctx, `
SELECT id, public_id, auth_provider, issuer, subject,
       COALESCE(username, ''), COALESCE(email, ''), COALESCE(name, ''), COALESCE(picture, ''),
       COALESCE(active_organization_id, 0), created_at, updated_at, email_verified,
       disabled_at IS NOT NULL
FROM users
WHERE id = $1 AND lower(email) = $2 AND deleted_at IS NULL AND principal_kind = 'human'`, id, email).Scan(
		&u.ID, &u.PublicID, &u.AuthProvider, &u.Issuer, &u.Subject,
		&u.Username, &u.Email, &u.Name, &u.Picture,
		&u.ActiveOrganizationID, &u.CreatedAt, &u.UpdatedAt, &u.EmailVerified,
		&disabled,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.User{}, false, ErrLocalAccountChanged
	}
	if err != nil {
		return identity.User{}, false, fmt.Errorf("find account for local password: %w", err)
	}
	return u, disabled, nil
}
