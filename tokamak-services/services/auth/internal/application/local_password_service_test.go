package application

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
	"tokamak/auth/internal/domain/token"
)

type memLocalCredentials struct {
	mu       sync.Mutex
	creds    map[string]*localpassword.Credential
	users    map[int64]identity.User
	failures int
	lookErr  error
	revoked  []string
	// failureHashes records the hash each failure was charged against.
	failureHashes []string
	recheckHangs  bool
	revokeCtxErr  error
	// Hooks that simulate a concurrent writer between the steps of a login.
	afterLookup    func()
	beforeFinalize func()
	beforeRecheck  func()
	// Context state seen by the accounting writes.
	failureCtxErr  error
	finalizeCtxErr error
	lookups        int
}

func (m *memLocalCredentials) LocalCredentialByEmail(ctx context.Context, email string) (localpassword.Credential, bool, error) {
	m.mu.Lock()
	m.lookups++
	hook := m.afterLookup
	m.mu.Unlock()
	if hook != nil {
		defer hook()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lookErr != nil {
		return localpassword.Credential{}, false, m.lookErr
	}
	c, ok := m.creds[email]
	if !ok {
		return localpassword.Credential{}, false, nil
	}
	return *c, true, nil
}

func (m *memLocalCredentials) RecordLocalLoginFailure(ctx context.Context, userID int64, checkedHash string, maxAttempts int, lockFor time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failureCtxErr = ctx.Err()
	m.failures++
	m.failureHashes = append(m.failureHashes, checkedHash)
	for _, c := range m.creds {
		if c.UserID != userID || c.Hash != checkedHash || c.Locked(time.Now()) {
			continue
		}
		c.FailedAttempts++
		if c.FailedAttempts >= maxAttempts {
			until := time.Now().Add(lockFor)
			c.LockedUntil, c.FailedAttempts = &until, 0
		}
		return true, nil
	}
	return false, nil
}

func (m *memLocalCredentials) FinalizeLocalLogin(ctx context.Context, userID int64, verifiedHash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finalizeCtxErr = ctx.Err()
	if m.beforeFinalize != nil {
		m.beforeFinalize()
	}
	for _, c := range m.creds {
		if c.UserID != userID {
			continue
		}
		if c.Hash != verifiedHash || c.Locked(time.Now()) || c.Disabled {
			return false, nil
		}
		c.FailedAttempts, c.LockedUntil = 0, nil
		return true, nil
	}
	return false, nil
}

func (m *memLocalCredentials) LocalCredentialStillCurrent(ctx context.Context, userID int64, verifiedHash string) (bool, error) {
	if m.recheckHangs {
		// A recheck stuck behind a lock until its own deadline passes.
		<-ctx.Done()
		return false, ctx.Err()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.beforeRecheck != nil {
		m.beforeRecheck()
	}
	for _, c := range m.creds {
		if c.UserID == userID {
			return c.Hash == verifiedHash, nil
		}
	}
	return false, nil
}

func (m *memLocalCredentials) RevokeRefreshToken(ctx context.Context, tokenHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		m.revokeCtxErr = err
		return err
	}
	m.revoked = append(m.revoked, tokenHash)
	return nil
}

func (m *memLocalCredentials) FindUserByID(_ context.Context, id int64) (identity.User, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[id]
	return u, ok, nil
}

type stubSessions struct{ issued []identity.User }

func (s *stubSessions) IssueSession(_ context.Context, u identity.User) (*AccessTokenResponse, error) {
	s.issued = append(s.issued, u)
	return &AccessTokenResponse{AccessToken: "access", RefreshToken: "refresh", ExpiresIn: 3600,
		RefreshExpiresAt: time.Now().Add(time.Hour)}, nil
}

func newLocalFixture(t *testing.T) (*PasswordAuthService, *memLocalCredentials, *stubSessions) {
	t.Helper()
	hash, err := localpassword.Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	store := &memLocalCredentials{
		creds: map[string]*localpassword.Credential{"ann@example.com": {UserID: 7, Hash: hash}},
		users: map[int64]identity.User{7: {ID: 7, Email: "ann@example.com", Issuer: localpassword.Issuer, Subject: "s", EmailVerified: true}},
	}
	sessions := &stubSessions{}
	svc := NewLocalPasswordAuthService(NewLocalPasswordVerifier(store, sessions), PasswordAuthConfig{LoginEnabled: true})
	return svc, store, sessions
}

func TestLocalPasswordSignsInWithATokamakSession(t *testing.T) {
	svc, _, sessions := newLocalFixture(t)
	tokens, err := svc.Login(context.Background(), " Ann@Example.com ", "correct horse battery", "203.0.113.1")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "access" || tokens.RefreshToken != "refresh" || tokens.TokenType != "Bearer" || tokens.RefreshExpiresIn <= 0 {
		t.Fatalf("unexpected token set: %+v", tokens)
	}
	if len(sessions.issued) != 1 || sessions.issued[0].ID != 7 {
		t.Fatalf("session must be issued for the account: %+v", sessions.issued)
	}
}

func TestLocalPasswordRefusalsAreIndistinguishable(t *testing.T) {
	svc, store, sessions := newLocalFixture(t)
	ctx := context.Background()
	for name, tc := range map[string]struct{ email, password string }{
		"unknown account": {"bob@example.com", "correct horse battery"},
		"wrong password":  {"ann@example.com", "incorrect horse battery"},
		"bad email":       {"not-an-email", "correct horse battery"},
		"empty password":  {"ann@example.com", ""},
	} {
		if _, err := svc.Login(ctx, tc.email, tc.password, ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
			t.Errorf("%s: got %v, want ErrInvalidCredentials", name, err)
		}
	}
	store.creds["ann@example.com"].Disabled = true
	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a disabled account must look like a wrong password: %v", err)
	}
	if len(sessions.issued) != 0 {
		t.Fatal("no refusal may issue a session")
	}
}

