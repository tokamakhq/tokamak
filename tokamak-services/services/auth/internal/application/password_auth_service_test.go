package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	"tokamak/auth/internal/domain/passwordauth"
)

// fakeDirectory is an in-memory CredentialDirectory. Its password grant
// mirrors Keycloak with the realm's verify-email requirement on: right
// credentials on an unverified account answer "account not fully set up".
type fakeDirectory struct {
	users          map[string]*fakeUser // by id
	nextID         int
	ended          []string
	loggedOut      []string
	down           bool
	requireProfile bool
	// clearFails makes ClearPassword fail, to prove nothing is verified when
	// the password cannot be removed.
	clearFails bool
	cleared    []string
	// order records the mutating calls, so tests can pin the sequence.
	order []string
}

type fakeUser struct {
	passwordauth.DirectoryUser
	password     string
	credVersion  int64
	secondFactor bool
}

func newFakeDirectory() *fakeDirectory { return &fakeDirectory{users: map[string]*fakeUser{}} }

func (d *fakeDirectory) add(email, password string, verified bool) *fakeUser {
	d.nextID++
	id := "kc-" + string(rune('a'+d.nextID))
	u := &fakeUser{DirectoryUser: passwordauth.DirectoryUser{ID: id, Email: email, EmailVerified: verified, Enabled: true, FirstName: "Ann"}, password: password, credVersion: 1}
	d.users[id] = u
	return u
}

func (d *fakeDirectory) byEmail(email string) *fakeUser {
	for _, u := range d.users {
		if strings.EqualFold(u.Email, email) {
			return u
		}
	}
	return nil
}

