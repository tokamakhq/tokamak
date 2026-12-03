package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
	"tokamak/auth/internal/domain/rbac"
)

func TestLocalPasswordLifecycle(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")

	if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("without --create a missing account is reported: %v", err)
	}
	user, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "Ann@Example.com", Name: "Ann", Hash: h1, CreateIfMissing: true})
	if err != nil || outcome != LocalPasswordCreated {
		t.Fatalf("create: %v %v", outcome, err)
	}
	if user.Issuer != localpassword.Issuer || user.AuthProvider != localpassword.Provider || !user.EmailVerified || user.Email != "ann@example.com" {
		t.Fatalf("unexpected local account: %+v", user)
	}

	cred, found, err := store.LocalCredentialByEmail(ctx, "ANN@example.com")
	if err != nil || !found || cred.UserID != user.ID || cred.Hash != h1 || cred.Disabled || cred.LockedUntil != nil {
		t.Fatalf("lookup: %+v %v %v", cred, found, err)
	}

	// Failures count up and lock at the threshold, which resets the counter.
	for i := 0; i < 2; i++ {
		if _, err := store.RecordLocalLoginFailure(ctx, user.ID, h1, 3, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 2 || cred.Locked(time.Now()) {
		t.Fatalf("below the threshold: %+v", cred)
	}
	_, _ = store.RecordLocalLoginFailure(ctx, user.ID, h1, 3, time.Minute)
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 0 || !cred.Locked(time.Now()) {
		t.Fatalf("at the threshold the account locks: %+v", cred)
	}
	// A verified password never finalizes under a LIVE lock, and never clears it.
	if ok, err := store.FinalizeLocalLogin(ctx, user.ID, h1); err != nil || ok {
		t.Fatalf("finalization under an active lock must refuse: %v %v", ok, err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if !cred.Locked(time.Now()) {
		t.Fatal("success must never clear an active lock")
	}
	// Once the lock has expired, success clears it and the counter.
	if _, err := store.db.ExecContext(ctx, `UPDATE local_credentials SET locked_until = now() - interval '1 second', failed_attempts = 2 WHERE user_id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.FinalizeLocalLogin(ctx, user.ID, "$argon2id$not-the-verified-hash"); err != nil || ok {
		t.Fatalf("finalization with a stale hash must refuse: %v %v", ok, err)
	}
	if ok, err := store.FinalizeLocalLogin(ctx, user.ID, h1); err != nil || !ok {
		t.Fatalf("finalization after the lock expired: %v %v", ok, err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.LockedUntil != nil || cred.FailedAttempts != 0 {
		t.Fatalf("success clears an expired lock and the counter: %+v", cred)
	}
	if current, err := store.LocalCredentialStillCurrent(ctx, user.ID, h1); err != nil || !current {
		t.Fatalf("recheck of the current hash: %v %v", current, err)
	}

	// A password change keeps the account, clears the lock and revokes refresh tokens.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO refresh_tokens (user_id, token_hash, expires_at) VALUES ($1, 'h', now() + interval '1 hour')`, user.ID); err != nil {
		t.Fatal(err)
	}
	_, _ = store.RecordLocalLoginFailure(ctx, user.ID, h1, 1, time.Minute)
	h2, _ := localpassword.Hash("second password value")
	again, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2})
	if err != nil || outcome != LocalPasswordUpdated || again.ID != user.ID {
		t.Fatalf("update: %+v %v %v", again, outcome, err)
	}
	if current, err := store.LocalCredentialStillCurrent(ctx, user.ID, h1); err != nil || current {
		t.Fatalf("a replaced hash is no longer current: %v %v", current, err)
	}
	if ok, err := store.FinalizeLocalLogin(ctx, user.ID, h1); err != nil || ok {
		t.Fatalf("a sign-in that verified the old hash must not finalize: %v %v", ok, err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.Hash != h2 || cred.LockedUntil != nil {
		t.Fatalf("after change: %+v", cred)
	}
	var live int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM refresh_tokens WHERE user_id = $1 AND revoked_at IS NULL`, user.ID).Scan(&live); err != nil || live != 0 {
		t.Fatalf("refresh tokens must be revoked on a password change: %d %v", live, err)
	}

	// A disabled account is reported as such.
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if !cred.Disabled {
		t.Fatal("disabled accounts must be visible to the verifier")
	}
}

func TestLocalPasswordAttachesToAnExistingAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	existing, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "bob@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := localpassword.Hash("a password value")
	user, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h, CreateIfMissing: true})
	if err != nil || outcome != LocalPasswordUpdated || user.ID != existing.ID {
		t.Fatalf("an existing person keeps their account: %+v %v %v", user, outcome, err)
	}
	if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://other.example.com", Subject: "kc-2", Email: "bob@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h}); !errors.Is(err, ErrAmbiguousLocalEmail) {
		t.Fatalf("two people with one address must not be guessed between: %v", err)
	}
}

func TestLocalPasswordConditionalModes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")
	h2, _ := localpassword.Hash("second password value")

	user, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "other@example.com", Hash: h1, CreateIfMissing: true})
	if err != nil || outcome != LocalPasswordCreated {
		t.Fatalf("create: %v %v", outcome, err)
	}
	var memberGrants int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM rbac_assignments WHERE principal_kind = 'user' AND principal_id = $1 AND scope_kind = 'platform'`, strconv.FormatInt(user.ID, 10)).Scan(&memberGrants); err != nil || memberGrants != 1 {
		t.Fatalf("a new local account holds the platform Member baseline like any new principal: %d %v", memberGrants, err)
	}

	// OnlyIfMissing leaves an existing password alone.
	if _, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "other@example.com", Hash: h2, OnlyIfMissing: true}); err != nil || outcome != LocalPasswordUnchanged {
		t.Fatalf("if-missing on an account with a password: %v %v", outcome, err)
	}
	cred, _, _ := store.LocalCredentialByEmail(ctx, "other@example.com")
	if cred.Hash != h1 {
		t.Fatal("if-missing must not replace the password")
	}
}