func TestLocalPasswordLocksAfterRepeatedFailures(t *testing.T) {
	svc, store, _ := newLocalFixture(t)
	ctx := context.Background()
	for i := 0; i < localpassword.MaxFailedAttempts; i++ {
		_, _ = svc.Login(ctx, "ann@example.com", "wrong password value", "")
	}
	if store.failures != localpassword.MaxFailedAttempts {
		t.Fatalf("every wrong password is counted: %d", store.failures)
	}
	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a locked account refuses even the right password: %v", err)
	}
	past := time.Now().Add(-time.Second)
	store.creds["ann@example.com"].LockedUntil = &past
	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); err != nil {
		t.Fatalf("the lock expires: %v", err)
	}
}

func TestLocalPasswordLookupOutageIsNotAWrongPassword(t *testing.T) {
	svc, store, _ := newLocalFixture(t)
	store.lookErr = errors.New("db down")
	if _, err := svc.Login(context.Background(), "ann@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("an outage is ours, not the caller's: %v", err)
	}
}

func TestLocalPasswordHasNoEmailFlows(t *testing.T) {
	svc, _, _ := newLocalFixture(t)
	ctx := context.Background()
	if caps := svc.Capabilities(ctx); !caps.Login || caps.Signup || caps.Email {
		t.Fatalf("local directory serves sign-in only: %+v", caps)
	}
	if err := svc.Register(ctx, "new@example.com", "a long enough password", "New"); !errors.Is(err, passwordauth.ErrSignupDisabled) {
		t.Fatalf("sign-up: %v", err)
	}
	if err := svc.ForgotPassword(ctx, "ann@example.com"); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("forgot: %v", err)
	}
	if err := svc.ResendVerification(ctx, "ann@example.com"); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("resend: %v", err)
	}
	if _, err := svc.ResetPassword(ctx, "token", "a long enough password", ""); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("reset: %v", err)
	}
	if _, err := svc.VerifyEmail(ctx, "token", "a long enough password", ""); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("verify: %v", err)
	}
}

func newLocalVerifier(t *testing.T) (*LocalPasswordVerifier, *memLocalCredentials, *stubSessions) {
	t.Helper()
	svc, store, sessions := newLocalFixture(t)
	return svc.local, store, sessions
}