func (d *fakeDirectory) PasswordGrant(_ context.Context, email, password, _ string) (passwordauth.TokenSet, error) {
	if d.down {
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	u := d.byEmail(email)
	if u == nil || !u.Enabled || u.password == "" || u.password != password {
		return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
	}
	if !u.EmailVerified {
		return passwordauth.TokenSet{}, passwordauth.ErrAccountSetupRequired
	}
	if d.requireProfile && (u.FirstName == "" || u.LastName == "") {
		return passwordauth.TokenSet{}, passwordauth.ErrAccountSetupRequired
	}
	return passwordauth.TokenSet{AccessToken: "at-" + u.ID, RefreshToken: "rt-" + u.ID, TokenType: "Bearer", ExpiresIn: 300, EmailVerified: true}, nil
}

func (d *fakeDirectory) EndSession(_ context.Context, rt string) error {
	d.ended = append(d.ended, rt)
	return nil
}

func (d *fakeDirectory) FindUserByEmail(_ context.Context, email string) (passwordauth.DirectoryUser, bool, error) {
	if d.down {
		return passwordauth.DirectoryUser{}, false, errors.New("down")
	}
	if u := d.byEmail(email); u != nil {
		return u.DirectoryUser, true, nil
	}
	return passwordauth.DirectoryUser{}, false, nil
}

func (d *fakeDirectory) GetUser(_ context.Context, id string) (passwordauth.DirectoryUser, bool, error) {
	if u, ok := d.users[id]; ok {
		return u.DirectoryUser, true, nil
	}
	return passwordauth.DirectoryUser{}, false, nil
}

func (d *fakeDirectory) CreateUser(_ context.Context, in passwordauth.NewUser) (string, error) {
	if d.byEmail(in.Email) != nil {
		return "", passwordauth.ErrUserExists
	}
	u := d.add(in.Email, in.Password, in.EmailVerified)
	u.FirstName, u.LastName = in.FirstName, in.LastName
	return u.ID, nil
}

func (d *fakeDirectory) MarkEmailVerified(_ context.Context, id string) error {
	d.order = append(d.order, "verify")
	d.users[id].EmailVerified = true
	return nil
}

func (d *fakeDirectory) ClearPassword(_ context.Context, id string) error {
	if d.clearFails {
		return errors.New("keycloak refused")
	}
	d.order = append(d.order, "clear")
	d.cleared = append(d.cleared, id)
	d.users[id].password = ""
	d.users[id].credVersion++
	return nil
}

func (d *fakeDirectory) HasSecondFactor(_ context.Context, id string) (bool, error) {
	if d.down {
		return false, errors.New("down")
	}
	return d.users[id].secondFactor, nil
}

func (d *fakeDirectory) SetPassword(_ context.Context, id, password string) error {
	d.users[id].password = password
	d.users[id].credVersion++
	return nil
}

func (d *fakeDirectory) PasswordFingerprint(_ context.Context, id string) (string, error) {
	u := d.users[id]
	if u.password == "" {
		return passwordauth.CredentialFingerprint("", 0), nil
	}
	return passwordauth.CredentialFingerprint("cred-"+id, u.credVersion), nil
}

func (d *fakeDirectory) LogoutAllSessions(_ context.Context, id string) error {
	d.loggedOut = append(d.loggedOut, id)
	return nil
}

type sentMail struct{ kind, to, token string }

type fakeMailer struct{ sent []sentMail }

func (m *fakeMailer) SendEmailVerification(_ context.Context, to, _, token string) error {
	m.sent = append(m.sent, sentMail{"verify", to, token})
	return nil
}

func (m *fakeMailer) SendPasswordReset(_ context.Context, to, _, token string) error {
	m.sent = append(m.sent, sentMail{"reset", to, token})
	return nil
}

func (m *fakeMailer) SendAccountExists(_ context.Context, to, _ string) error {
	m.sent = append(m.sent, sentMail{"exists", to, ""})
	return nil
}

func (m *fakeMailer) last(t *testing.T, kind string) sentMail {
	t.Helper()
	for i := len(m.sent) - 1; i >= 0; i-- {
		if m.sent[i].kind == kind {
			return m.sent[i]
		}
	}
	t.Fatalf("no %s email sent; sent=%+v", kind, m.sent)
	return sentMail{}
}

func newPasswordTestService(t *testing.T, signup bool) (*PasswordAuthService, *fakeDirectory, *fakeMailer) {
	t.Helper()
	dir := newFakeDirectory()
	mailer := &fakeMailer{}
	signer, err := passwordauth.NewLinkSigner("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewPasswordAuthService(dir, mailer, signer, PasswordAuthConfig{LoginEnabled: true, SignupEnabled: signup})
	return svc, dir, mailer
}

func TestPasswordLogin(t *testing.T) {
	ctx := context.Background()
	svc, dir, _ := newPasswordTestService(t, false)
	dir.add("ann@example.com", "correct horse battery", true)

	tokens, err := svc.Login(ctx, " Ann@Example.com ", "correct horse battery", "203.0.113.9")
	if err != nil || tokens.AccessToken == "" {
		t.Fatalf("login: %v %+v", err, tokens)
	}
	if _, err := svc.Login(ctx, "ann@example.com", "wrong password!!", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("wrong password: %v", err)
	}
	if _, err := svc.Login(ctx, "nobody@example.com", "whatever12345", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("unknown account must look like a wrong password: %v", err)
	}
	if _, err := svc.Login(ctx, "not-an-email", "whatever12345", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("malformed email: %v", err)
	}
	dir.down = true
	if _, err := svc.Login(ctx, "ann@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("an outage must not read as bad credentials: %v", err)
	}
}

func TestPasswordLoginRefusesUnverifiedEmail(t *testing.T) {
	ctx := context.Background()
	svc, dir, _ := newPasswordTestService(t, false)
	dir.add("new@example.com", "correct horse battery", false)
	if _, err := svc.Login(ctx, "new@example.com", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrEmailNotVerified) {
		t.Fatalf("want ErrEmailNotVerified, got %v", err)
	}
}

// unverifiedTokenDirectory issues a session even though the address is not
// verified, as Keycloak would with the realm's verify-email switch off.
type unverifiedTokenDirectory struct{ *fakeDirectory }

func (d unverifiedTokenDirectory) PasswordGrant(context.Context, string, string, string) (passwordauth.TokenSet, error) {
	return passwordauth.TokenSet{AccessToken: "at", RefreshToken: "rt-unverified", EmailVerified: false}, nil
}

func TestPasswordLoginEndsSessionIssuedForUnverifiedEmail(t *testing.T) {
	dir := unverifiedTokenDirectory{newFakeDirectory()}
	signer, _ := passwordauth.NewLinkSigner("s")
	svc := NewPasswordAuthService(dir, &fakeMailer{}, signer, PasswordAuthConfig{LoginEnabled: true})
	if _, err := svc.Login(context.Background(), "x@example.com", "whatever12345", ""); !errors.Is(err, passwordauth.ErrEmailNotVerified) {
		t.Fatalf("want ErrEmailNotVerified, got %v", err)
	}
	if len(dir.ended) != 1 || dir.ended[0] != "rt-unverified" {
		t.Fatalf("the refused session must be ended, ended=%v", dir.ended)
	}
}

func TestPasswordDisabledAndSignupGate(t *testing.T) {
	ctx := context.Background()
	var nilSvc *PasswordAuthService
	if _, err := nilSvc.Login(ctx, "a@b.co", "x", ""); !errors.Is(err, passwordauth.ErrDisabled) {
		t.Fatalf("nil service: %v", err)
	}
	svc, _, _ := newPasswordTestService(t, false)
	if err := svc.Register(ctx, "a@example.com", "long enough pw", "A"); !errors.Is(err, passwordauth.ErrSignupDisabled) {
		t.Fatalf("signup off: %v", err)
	}
	noMail := NewPasswordAuthService(newFakeDirectory(), nil, nil, PasswordAuthConfig{LoginEnabled: true, SignupEnabled: true})
	if err := noMail.Register(ctx, "a@example.com", "long enough pw", "A"); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("signup without SMTP: %v", err)
	}
	if caps := noMail.Capabilities(ctx); !caps.Login || caps.Signup || caps.Email {
		t.Fatalf("capabilities without SMTP: %+v", caps)
	}
}

func TestRegisterThenVerifyRequiresPassword(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)

	if err := svc.Register(ctx, "Ann@Example.com", "correct horse battery", "Ann Lee"); err != nil {
		t.Fatalf("register: %v", err)
	}
	u := dir.byEmail("ann@example.com")
	if u == nil || u.EmailVerified || u.LastName != "Lee" {
		t.Fatalf("expected an unverified account, got %+v", u)
	}
	link := mailer.last(t, "verify")

	// Someone holding only the link (the inbox owner, when a stranger
	// registered their address) cannot verify the stranger's account.
	if _, err := svc.VerifyEmail(ctx, link.token, "not the password", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
		t.Fatalf("verify without the password: %v", err)
	}
	if dir.byEmail("ann@example.com").EmailVerified {
		t.Fatal("the account must stay unverified when the password is wrong")
	}

	tokens, err := svc.VerifyEmail(ctx, link.token, "correct horse battery", "")
	if err != nil || tokens.AccessToken == "" {
		t.Fatalf("verify: %v %+v", err, tokens)
	}
	if !dir.byEmail("ann@example.com").EmailVerified {
		t.Fatal("account should be verified")
	}
	// Idempotent: a second click signs in again.
	if _, err := svc.VerifyEmail(ctx, link.token, "correct horse battery", ""); err != nil {
		t.Fatalf("second verify: %v", err)
	}
}