// Failures are charged only to the credential they were checked against and
// never while a lock is active.
func TestLocalPasswordFailureAccountingIsConditional(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")
	h2, _ := localpassword.Hash("second password value")
	user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	if counted, err := store.RecordLocalLoginFailure(ctx, user.ID, h2, 3, time.Minute); err != nil || counted {
		t.Fatalf("a failure checked against another hash is stale: %v %v", counted, err)
	}
	cred, _, _ := store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 0 {
		t.Fatalf("a stale failure charges nothing: %+v", cred)
	}
	for i := 0; i < 3; i++ {
		if counted, err := store.RecordLocalLoginFailure(ctx, user.ID, h1, 3, time.Minute); err != nil || !counted {
			t.Fatalf("failure %d: %v %v", i, counted, err)
		}
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if !cred.Locked(time.Now()) || cred.FailedAttempts != 0 {
		t.Fatalf("locked at the threshold: %+v", cred)
	}
	if counted, err := store.RecordLocalLoginFailure(ctx, user.ID, h1, 3, time.Minute); err != nil || counted {
		t.Fatalf("an in-flight failure arriving during a lock is not charged: %v %v", counted, err)
	}
	cred, _, _ = store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.FailedAttempts != 0 {
		t.Fatalf("the next window must start empty: %+v", cred)
	}
}

// Concurrent provisioning of one address converges on one account, and of
// several OnlyIfMissing runs exactly one writes.
func TestLocalPasswordProvisioningIsSerialized(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const n = 6
	hashes := make([]string, n)
	for i := range hashes {
		hashes[i], _ = localpassword.Hash(fmt.Sprintf("password value %d", i))
	}
	outcomes := make([]LocalPasswordOutcome, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, outcomes[i], errs[i] = store.SetLocalPassword(ctx, LocalPasswordInput{
				Email: "race@example.com", Hash: hashes[i], CreateIfMissing: true, OnlyIfMissing: true,
			})
		}(i)
	}
	wg.Wait()
	created, unchanged, winner := 0, 0, -1
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("run %d: %v", i, errs[i])
		}
		switch outcomes[i] {
		case LocalPasswordCreated:
			created++
			winner = i
		case LocalPasswordUnchanged:
			unchanged++
		default:
			t.Fatalf("run %d: unexpected outcome %v", i, outcomes[i])
		}
	}
	if created != 1 || unchanged != n-1 {
		t.Fatalf("exactly one run creates: created=%d unchanged=%d", created, unchanged)
	}
	var accounts int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE lower(email) = 'race@example.com'`).Scan(&accounts); err != nil || accounts != 1 {
		t.Fatalf("one address, one account: %d %v", accounts, err)
	}
	cred, found, err := store.LocalCredentialByEmail(ctx, "race@example.com")
	if err != nil || !found || cred.Hash != hashes[winner] {
		t.Fatalf("the creator's password is kept: %v %v", found, err)
	}
}

func bootstrapInput(t *testing.T, store *Store, email, password string) BootstrapAdminInput {
	t.Helper()
	h, err := localpassword.Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	_ = store
	return BootstrapAdminInput{Email: email, Hash: h, InviteID: fmt.Sprintf("inv_boot_%d", time.Now().UnixNano())}
}

// isPlatformOwner checks for the platform Owner role exactly (Admin is not Owner).
func isPlatformOwner(t *testing.T, store *Store, userID int64) bool {
	t.Helper()
	roleID, err := store.systemRoleID(context.Background(), "platform", "owner")
	if err != nil {
		t.Fatal(err)
	}
	has, err := store.hasDurablePlatformRole(context.Background(), strconv.FormatInt(userID, 10), roleID)
	if err != nil {
		t.Fatal(err)
	}
	return has
}

func inviteApproved(t *testing.T, store *Store, email string) bool {
	t.Helper()
	var n int
	if err := store.db.QueryRowContext(context.Background(), `SELECT count(*) FROM invite_requests WHERE lower(email) = $1 AND status IN ('approved', 'used') AND deleted_at IS NULL`, email).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func setBootstrapFailpoint(t *testing.T, at string) {
	t.Helper()
	bootstrapFailpoint = func(step string) error {
		if step == at {
			return errBootstrapInterrupted
		}
		return nil
	}
	t.Cleanup(func() { bootstrapFailpoint = nil })
}

func bootstrapState(t *testing.T, store *Store) (email string, userID int64, state string) {
	t.Helper()
	err := store.db.QueryRowContext(context.Background(), `SELECT email, user_id, state FROM local_bootstrap WHERE id = 1`).Scan(&email, &userID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return email, userID, state
}

// The bootstrap runs once: after it completes, a second run is a no-op even
// when every local credential and the first owner have been removed.
func TestLocalBootstrapRunsOnce(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "first password value"))
	if err != nil || !res.Created || res.AlreadyCompleted {
		t.Fatalf("first bootstrap: %+v %v", res, err)
	}
	if !isPlatformOwner(t, store, res.User.ID) || !inviteApproved(t, store, "owner@example.com") {
		t.Fatal("the first administrator is approved and platform Owner")
	}
	if email, uid, state := bootstrapState(t, store); email != "owner@example.com" || uid != res.User.ID || state != "complete" {
		t.Fatalf("completion record: %q %d %q", email, uid, state)
	}
	if done, ok, err := store.LocalBootstrapCompleted(ctx); err != nil || !ok || done != "owner@example.com" {
		t.Fatalf("completion check: %q %v %v", done, ok, err)
	}

	if _, err := store.db.ExecContext(ctx, `DELETE FROM local_credentials`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET deleted_at = now() WHERE id = $1`, res.User.ID); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"owner@example.com", "someone@example.com"} {
		again, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, email, "second password value"))
		if err != nil || !again.AlreadyCompleted || again.CompletedEmail != "owner@example.com" {
			t.Fatalf("%s: a completed bootstrap is a no-op: %+v %v", email, again, err)
		}
	}
	var live, creds int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE lower(email) IN ('owner@example.com', 'someone@example.com') AND deleted_at IS NULL`).Scan(&live); err != nil || live != 0 {
		t.Fatalf("no account was recreated: %d %v", live, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM local_credentials`).Scan(&creds); err != nil || creds != 0 {
		t.Fatalf("no password was written: %d %v", creds, err)
	}
}

// An interrupted bootstrap is recorded as pending for its account; a retry
// for the same address resumes it, keeping the password it set.
func TestLocalBootstrapRepairsAnInterruptedRun(t *testing.T) {
	for _, step := range []string{"after-account", "after-verify", "after-approval", "after-owner"} {
		t.Run(step, func(t *testing.T) {
			store := openTestStore(t)
			ctx := context.Background()
			first := bootstrapInput(t, store, "owner@example.com", "first password value")
			setBootstrapFailpoint(t, step)
			if _, err := store.BootstrapLocalAdmin(ctx, first); !errors.Is(err, errBootstrapInterrupted) {
				t.Fatalf("interrupted run: %v", err)
			}
			email, uid, state := bootstrapState(t, store)
			if email != "owner@example.com" || uid == 0 || state != "pending" {
				t.Fatalf("an interrupted run is pending for its account: %q %d %q", email, uid, state)
			}
			if _, ok, err := store.LocalBootstrapCompleted(ctx); err != nil || ok {
				t.Fatalf("pending is not complete: %v %v", ok, err)
			}
			bootstrapFailpoint = nil

			res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "second password value"))
			if err != nil || res.AlreadyCompleted || res.Created || !res.Resumed || res.User.ID != uid {
				t.Fatalf("retry resumes the recorded account: %+v %v", res, err)
			}
			cred, _, _ := store.LocalCredentialByEmail(ctx, "owner@example.com")
			if cred.Hash != first.Hash {
				t.Fatal("the retry keeps the interrupted run's password")
			}
			if !isPlatformOwner(t, store, uid) || !inviteApproved(t, store, "owner@example.com") {
				t.Fatal("the retry repairs approval and the Owner grant")
			}
			if _, _, state := bootstrapState(t, store); state != "complete" {
				t.Fatalf("the retry completes: %q", state)
			}
		})
	}
}