// A wrong password from a concurrent request may lock the account after this
// request read it: finalization sees the live lock and refuses.
func TestLocalPasswordSuccessNeverOverridesALockInstalledMeanwhile(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	store.beforeFinalize = func() {
		until := time.Now().Add(localpassword.LockDuration)
		store.creds["ann@example.com"].LockedUntil = &until
	}
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a lock installed during verification must refuse the sign-in: %v", err)
	}
	if len(sessions.issued) != 0 {
		t.Fatal("no session may be issued under a live lock")
	}
	if store.creds["ann@example.com"].LockedUntil == nil {
		t.Fatal("success must never clear an active lock")
	}
}

// A password replaced before finalization makes the verified hash stale.
func TestLocalPasswordStaleHashIsRefusedAtFinalization(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	newHash, _ := localpassword.Hash("a brand new password")
	store.beforeFinalize = func() { store.creds["ann@example.com"].Hash = newHash }
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("the old password must not sign in after a reset: %v", err)
	}
	if len(sessions.issued) != 0 {
		t.Fatal("no session may be issued for a replaced password")
	}
}

// A password replaced after finalization but before the session is
// confirmed: the session just issued is revoked and the sign-in refused.
func TestLocalPasswordSessionIssuedAcrossAResetIsRevoked(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	newHash, _ := localpassword.Hash("a brand new password")
	store.beforeRecheck = func() { store.creds["ann@example.com"].Hash = newHash }
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a reset that raced the sign-in must refuse it: %v", err)
	}
	if len(sessions.issued) != 1 {
		t.Fatalf("the race is after issuance: %d", len(sessions.issued))
	}
	if len(store.revoked) != 1 || store.revoked[0] != token.Hash("refresh") {
		t.Fatalf("the session issued for the old password must be revoked: %v", store.revoked)
	}
}

// A recheck that exhausts its own deadline still gets the just-issued session
// revoked: the revocation runs on a fresh bounded context of its own.
func TestLocalPasswordRevocationSurvivesARecheckTimeout(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	v.accountingTimeout = 50 * time.Millisecond
	store.recheckHangs = true
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("a failed recheck refuses the sign-in as an outage: %v", err)
	}
	if len(sessions.issued) != 1 {
		t.Fatalf("the recheck failed after issuance: %d", len(sessions.issued))
	}
	if store.revokeCtxErr != nil || len(store.revoked) != 1 || store.revoked[0] != token.Hash("refresh") {
		t.Fatalf("the session must be revoked with a live context: ctxErr=%v revoked=%v", store.revokeCtxErr, store.revoked)
	}
}

// A client that disconnects once verification started still has its wrong
// password counted, and a right one still finalizes.
func TestLocalPasswordAccountingSurvivesCancellation(t *testing.T) {
	v, store, _ := newLocalVerifier(t)
	ctx, cancel := context.WithCancel(context.Background())
	store.afterLookup = cancel
	_, _ = v.Login(ctx, "ann@example.com", "wrong password value")
	if store.failures != 1 || store.failureCtxErr != nil {
		t.Fatalf("a canceled attempt must still be counted: failures=%d ctxErr=%v", store.failures, store.failureCtxErr)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	store.afterLookup = cancel2
	_, _ = v.Login(ctx2, "ann@example.com", "correct horse battery")
	if store.finalizeCtxErr != nil {
		t.Fatalf("finalization must not use the canceled request context: %v", store.finalizeCtxErr)
	}
}

// The sign-in response reports the account's own verification state, never
// a hard-coded true.
func TestLocalPasswordReportsTheAccountsEmailVerification(t *testing.T) {
	svc, store, _ := newLocalFixture(t)
	ctx := context.Background()
	tokens, err := svc.Login(ctx, "ann@example.com", "correct horse battery", "")
	if err != nil || !tokens.EmailVerified {
		t.Fatalf("a verified account: %+v %v", tokens, err)
	}
	u := store.users[7]
	u.EmailVerified = false
	store.users[7] = u
	tokens, err = svc.Login(ctx, "ann@example.com", "correct horse battery", "")
	if err != nil || tokens.EmailVerified {
		t.Fatalf("an unverified account is reported unverified: %+v %v", tokens, err)
	}
}

// An address several people share signs no one in: it is refused like a
// wrong password, never as an outage, and issues no session.
func TestLocalPasswordSharedAddressIsRefused(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	store.lookErr = localpassword.ErrAmbiguousEmail
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a shared address is refused as invalid credentials: %v", err)
	}
	if len(sessions.issued) != 0 || store.failures != 0 {
		t.Fatal("no session and no failure charged to anyone")
	}
}