func TestRegisterProvidesRequiredProfileNames(t *testing.T) {
	for _, testCase := range []struct {
		label string
		name  string
		first string
		last  string
	}{
		{label: "single name", name: " Casey ", first: "Casey", last: "signup.qa+trial"},
		{label: "supplied surname", name: "Ann Lee", first: "Ann", last: "Lee"},
		{label: "multiple surname words", name: "Ann van Lee", first: "Ann", last: "van Lee"},
		{label: "unicode name", name: "明", first: "明", last: "signup.qa+trial"},
		{label: "empty optional name", name: " ", first: "signup.qa+trial", last: "signup.qa+trial"},
	} {
		t.Run(testCase.label, func(t *testing.T) {
			ctx := context.Background()
			service, directory, mailer := newPasswordTestService(t, true)
			directory.requireProfile = true
			if err := service.Register(ctx, " Signup.QA+Trial@Example.invalid ", "correct horse battery", testCase.name); err != nil {
				t.Fatalf("register: %v", err)
			}
			user := directory.byEmail("signup.qa+trial@example.invalid")
			if user == nil || user.FirstName != testCase.first || user.LastName != testCase.last || user.EmailVerified {
				t.Fatalf("unexpected signup profile: %+v", user)
			}
			link := mailer.last(t, "verify")
			if _, err := service.VerifyEmail(ctx, link.token, "not the password", ""); !errors.Is(err, passwordauth.ErrInvalidCredentials) {
				t.Fatalf("wrong password: %v", err)
			}
			if user.EmailVerified {
				t.Fatal("wrong password must not verify the account")
			}
			tokens, err := service.VerifyEmail(ctx, link.token, "correct horse battery", "")
			if err != nil || tokens.AccessToken == "" || !user.EmailVerified {
				t.Fatalf("verification must sign in with the required profile: %v", err)
			}
		})
	}
}