// A pending bootstrap is resumed only for its own address: a restart
// configured with another email is refused and grants nothing.
func TestLocalBootstrapPendingRefusesAnotherAddress(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	setBootstrapFailpoint(t, "after-owner")
	ann, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "first password value"))
	if !errors.Is(err, errBootstrapInterrupted) {
		t.Fatalf("interrupted run: %v", err)
	}
	bootstrapFailpoint = nil

	_, err = store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "bob@example.com", "second password value"))
	if !errors.Is(err, ErrBootstrapPendingOther) || !strings.Contains(err.Error(), "ann@example.com") {
		t.Fatalf("another address must be refused, naming the pending one: %v", err)
	}
	var bobs int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE lower(email) = 'bob@example.com'`).Scan(&bobs); err != nil || bobs != 0 {
		t.Fatalf("no account for the other address: %d %v", bobs, err)
	}
	if email, uid, state := bootstrapState(t, store); email != "ann@example.com" || uid != ann.User.ID || state != "pending" {
		t.Fatalf("the pending record is untouched: %q %d %q", email, uid, state)
	}
	if res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "third password value")); err != nil || !res.Resumed {
		t.Fatalf("the pending address still completes: %+v %v", res, err)
	}
}

// Once the bootstrap has completed, naming another account grants it nothing.
func TestLocalBootstrapNeverGrantsAnAccountItDidNotProvision(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	if _, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "first password value")); err != nil {
		t.Fatal(err)
	}
	h, _ := localpassword.Hash("operator set password")
	bob, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "bob@example.com", "another password value"))
	if err != nil || !res.AlreadyCompleted {
		t.Fatalf("bootstrap after completion: %+v %v", res, err)
	}
	if isPlatformOwner(t, store, bob.ID) {
		t.Fatal("bootstrap must not grant Owner to an account it did not provision")
	}
	cred, _, _ := store.LocalCredentialByEmail(ctx, "bob@example.com")
	if cred.Hash != h {
		t.Fatal("bootstrap must not touch another account's password")
	}
}

// Bootstrap never adopts a password it did not set: an ordinary write that
// commits first (bootstrap waits for it on the deployment lock) makes the
// bootstrap refuse, with no pending record, approval or grant.
func TestLocalBootstrapRefusesAnAccountProvisionedFirst(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(`+localPasswordLockKey+`)`, localDeploymentLock); err != nil {
		t.Fatal(err)
	}
	h, _ := localpassword.Hash("operator set password")
	ordinary, _, err := setLocalPasswordTx(ctx, tx, "owner@example.com", LocalPasswordInput{Email: "owner@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		res BootstrapAdminResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "bootstrap password value"))
		done <- result{res, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("bootstrap must wait for an ordinary write in flight: %+v %v", r.res, r.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err == nil || !strings.Contains(r.err.Error(), "refusing to adopt") {
		t.Fatalf("bootstrap must refuse an account it did not provision: %+v %v", r.res, r.err)
	}
	cred, _, _ := store.LocalCredentialByEmail(ctx, "owner@example.com")
	if cred.Hash != h {
		t.Fatal("the operator's password is untouched")
	}
	if isPlatformOwner(t, store, ordinary.ID) || inviteApproved(t, store, "owner@example.com") {
		t.Fatal("a refused bootstrap approves and grants nothing")
	}
	if email, _, _ := bootstrapState(t, store); email != "" {
		t.Fatalf("a refused bootstrap records nothing: %q", email)
	}
	// The session lock was released: an ordinary write proceeds at once.
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, _, err := store.SetLocalPassword(wctx, LocalPasswordInput{Email: "later@example.com", Hash: h, CreateIfMissing: true}); err != nil {
		t.Fatalf("the deployment lock must be released after bootstrap: %v", err)
	}
}

// An existing account WITHOUT a local password (and an ambiguous address)
// is handled: the first gets its password attached and Owner exactly, even
// when it is already a platform Admin; the second is refused.
func TestLocalBootstrapExistingAccounts(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	existing, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "ann@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	adminRole, err := store.systemRoleID(ctx, "platform", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Assign(ctx, rbac.AssignInput{PrincipalKind: rbac.PrincipalKindUser, PrincipalID: strconv.FormatInt(existing.ID, 10), RoleID: adminRole, ScopeKind: "platform"}); err != nil {
		t.Fatal(err)
	}
	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value"))
	if err != nil || res.Created || res.User.ID != existing.ID {
		t.Fatalf("bootstrap attaches to an account without a password: %+v %v", res, err)
	}
	if !res.OwnerNewlyGiven || !isPlatformOwner(t, store, existing.ID) {
		t.Fatal("a platform Admin is not an Owner: bootstrap must grant Owner")
	}

	other := openTestStore(t)
	for _, iss := range []string{"https://a.example.com", "https://b.example.com"} {
		if _, err := other.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: iss, Subject: "s", Email: "dup@example.com"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := other.BootstrapLocalAdmin(ctx, bootstrapInput(t, other, "dup@example.com", "bootstrap password value")); !errors.Is(err, ErrAmbiguousLocalEmail) {
		t.Fatalf("an ambiguous address is refused: %v", err)
	}
	if email, _, _ := bootstrapState(t, other); email != "" {
		t.Fatal("a refused bootstrap records nothing")
	}
}

// The CLI's Owner grant is exact and by user ID: an Admin gets Owner, an
// existing Owner is left alone, and an ambiguous address cannot be resolved.
func TestEnsurePlatformOwnerByUserIDIsExact(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "adm@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	adminRole, _ := store.systemRoleID(ctx, "platform", "admin")
	if _, err := store.Assign(ctx, rbac.AssignInput{PrincipalKind: rbac.PrincipalKindUser, PrincipalID: strconv.FormatInt(user.ID, 10), RoleID: adminRole, ScopeKind: "platform"}); err != nil {
		t.Fatal(err)
	}
	if given, err := store.EnsurePlatformOwnerByUserID(ctx, user.ID); err != nil || !given {
		t.Fatalf("a platform Admin receives Owner: %v %v", given, err)
	}
	if !isPlatformOwner(t, store, user.ID) {
		t.Fatal("Owner assignment present")
	}
	if given, err := store.EnsurePlatformOwnerByUserID(ctx, user.ID); err != nil || given {
		t.Fatalf("an Owner is left alone: %v %v", given, err)
	}

	resolved, err := store.ResolveLocalAccount(ctx, "ADM@example.com")
	if err != nil || resolved.ID != user.ID {
		t.Fatalf("resolve: %+v %v", resolved, err)
	}
	if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://other.example.com", Subject: "kc-9", Email: "adm@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ResolveLocalAccount(ctx, "adm@example.com"); !errors.Is(err, ErrAmbiguousLocalEmail) {
		t.Fatalf("an address two people share is refused: %v", err)
	}
	if _, err := store.ResolveLocalAccount(ctx, "nobody@example.com"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("no account: %v", err)
	}
}

// Concurrent bootstraps for different addresses: exactly one provisions.
func TestLocalBootstrapConcurrentRunsProvisionOnce(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	const n = 4
	results := make([]BootstrapAdminResult, n)
	errs := make([]error, n)
	inputs := make([]BootstrapAdminInput, n)
	for i := range inputs {
		inputs[i] = bootstrapInput(t, store, fmt.Sprintf("boot%d@example.com", i), "bootstrap password value")
	}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = store.BootstrapLocalAdmin(ctx, inputs[i])
		}(i)
	}
	wg.Wait()
	created := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("bootstrap %d: %v", i, errs[i])
		}
		if results[i].Created {
			created++
		} else if !results[i].AlreadyCompleted {
			t.Fatalf("bootstrap %d: %+v", i, results[i])
		}
	}
	var creds int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM local_credentials`).Scan(&creds); err != nil || created != 1 || creds != 1 {
		t.Fatalf("exactly one bootstrap provisions: created=%d creds=%d %v", created, creds, err)
	}
}

// A sign-in that finalized against the old hash rechecks it while a reset is
// in flight: the recheck waits for the reset to commit and sees it.
func TestLocalPasswordRecheckWaitsForAReset(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")
	h2, _ := localpassword.Hash("second password value")
	user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	// Hold the credential row lock the way a reset does while it revokes.
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE local_credentials SET password_hash = $2 WHERE user_id = $1`, user.ID, h2); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		current, err := store.LocalCredentialStillCurrent(ctx, user.ID, h1)
		if err != nil {
			t.Error(err)
		}
		done <- current
	}()
	select {
	case <-done:
		t.Fatal("the recheck must wait for an in-flight reset")
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if current := <-done; current {
		t.Fatal("after the reset commits the old hash is stale")
	}
}