// A wrong password checked against a hash that was replaced meanwhile is
// not charged to the new credential.
func TestLocalPasswordStaleFailureIsNotCharged(t *testing.T) {
	v, store, _ := newLocalVerifier(t)
	oldHash := store.creds["ann@example.com"].Hash
	newHash, _ := localpassword.Hash("a brand new password")
	store.afterLookup = func() {
		store.mu.Lock()
		store.creds["ann@example.com"].Hash = newHash
		store.mu.Unlock()
	}
	if _, err := v.Login(context.Background(), "ann@example.com", "wrong password value"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("a stale wrong password is still refused: %v", err)
	}
	if len(store.failureHashes) != 1 || store.failureHashes[0] != oldHash {
		t.Fatalf("the failure must name the hash it was checked against: %v", store.failureHashes)
	}
	if store.creds["ann@example.com"].FailedAttempts != 0 {
		t.Fatal("the replaced credential must not be charged")
	}
}

// Argon2 work is bounded process-wide: with every slot taken, a sign-in is
// refused as unavailable (503) without reading the store or hashing.
func TestLocalPasswordVerificationIsBoundedProcessWide(t *testing.T) {
	v, store, sessions := newLocalVerifier(t)
	if cap(v.slots) != localPasswordMaxConcurrent || v.slots == nil {
		t.Fatalf("the verifier must use the shared budget of %d", localPasswordMaxConcurrent)
	}
	v.slots = make(chan struct{}, 1)
	v.slotWait = 20 * time.Millisecond
	v.slots <- struct{}{} // another verification is in flight

	for name, email := range map[string]string{"known": "ann@example.com", "unknown": "nobody@example.com"} {
		start := time.Now()
		if _, err := v.Login(context.Background(), email, "correct horse battery"); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
			t.Fatalf("%s: an exhausted budget is an outage, not a wrong password: %v", name, err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("%s: the wait for a slot must be bounded", name)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v.slotWait = time.Minute
	if _, err := v.Login(ctx, "ann@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("a request gone while waiting gets no slot: %v", err)
	}
	if store.lookups != 0 || len(sessions.issued) != 0 {
		t.Fatalf("no work may happen without a slot: lookups=%d", store.lookups)
	}

	<-v.slots // the other verification finishes
	if _, err := v.Login(context.Background(), "ann@example.com", "correct horse battery"); err != nil {
		t.Fatalf("a free slot admits the sign-in: %v", err)
	}
	if _, err := v.Login(context.Background(), "nobody@example.com", "correct horse battery"); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("the slot is released after each attempt: %v", err)
	}
	if len(v.slots) != 0 {
		t.Fatalf("slots leaked: %d", len(v.slots))
	}
}

// Concurrent sign-ins never run more verifications than the budget allows.
func TestLocalPasswordConcurrencyNeverExceedsBudget(t *testing.T) {
	v, store, _ := newLocalVerifier(t)
	v.slots = make(chan struct{}, 2)
	v.slotWait = 30 * time.Second
	var mu sync.Mutex
	maxSeen := 0
	store.afterLookup = func() {
		mu.Lock()
		if n := len(v.slots); n > maxSeen {
			maxSeen = n
		}
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = v.Login(context.Background(), "nobody@example.com", "some password")
		}()
	}
	wg.Wait()
	if maxSeen == 0 || maxSeen > 2 {
		t.Fatalf("in-flight verifications must stay within the budget: %d", maxSeen)
	}
}