func TestRegisterExistingAddressDoesNotTouchItsPassword(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)
	owner := dir.add("ann@example.com", "owner's password", true)

	if err := svc.Register(ctx, "ann@example.com", "attacker password", "Mallory"); err != nil {
		t.Fatalf("register must answer the same for an existing address, got %v", err)
	}
	if owner.password != "owner's password" {
		t.Fatal("sign-up must never change an existing account's password")
	}
	if owner.FirstName != "Ann" || owner.LastName != "" {
		t.Fatal("sign-up must never change an existing account's profile")
	}
	if got := mailer.last(t, "exists"); got.to != "ann@example.com" {
		t.Fatalf("the owner should be told, got %+v", got)
	}
}

func TestRegisterValidatesInput(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newPasswordTestService(t, true)
	if err := svc.Register(ctx, "bad", "correct horse battery", ""); !errors.Is(err, passwordauth.ErrInvalidEmail) {
		t.Fatalf("bad email: %v", err)
	}
	if _, weak := passwordauth.IsWeakPassword(svc.Register(ctx, "a@example.com", "short", "")); !weak {
		t.Fatal("short password should be refused")
	}
	if err := svc.Register(ctx, "a@example.com", "correct horse battery", "A\r\nB"); !errors.Is(err, passwordauth.ErrInvalidName) {
		t.Fatalf("bad name: %v", err)
	}
}

func TestResendVerificationIsQuietForUnknownAndVerified(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)
	dir.add("done@example.com", "correct horse battery", true)
	dir.add("pending@example.com", "correct horse battery", false)

	for _, email := range []string{"nobody@example.com", "done@example.com"} {
		if err := svc.ResendVerification(ctx, email); err != nil {
			t.Fatalf("%s: %v", email, err)
		}
	}
	if len(mailer.sent) != 0 {
		t.Fatalf("no email expected, got %+v", mailer.sent)
	}
	if err := svc.ResendVerification(ctx, "pending@example.com"); err != nil {
		t.Fatal(err)
	}
	mailer.last(t, "verify")
}