// A disabled account is never a bootstrap target: refused fresh (with no
// duplicate account created beside it) and refused on resume.
func TestLocalBootstrapRefusesADisabledAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	existing, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "ann@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, existing.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value")); !errors.Is(err, ErrLocalAccountDisabled) {
		t.Fatalf("a disabled target is refused: %v", err)
	}
	var accounts int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE lower(email) = 'ann@example.com'`).Scan(&accounts); err != nil || accounts != 1 {
		t.Fatalf("no duplicate account is created: %d %v", accounts, err)
	}
	if email, _, _ := bootstrapState(t, store); email != "" || isPlatformOwner(t, store, existing.ID) {
		t.Fatal("a refused bootstrap records and grants nothing")
	}

	// Resume: the account is disabled after the interrupted run.
	other := openTestStore(t)
	setBootstrapFailpoint(t, "after-account")
	if _, err := other.BootstrapLocalAdmin(ctx, bootstrapInput(t, other, "bob@example.com", "first password value")); !errors.Is(err, errBootstrapInterrupted) {
		t.Fatalf("interrupted run: %v", err)
	}
	bootstrapFailpoint = nil
	_, uid, _ := bootstrapState(t, other)
	if _, err := other.db.ExecContext(ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := other.BootstrapLocalAdmin(ctx, bootstrapInput(t, other, "bob@example.com", "first password value")); !errors.Is(err, ErrLocalAccountDisabled) {
		t.Fatalf("a target disabled before resume is refused: %v", err)
	}
	if _, _, state := bootstrapState(t, other); state != "pending" || isPlatformOwner(t, other, uid) {
		t.Fatalf("still pending, nothing granted: %q", state)
	}
}

// On resume the recorded address must still resolve to the recorded user,
// and the credential must still be the one bootstrap set.
func TestLocalBootstrapResumeRevalidatesTheTarget(t *testing.T) {
	ctx := context.Background()
	interrupted := func(t *testing.T) (*Store, int64) {
		t.Helper()
		store := openTestStore(t)
		setBootstrapFailpoint(t, "after-account")
		if _, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "first password value")); !errors.Is(err, errBootstrapInterrupted) {
			t.Fatalf("interrupted run: %v", err)
		}
		bootstrapFailpoint = nil
		_, uid, _ := bootstrapState(t, store)
		return store, uid
	}
	refused := func(t *testing.T, store *Store, uid int64) {
		t.Helper()
		if _, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "first password value")); !errors.Is(err, ErrBootstrapTargetChanged) {
			t.Fatalf("resume must be refused: %v", err)
		}
		if _, _, state := bootstrapState(t, store); state != "pending" {
			t.Fatalf("still pending: %q", state)
		}
		if isPlatformOwner(t, store, uid) || inviteApproved(t, store, "ann@example.com") {
			t.Fatal("a refused resume approves and grants nothing")
		}
	}

	t.Run("address moved to another account", func(t *testing.T) {
		store, uid := interrupted(t)
		if _, err := store.db.ExecContext(ctx, `UPDATE users SET email = 'ann.renamed@example.com' WHERE id = $1`, uid); err != nil {
			t.Fatal(err)
		}
		other, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-2", Email: "ann@example.com", EmailVerified: true})
		if err != nil {
			t.Fatal(err)
		}
		refused(t, store, uid)
		if isPlatformOwner(t, store, other.ID) {
			t.Fatal("the account now holding the address gets nothing")
		}
	})
	t.Run("address shared", func(t *testing.T) {
		store, uid := interrupted(t)
		if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-3", Email: "ann@example.com"}); err != nil {
			t.Fatal(err)
		}
		refused(t, store, uid)
	})
	t.Run("password replaced", func(t *testing.T) {
		store, uid := interrupted(t)
		h, _ := localpassword.Hash("operator replaced it")
		// set-password itself refuses this while bootstrap is pending
		// (TestLocalPasswordResetWaitsForPendingBootstrap); a replacement
		// made outside it is still caught by the fingerprint on resume.
		if _, err := store.db.ExecContext(ctx, `UPDATE local_credentials SET password_hash = $2 WHERE user_id = $1`, uid, h); err != nil {
			t.Fatal(err)
		}
		refused(t, store, uid)
	})
}

// Provisioning row-locks the account it selects: a concurrent rename of that
// account is waited for and re-checked, so the password never lands on an
// account that no longer carries the address.
func TestLocalPasswordProvisioningLocksTheSelectedAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")
	user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET email = 'ann.renamed@example.com' WHERE id = $1`, user.ID); err != nil {
		t.Fatal(err)
	}
	h2, _ := localpassword.Hash("second password value")
	done := make(chan error, 1)
	go func() {
		_, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the password write must wait for the in-flight rename: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("after the rename no account carries the address: %v", err)
	}
	var hash string
	if err := store.db.QueryRowContext(ctx, `SELECT password_hash FROM local_credentials WHERE user_id = $1`, user.ID).Scan(&hash); err != nil || hash != h1 {
		t.Fatalf("the renamed account's password is untouched: %v", err)
	}
}

