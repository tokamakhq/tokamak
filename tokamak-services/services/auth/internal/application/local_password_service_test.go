package application

import (
	"context"
	"errors"
	"testing"
	"time"

	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/localpassword"
	"tokamak/auth/internal/domain/passwordauth"
)

type memLocalCredentials struct {
	creds    map[string]*localpassword.Credential
	users    map[int64]identity.User
	failures int
	lookErr  error
}

func (m *memLocalCredentials) LocalCredentialByEmail(_ context.Context, email string) (localpassword.Credential, bool, error) {
	if m.lookErr != nil {
		return localpassword.Credential{}, false, m.lookErr
	}
	c, ok := m.creds[email]
	if !ok {
		return localpassword.Credential{}, false, nil
	}
	return *c, true, nil
}

func (m *memLocalCredentials) RecordLocalLoginFailure(_ context.Context, userID int64, maxAttempts int, lockFor time.Duration) error {
	m.failures++
	for _, c := range m.creds {
		if c.UserID != userID {
			continue
		}
		c.FailedAttempts++
		if c.FailedAttempts >= maxAttempts {
			until := time.Now().Add(lockFor)
			c.LockedUntil, c.FailedAttempts = &until, 0
		}
	}
	return nil
}

func (m *memLocalCredentials) RecordLocalLoginSuccess(_ context.Context, userID int64) error {
	for _, c := range m.creds {
		if c.UserID == userID {
			c.FailedAttempts, c.LockedUntil = 0, nil
		}
	}
	return nil
}

func (m *memLocalCredentials) FindUserByID(_ context.Context, id int64) (identity.User, bool, error) {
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
		users: map[int64]identity.User{7: {ID: 7, Email: "ann@example.com", Issuer: localpassword.Issuer, Subject: "s"}},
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