func TestForgotAndResetPassword(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)
	u := dir.add("ann@example.com", "old password!!", false)

	if err := svc.ForgotPassword(ctx, "nobody@example.com"); err != nil || len(mailer.sent) != 0 {
		t.Fatalf("unknown address: err=%v sent=%+v", err, mailer.sent)
	}
	if err := svc.ForgotPassword(ctx, "ANN@example.com"); err != nil {
		t.Fatal(err)
	}
	link := mailer.last(t, "reset")

	if _, weak := passwordauth.IsWeakPassword(func() error { _, err := svc.ResetPassword(ctx, link.token, "short", ""); return err }()); !weak {
		t.Fatal("reset must apply the password floor")
	}
	result, err := svc.ResetPassword(ctx, link.token, "brand new password", "")
	if err != nil || result.Tokens == nil || result.Tokens.AccessToken == "" || !result.SessionsEnded {
		t.Fatalf("reset: %v %+v", err, result)
	}
	if u.password != "brand new password" || !u.EmailVerified {
		t.Fatalf("reset should set the password and verify the address: %+v", u)
	}
	if len(dir.loggedOut) != 1 || dir.loggedOut[0] != u.ID {
		t.Fatalf("reset must end other sessions, loggedOut=%v", dir.loggedOut)
	}
	if _, err := svc.ResetPassword(ctx, link.token, "another new password", ""); !errors.Is(err, passwordauth.ErrInvalidLink) {
		t.Fatalf("a reset link must be single-use, got %v", err)
	}
	if _, err := svc.VerifyEmail(ctx, link.token, "brand new password", ""); !errors.Is(err, passwordauth.ErrInvalidLink) {
		t.Fatalf("a reset link must not verify an email, got %v", err)
	}
}

func TestLinkStopsWorkingWhenEmailChangesOrAccountDisabled(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)
	u := dir.add("ann@example.com", "old password!!", true)
	_ = svc.ForgotPassword(ctx, "ann@example.com")
	link := mailer.last(t, "reset")

	u.Email = "changed@example.com"
	if _, err := svc.ResetPassword(ctx, link.token, "brand new password", ""); !errors.Is(err, passwordauth.ErrInvalidLink) {
		t.Fatalf("changed email: %v", err)
	}
	u.Email = "ann@example.com"
	u.Enabled = false
	if _, err := svc.ResetPassword(ctx, link.token, "brand new password", ""); !errors.Is(err, passwordauth.ErrInvalidLink) {
		t.Fatalf("disabled account: %v", err)
	}
	if err := svc.ForgotPassword(ctx, "ann@example.com"); err != nil {
		t.Fatal(err)
	}
	if n := len(mailer.sent); n != 1 {
		t.Fatalf("a disabled account must not get a reset email, sent=%d", n)
	}
}

type fakeRevoker struct {
	calls []string
	err   error
}

func (r *fakeRevoker) RevokeUserSessions(_ context.Context, issuer, subject string) error {
	r.calls = append(r.calls, issuer+"|"+subject)
	return r.err
}

// A reset ends the Tokamak-issued sessions as well as the provider's, and
// reports truthfully when it could not.
func TestResetPasswordEndsTokamakSessionsAndSaysWhenItCannot(t *testing.T) {
	ctx := context.Background()
	svc, dir, mailer := newPasswordTestService(t, true)
	revoker := &fakeRevoker{}
	svc.SetSessionRevoker(revoker)
	svc.cfg.Issuer = "https://id.example.com/realms/tokamak"
	u := dir.add("ann@example.com", "old password!!", true)

	_ = svc.ForgotPassword(ctx, "ann@example.com")
	result, err := svc.ResetPassword(ctx, mailer.last(t, "reset").token, "brand new password", "")
	if err != nil || !result.SessionsEnded {
		t.Fatalf("reset: %v %+v", err, result)
	}
	if len(revoker.calls) != 1 || revoker.calls[0] != "https://id.example.com/realms/tokamak|"+u.ID {
		t.Fatalf("the Tokamak user is found by issuer and provider id: %v", revoker.calls)
	}

	// The password still changes when the revocation fails, but the answer
	// must not claim every session was ended.
	revoker.err = errors.New("db down")
	_ = svc.ForgotPassword(ctx, "ann@example.com")
	result, err = svc.ResetPassword(ctx, mailer.last(t, "reset").token, "another new password", "")
	if err != nil || result.Tokens == nil {
		t.Fatalf("a failed revocation does not undo the reset: %v %+v", err, result)
	}
	if result.SessionsEnded {
		t.Fatal("SessionsEnded must be false when the Tokamak sessions could not be ended")
	}
}