// An expiring Owner assignment does not satisfy the explicit grant: it is
// made durable before success is reported.
func TestEnsurePlatformOwnerMakesAnExpiringOwnerDurable(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "own@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	ownerRole, _ := store.systemRoleID(ctx, "platform", "owner")
	principal := strconv.FormatInt(user.ID, 10)
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO rbac_assignments (public_id, principal_kind, principal_id, role_id, scope_kind, expires_at)
VALUES ('rba_test_expiring_owner', 'user', $1, $2, 'platform', now() + interval '1 day')`, principal, ownerRole); err != nil {
		t.Fatal(err)
	}
	if isPlatformOwner(t, store, user.ID) {
		t.Fatal("an expiring Owner is not durable")
	}
	if given, err := store.EnsurePlatformOwnerByUserID(ctx, user.ID); err != nil || !given {
		t.Fatalf("the expiring assignment is made durable: %v %v", given, err)
	}
	var expiring, total int
	if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FILTER (WHERE expires_at IS NOT NULL), count(*) FROM rbac_assignments
WHERE principal_kind = 'user' AND principal_id = $1 AND role_id = $2 AND scope_kind = 'platform'`, principal, ownerRole).Scan(&expiring, &total); err != nil || expiring != 0 || total != 1 {
		t.Fatalf("one durable Owner assignment: expiring=%d total=%d %v", expiring, total, err)
	}
}

// Once bootstrap has verified its target, no other account can acquire the
// address until bootstrap has completed: an insert of a second account with
// the same email waits on the users table lock, so the uniqueness bootstrap
// verified still holds when it approves, grants and records completion.
func TestLocalBootstrapBlocksANewMatchUntilComplete(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	type insertResult struct {
		stateAfter string
		err        error
	}
	inserted := make(chan insertResult, 1)
	bootstrapFailpoint = func(step string) error {
		if step != "after-verify" {
			return nil
		}
		go func() {
			_, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-late", Email: "ann@example.com", EmailVerified: true})
			_, _, state := bootstrapState(t, store)
			inserted <- insertResult{state, err}
		}()
		select {
		case r := <-inserted:
			return fmt.Errorf("a second account took the address during bootstrap: %+v", r)
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}
	t.Cleanup(func() { bootstrapFailpoint = nil })

	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value"))
	if err != nil || !res.Created {
		t.Fatalf("bootstrap with a verified unique match completes: %+v %v", res, err)
	}
	r := <-inserted
	if r.err != nil {
		t.Fatalf("the blocked insert proceeds afterwards: %v", r.err)
	}
	if r.stateAfter != "complete" {
		t.Fatalf("the insert committed only after completion: state seen %q", r.stateAfter)
	}
	if !isPlatformOwner(t, store, res.User.ID) {
		t.Fatal("the verified account is Owner")
	}
}

// The operator CLI's approval and grant run with the address bound to the
// selected account: a rename of that account, and any write that would give
// another account the address, wait until both writes have finished.
func TestWithLockedLocalAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	ann, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := store.WithLockedLocalAccount(ctx, "ann@example.com", ann.ID+1000, func(context.Context, *sql.Tx) error { return nil }); !errors.Is(err, ErrLocalAccountChanged) {
		t.Fatalf("an account the address does not resolve to is refused: %v", err)
	}

	renamed := make(chan error, 1)
	err = store.WithLockedLocalAccount(ctx, "ANN@example.com", ann.ID, func(context.Context, *sql.Tx) error {
		go func() {
			_, err := store.db.ExecContext(ctx, `UPDATE users SET email = 'ann.renamed@example.com' WHERE id = $1`, ann.ID)
			renamed <- err
		}()
		select {
		case err := <-renamed:
			return fmt.Errorf("the account was renamed while its grant ran: %w", err)
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	})
	if err != nil {
		t.Fatalf("the binding holds through fn: %v", err)
	}
	if err := <-renamed; err != nil {
		t.Fatalf("the rename proceeds afterwards: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email = 'ann@example.com' WHERE id = $1`, ann.ID); err != nil {
		t.Fatal(err)
	}

	// A competing writer that would give a second account the address (a new
	// account, or another account renamed to it) waits until BOTH real writes
	// (approval and the audited Owner grant, in the locking transaction) have
	// committed and the binding is released.
	bob, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-bob", Email: "bob@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	competing := make(chan error, 2)
	err = store.WithLockedLocalAccount(ctx, "ann@example.com", ann.ID, func(ctx context.Context, tx *sql.Tx) error {
		go func() {
			_, err := store.UpsertUser(context.Background(), identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-new", Email: "ann@example.com"})
			competing <- err
		}()
		go func() {
			_, err := store.db.ExecContext(context.Background(), `UPDATE users SET email = 'ann@example.com' WHERE id = $1`, bob.ID)
			competing <- err
		}()
		if _, err := store.EnsureApprovedInviteTx(ctx, tx, "inv_locked_test", "ann@example.com", 0); err != nil {
			return err
		}
		if _, err := store.EnsurePlatformOwnerTx(ctx, tx, ann.ID); err != nil {
			return err
		}
		select {
		case err := <-competing:
			return fmt.Errorf("a second account took the address during the writes: %w", err)
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	})
	if err != nil {
		t.Fatalf("approval and grant complete with the binding held: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := <-competing; err != nil {
			t.Fatalf("the competing writer proceeds afterwards: %v", err)
		}
	}
	if !isPlatformOwner(t, store, ann.ID) || !inviteApproved(t, store, "ann@example.com") || isPlatformOwner(t, store, bob.ID) {
		t.Fatal("the writes reached exactly the bound account")
	}
}

// While the password is being written, no other account can acquire the
// address: a new account with it and a rename of another account to it both
// wait until the credential transaction commits. Covers the update and the
// create path.
func TestLocalPasswordWriteFreezesAddressMembership(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h1, _ := localpassword.Hash("first password value")
	ann, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h1, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	bob, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-bob", Email: "bob@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { localPasswordWriteHook = nil })

	run := func(t *testing.T, email, subject string, renameID int64, in LocalPasswordInput) LocalPasswordOutcome {
		t.Helper()
		competing := make(chan error, 2)
		blocked := make(chan bool, 1)
		localPasswordWriteHook = func() {
			localPasswordWriteHook = nil
			go func() {
				_, err := store.UpsertUser(context.Background(), identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: subject, Email: email})
				competing <- err
			}()
			go func() {
				_, err := store.db.ExecContext(context.Background(), `UPDATE users SET email = $2 WHERE id = $1`, renameID, email)
				competing <- err
			}()
			select {
			case <-competing:
				blocked <- false
			case <-time.After(300 * time.Millisecond):
				blocked <- true
			}
		}
		_, outcome, err := store.SetLocalPassword(ctx, in)
		if err != nil {
			t.Fatalf("password write: %v", err)
		}
		if !<-blocked {
			t.Fatal("another account acquired the address before the password committed")
		}
		for i := 0; i < 2; i++ {
			if err := <-competing; err != nil {
				t.Fatalf("the competing writer proceeds after the commit: %v", err)
			}
		}
		return outcome
	}

	t.Run("update", func(t *testing.T) {
		h2, _ := localpassword.Hash("second password value")
		if outcome := run(t, "ann@example.com", "kc-new-1", bob.ID, LocalPasswordInput{Email: "ann@example.com", Hash: h2}); outcome != LocalPasswordUpdated {
			t.Fatalf("outcome %v", outcome)
		}
		var hash string
		if err := store.db.QueryRowContext(ctx, `SELECT password_hash FROM local_credentials WHERE user_id = $1`, ann.ID).Scan(&hash); err != nil || hash != h2 {
			t.Fatalf("the password reached the account selected before the competing writes: %v", err)
		}
		// The address is now shared (by accounts without a password, too):
		// it signs no one in.
		if _, found, err := store.LocalCredentialByEmail(ctx, "ann@example.com"); !errors.Is(err, ErrAmbiguousLocalEmail) || found {
			t.Fatalf("a shared address yields no credential: %v %v", found, err)
		}
	})
	t.Run("create", func(t *testing.T) {
		carl, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-carl", Email: "carl@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		h3, _ := localpassword.Hash("third password value")
		if outcome := run(t, "dora@example.com", "kc-new-2", carl.ID, LocalPasswordInput{Email: "dora@example.com", Hash: h3, CreateIfMissing: true}); outcome != LocalPasswordCreated {
			t.Fatalf("outcome %v", outcome)
		}
	})
}

// Credential lookup decides uniqueness across every live human with the
// address, not only those with a password: a passwordless duplicate makes
// the address ambiguous, so sign-in refuses it. Deleted and non-human rows do
// not count.
func TestLocalCredentialLookupCountsPasswordlessDuplicates(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	ann, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	if cred, found, err := store.LocalCredentialByEmail(ctx, "ann@example.com"); err != nil || !found || cred.UserID != ann.ID {
		t.Fatalf("unique address: %+v %v %v", cred, found, err)
	}
	bob, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-bob", Email: "ANN@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.LocalCredentialByEmail(ctx, "ann@example.com"); !errors.Is(err, ErrAmbiguousLocalEmail) || found {
		t.Fatalf("a passwordless duplicate makes the address ambiguous: %v %v", found, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET deleted_at = now() WHERE id = $1`, bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.LocalCredentialByEmail(ctx, "ann@example.com"); err != nil || !found {
		t.Fatalf("a deleted duplicate does not count: %v %v", found, err)
	}
	// One live human without a local password: not found, not an error.
	if _, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-carl", Email: "carl@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.LocalCredentialByEmail(ctx, "carl@example.com"); err != nil || found {
		t.Fatalf("an account without a local password: %v %v", found, err)
	}
}

// Bootstrap never adopts an external identity whose address is unverified:
// the refusal leaves its credential, verification state, invite and roles
// untouched and records nothing. A verified external account is adopted.
func TestLocalBootstrapRefusesAnUnverifiedExternalAccount(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ext, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "ann@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value"))
	if !errors.Is(err, ErrLocalAccountUnverified) || !strings.Contains(err.Error(), "different first-administrator address") {
		t.Fatalf("an unverified external identity is refused with guidance: %v", err)
	}
	var creds int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM local_credentials WHERE user_id = $1`, ext.ID).Scan(&creds); err != nil || creds != 0 {
		t.Fatalf("no credential is written: %d %v", creds, err)
	}
	if reread, _, _ := store.FindUserByID(ctx, ext.ID); reread.EmailVerified {
		t.Fatal("the address is not marked verified")
	}
	if isPlatformOwner(t, store, ext.ID) || inviteApproved(t, store, "ann@example.com") {
		t.Fatal("no approval and no Owner grant")
	}
	if email, _, _ := bootstrapState(t, store); email != "" {
		t.Fatal("no bootstrap record")
	}

	// Verified by its identity provider: the operator's stated target.
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email_verified = true WHERE id = $1`, ext.ID); err != nil {
		t.Fatal(err)
	}
	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value"))
	if err != nil || res.User.ID != ext.ID || !isPlatformOwner(t, store, ext.ID) {
		t.Fatalf("a verified external account is adopted: %+v %v", res, err)
	}
}

// No local-password path adopts an external identity whose address is
// unverified: set-password (plain, --create on the existing account,
// --if-missing) and the approval/grant step all refuse it and change nothing.
// A local account whose flag is somehow unset is still verified by the write.
func TestLocalPasswordRefusesUnverifiedExternalIdentities(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ext, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "bob@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := localpassword.Hash("a password value")
	for name, in := range map[string]LocalPasswordInput{
		"plain":      {Email: "bob@example.com", Hash: h},
		"create":     {Email: "bob@example.com", Hash: h, CreateIfMissing: true},
		"if-missing": {Email: "bob@example.com", Hash: h, OnlyIfMissing: true},
	} {
		if _, _, err := store.SetLocalPassword(ctx, in); !errors.Is(err, ErrLocalAccountUnverified) {
			t.Errorf("%s: an unverified external identity is refused: %v", name, err)
		}
	}
	var creds int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM local_credentials WHERE user_id = $1`, ext.ID).Scan(&creds); err != nil || creds != 0 {
		t.Fatalf("no credential is written: %d %v", creds, err)
	}
	if reread, _, _ := store.FindUserByID(ctx, ext.ID); reread.EmailVerified {
		t.Fatal("the address is not marked verified")
	}

	// The --if-missing fast path's approval/grant step, even for an account
	// that already holds a credential.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO local_credentials (user_id, password_hash) VALUES ($1, $2)`, ext.ID, h); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h, OnlyIfMissing: true}); !errors.Is(err, ErrLocalAccountUnverified) {
		t.Fatalf("if-missing with an existing credential is refused too: %v", err)
	}
	ran := false
	err = store.WithLockedLocalAccount(ctx, "bob@example.com", ext.ID, func(context.Context, *sql.Tx) error { ran = true; return nil })
	if !errors.Is(err, ErrLocalAccountUnverified) || ran {
		t.Fatalf("approval and grant are refused before they run: %v ran=%v", err, ran)
	}
	if isPlatformOwner(t, store, ext.ID) || inviteApproved(t, store, "bob@example.com") {
		t.Fatal("nothing approved or granted")
	}

	// A verified external identity is the operator's stated target.
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email_verified = true WHERE id = $1`, ext.ID); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h}); err != nil || outcome != LocalPasswordUpdated {
		t.Fatalf("a verified external identity is adopted: %v %v", outcome, err)
	}

	// A local account with an unset flag is verified by the operator's write.
	var localID int64
	if err := store.db.QueryRowContext(ctx, `
INSERT INTO users (auth_provider, issuer, subject, email, email_verified)
VALUES ('local', $1, 'local-unverified', 'carl@example.com', false) RETURNING id`, localpassword.Issuer).Scan(&localID); err != nil {
		t.Fatal(err)
	}
	if user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "carl@example.com", Hash: h}); err != nil || !user.EmailVerified {
		t.Fatalf("local account: %+v %v", user, err)
	}
	if reread, _, _ := store.FindUserByID(ctx, localID); !reread.EmailVerified {
		t.Fatal("the local account is stored verified, in the password's transaction")
	}
}

// A pending bootstrap whose adopted external account loses its verification
// before the retry stays pending: no approval and no Owner grant.
func TestLocalBootstrapResumeRefusesLostVerification(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	ext, err := store.UpsertUser(ctx, identity.ExternalIdentity{Provider: "keycloak", Issuer: "https://id.example.com/realms/x", Subject: "kc-1", Email: "ann@example.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	setBootstrapFailpoint(t, "after-account")
	if _, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value")); !errors.Is(err, errBootstrapInterrupted) {
		t.Fatalf("interrupted run: %v", err)
	}
	bootstrapFailpoint = nil
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email_verified = false WHERE id = $1`, ext.ID); err != nil {
		t.Fatal(err)
	}
	_, err = store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value"))
	if !errors.Is(err, ErrLocalAccountUnverified) || !strings.Contains(err.Error(), "--email ann@example.com") {
		t.Fatalf("resume refuses an account that lost its verification: %v", err)
	}
	if _, _, state := bootstrapState(t, store); state != "pending" {
		t.Fatalf("still pending: %q", state)
	}
	if isPlatformOwner(t, store, ext.ID) || inviteApproved(t, store, "ann@example.com") {
		t.Fatal("no approval and no Owner grant")
	}
	// Verified again: the same pending bootstrap completes.
	if _, err := store.db.ExecContext(ctx, `UPDATE users SET email_verified = true WHERE id = $1`, ext.ID); err != nil {
		t.Fatal(err)
	}
	if res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "ann@example.com", "bootstrap password value")); err != nil || !res.Resumed || !isPlatformOwner(t, store, ext.ID) {
		t.Fatalf("resume after re-verification: %+v %v", res, err)
	}
}

// While a bootstrap is pending, set-password will not replace the password
// it recorded (the resume would then be refused forever); the bootstrap
// resumes with no password at all, after which the reset works.
func TestLocalPasswordResetWaitsForPendingBootstrap(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	first := bootstrapInput(t, store, "ann@example.com", "bootstrap password value")
	setBootstrapFailpoint(t, "after-account")
	if _, err := store.BootstrapLocalAdmin(ctx, first); !errors.Is(err, errBootstrapInterrupted) {
		t.Fatalf("interrupted run: %v", err)
	}
	bootstrapFailpoint = nil

	h2, _ := localpassword.Hash("operator reset value")
	_, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2})
	if !errors.Is(err, ErrBootstrapPendingForAccount) || !strings.Contains(err.Error(), "bootstrap-admin --email ann@example.com") {
		t.Fatalf("a reset of the pending bootstrap's account is refused with guidance: %v", err)
	}
	cred, _, _ := store.LocalCredentialByEmail(ctx, "ann@example.com")
	if cred.Hash != first.Hash {
		t.Fatal("the recorded password is untouched")
	}
	// --if-missing writes nothing, so it is not in the way.
	if _, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2, OnlyIfMissing: true}); err != nil || outcome != LocalPasswordUnchanged {
		t.Fatalf("if-missing on the pending account: %v %v", outcome, err)
	}

	resume := bootstrapInput(t, store, "ann@example.com", "unused")
	resume.Hash = ""
	res, err := store.BootstrapLocalAdmin(ctx, resume)
	if err != nil || !res.Resumed {
		t.Fatalf("resume without a password: %+v %v", res, err)
	}
	if _, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h2}); err != nil || outcome != LocalPasswordUpdated {
		t.Fatalf("after completion the reset works: %v %v", outcome, err)
	}
}

// Without a pending record, bootstrap needs a password and writes nothing
// without one.
func TestLocalBootstrapWithoutPasswordNeedsAPendingRecord(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	in := bootstrapInput(t, store, "ann@example.com", "unused")
	in.Hash = ""
	if _, err := store.BootstrapLocalAdmin(ctx, in); !errors.Is(err, ErrBootstrapNeedsPassword) {
		t.Fatalf("no record and no password: %v", err)
	}
	var users int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil || users != 0 {
		t.Fatalf("nothing is created: %d %v", users, err)
	}
	if email, _, _ := bootstrapState(t, store); email != "" {
		t.Fatal("nothing is recorded")
	}
}

// A string that only starts with "$argon2id$" is never stored: set-password
// and a fresh bootstrap refuse it before any write.
func TestLocalPasswordRefusesMalformedHashes(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	good, _ := localpassword.Hash("a password value")
	for _, bad := range []string{"$argon2id$", "$argon2id$garbage", good + " ", strings.Replace(good, "v=19", "v=16", 1)} {
		if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: bad, CreateIfMissing: true}); !errors.Is(err, ErrInvalidCredential) || !errors.Is(err, localpassword.ErrMalformedHash) {
			t.Errorf("set-password %q: %v", bad, err)
		}
		in := bootstrapInput(t, store, "owner@example.com", "unused")
		in.Hash = bad
		if _, err := store.BootstrapLocalAdmin(ctx, in); !errors.Is(err, ErrInvalidCredential) || !errors.Is(err, localpassword.ErrMalformedHash) {
			t.Errorf("bootstrap %q: %v", bad, err)
		}
	}
	var users, creds int
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users), (SELECT count(*) FROM local_credentials)`).Scan(&users, &creds); err != nil || users != 0 || creds != 0 {
		t.Fatalf("nothing is written: users=%d creds=%d %v", users, creds, err)
	}
	if email, _, _ := bootstrapState(t, store); email != "" {
		t.Fatal("no bootstrap record")
	}
}

// The store applies sign-in's address rule itself: an address login would
// reject never receives a password or completes a bootstrap.
func TestLocalPasswordRefusesInvalidEmails(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	for _, bad := range []string{"not-an-email", "ann@localhost", "ann smith@example.com", "ann@exa\nmple.com", "Ann <ann@example.com>", "@example.com", strings.Repeat("a", 300) + "@example.com"} {
		if _, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: bad, Hash: h, CreateIfMissing: true}); !errors.Is(err, ErrInvalidCredential) || !errors.Is(err, passwordauth.ErrInvalidEmail) {
			t.Errorf("set-password %q: %v", bad, err)
		}
		in := bootstrapInput(t, store, bad, "unused")
		in.Hash = h
		if _, err := store.BootstrapLocalAdmin(ctx, in); !errors.Is(err, ErrInvalidCredential) || !errors.Is(err, passwordauth.ErrInvalidEmail) {
			t.Errorf("bootstrap %q: %v", bad, err)
		}
	}
	var users int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil || users != 0 {
		t.Fatalf("nothing is written: %d %v", users, err)
	}
	if email, _, _ := bootstrapState(t, store); email != "" {
		t.Fatal("no bootstrap record")
	}
	// Surrounding space and case are normalised, as sign-in does.
	if user, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "  Ann@Example.COM ", Hash: h, CreateIfMissing: true}); err != nil || user.Email != "ann@example.com" {
		t.Fatalf("normalised address: %+v %v", user, err)
	}
}

// rbacState reads what an audited assignment leaves behind: the version
// counter and the number of audit rows.
func rbacState(t *testing.T, store *Store) (version, audits int64) {
	t.Helper()
	if err := store.db.QueryRowContext(context.Background(), `
SELECT (SELECT schema_version FROM rbac_meta WHERE id = 1), (SELECT count(*) FROM rbac_audit_log)`).Scan(&version, &audits); err != nil {
		t.Fatal(err)
	}
	return version, audits
}

// The operator CLI's approval and Owner grant commit with the locking,
// verifying transaction or not at all: when that session is killed after
// both writes, neither the invite, nor the assignment, nor its audit row,
// nor the version bump survives.
func TestWithLockedLocalAccountLostSessionCommitsNothing(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	h, _ := localpassword.Hash("a password value")
	ann, _, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "ann@example.com", Hash: h, CreateIfMissing: true})
	if err != nil {
		t.Fatal(err)
	}
	version, audits := rbacState(t, store)
	err = store.WithLockedLocalAccount(ctx, "ann@example.com", ann.ID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := store.EnsureApprovedInviteTx(ctx, tx, "inv_lost_session", "ann@example.com", 0); err != nil {
			return err
		}
		if granted, err := store.EnsurePlatformOwnerTx(ctx, tx, ann.ID); err != nil || !granted {
			return fmt.Errorf("grant in tx: granted=%v: %w", granted, err)
		}
		var pid int
		if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			return err
		}
		_, err := store.db.ExecContext(ctx, `SELECT pg_terminate_backend($1)`, pid)
		return err
	})
	if err == nil {
		t.Fatal("a lost locking session must fail the command")
	}
	if inviteApproved(t, store, "ann@example.com") || isPlatformOwner(t, store, ann.ID) {
		t.Fatal("neither the approval nor the grant may survive the lost session")
	}
	if v, a := rbacState(t, store); v != version || a != audits {
		t.Fatalf("no version bump or audit row either: version %d->%d audits %d->%d", version, v, audits, a)
	}

	// And on success both commit, with the audit row and the version bump.
	if err := store.WithLockedLocalAccount(ctx, "ann@example.com", ann.ID, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := store.EnsureApprovedInviteTx(ctx, tx, "inv_ok", "ann@example.com", 0); err != nil {
			return err
		}
		_, err := store.EnsurePlatformOwnerTx(ctx, tx, ann.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !inviteApproved(t, store, "ann@example.com") || !isPlatformOwner(t, store, ann.ID) {
		t.Fatal("approval and grant commit together")
	}
	if v, a := rbacState(t, store); v <= version || a != audits+1 {
		t.Fatalf("the grant is audited and bumps the version: version %d->%d audits %d->%d", version, v, audits, a)
	}
}

// Bootstrap's approval, Owner grant and completion commit in one
// transaction: killing its session after the grant leaves the bootstrap
// pending with no approval and no Owner, and a retry completes it.
func TestLocalBootstrapLostSessionCommitsNothing(t *testing.T) {
	store := openTestStore(t)
	ctx := context.Background()
	version, audits := rbacState(t, store)
	killed := 0
	bootstrapTxFailpoint = func(step string, tx *sql.Tx) error {
		if step != "after-owner" {
			return nil
		}
		// Terminate exactly the verifying transaction's own backend, read
		// through that transaction; no other session is touched.
		var pid int
		if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			return err
		}
		var ok bool
		if err := store.db.QueryRowContext(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&ok); err != nil {
			return err
		}
		if ok {
			killed++
		}
		return nil
	}
	t.Cleanup(func() { bootstrapTxFailpoint = nil })
	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "bootstrap password value"))
	if err == nil {
		t.Fatalf("a lost session must fail the bootstrap: %+v", res)
	}
	if killed != 1 {
		t.Fatalf("exactly the bootstrap's own backend is terminated: %d", killed)
	}
	bootstrapTxFailpoint = nil
	_, uid, state := bootstrapState(t, store)
	if state != "pending" || uid == 0 {
		t.Fatalf("the provisioned account stays pending: %q %d", state, uid)
	}
	if inviteApproved(t, store, "owner@example.com") || isPlatformOwner(t, store, uid) {
		t.Fatal("neither the approval nor the grant may survive the lost session")
	}
	// The baseline Member grant for the new account is its own audited write
	// (committed with the account); the Owner grant left nothing behind.
	_, auditsAfter := rbacState(t, store)
	var ownerAudits int64
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM rbac_audit_log WHERE action = 'assignment.create' AND after->>'role_id' = (SELECT id::text FROM rbac_role_definitions WHERE scope_kind = 'platform' AND name = 'owner' AND organization_id IS NULL ORDER BY id LIMIT 1)`).Scan(&ownerAudits); err != nil || ownerAudits != 0 {
		t.Fatalf("no Owner audit row: %d %v (audits %d->%d, version %d)", ownerAudits, err, audits, auditsAfter, version)
	}

	resume := bootstrapInput(t, store, "owner@example.com", "unused")
	resume.Hash = ""
	if res, err := store.BootstrapLocalAdmin(ctx, resume); err != nil || !res.Resumed || !isPlatformOwner(t, store, uid) || !inviteApproved(t, store, "owner@example.com") {
		t.Fatalf("the retry completes: %+v %v", res, err)
	}
	if _, _, state := bootstrapState(t, store); state != "complete" {
		t.Fatalf("complete after retry: %q", state)
	}
}

// Bootstrap needs exactly one connection: with the store's pool limited to
// one, a fresh bootstrap (account, Member baseline, approval, Owner grant,
// completion) and a resumed one finish instead of waiting forever for a
// second connection while holding the first.
func TestLocalBootstrapRunsOnASingleConnectionPool(t *testing.T) {
	store := openTestStore(t)
	store.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := store.BootstrapLocalAdmin(ctx, bootstrapInput(t, store, "owner@example.com", "bootstrap password value"))
	if err != nil || !res.Created {
		t.Fatalf("fresh bootstrap on one connection: %+v %v", res, err)
	}
	if !isPlatformOwner(t, store, res.User.ID) || !inviteApproved(t, store, "owner@example.com") {
		t.Fatal("approved and Owner")
	}
	var members int
	if err := store.db.QueryRowContext(ctx, `
SELECT count(*) FROM rbac_assignments a JOIN rbac_role_definitions r ON r.id = a.role_id
WHERE a.principal_kind = 'user' AND a.principal_id = $1 AND a.scope_kind = 'platform' AND r.name = 'member'`,
		strconv.FormatInt(res.User.ID, 10)).Scan(&members); err != nil || members != 1 {
		t.Fatalf("the new account holds the Member baseline: %d %v", members, err)
	}

	// An ordinary account creation on the same one-connection pool too.
	h, _ := localpassword.Hash("a password value")
	if _, outcome, err := store.SetLocalPassword(ctx, LocalPasswordInput{Email: "bob@example.com", Hash: h, CreateIfMissing: true}); err != nil || outcome != LocalPasswordCreated {
		t.Fatalf("set-password on one connection: %v %v", outcome, err)
	}

	// A resume on one connection.
	other := openTestStore(t)
	other.db.SetMaxOpenConns(1)
	setBootstrapFailpoint(t, "after-account")
	if _, err := other.BootstrapLocalAdmin(ctx, bootstrapInput(t, other, "ann@example.com", "bootstrap password value")); !errors.Is(err, errBootstrapInterrupted) {
		t.Fatalf("interrupted: %v", err)
	}
	bootstrapFailpoint = nil
	resume := bootstrapInput(t, other, "ann@example.com", "unused")
	resume.Hash = ""
	if res, err := other.BootstrapLocalAdmin(ctx, resume); err != nil || !res.Resumed {
		t.Fatalf("resume on one connection: %+v %v", res, err)
	}
	if ctx.Err() != nil {
		t.Fatal("bootstrap must not wait for a second connection")
	}
}
