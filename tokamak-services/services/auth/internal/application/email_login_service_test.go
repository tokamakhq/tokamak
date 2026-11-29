package application

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tokamak/auth/internal/domain/emaillogin"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/passwordauth"
)

// memChallenges mirrors the repository's redeem semantics in memory.
type memChallenges struct {
	rows map[string]*emaillogin.Challenge
}

func (m *memChallenges) CreateEmailLoginChallenge(_ context.Context, c emaillogin.Challenge) error {
	now := time.Now()
	for _, r := range m.rows {
		if strings.EqualFold(r.Email, c.Email) && r.ConsumedAt == nil {
			r.ConsumedAt = &now
		}
	}
	cc := c
	m.rows[c.ID] = &cc
	return nil
}

func (m *memChallenges) RedeemEmailLoginChallenge(_ context.Context, id string, usable, matches func(emaillogin.Challenge) bool) (emaillogin.Challenge, error) {
	r, ok := m.rows[id]
	if !ok || !usable(*r) {
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	if !matches(*r) {
		r.Attempts++
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	now := time.Now()
	r.ConsumedAt = &now
	return *r, nil
}

type codeMail struct{ to, code, id, secret string }

type memCodeMailer struct {
	sent []codeMail
	fail bool
}

func (m *memCodeMailer) SendLoginCode(_ context.Context, to, code, id, secret string) error {
	if m.fail {
		return errors.New("smtp down")
	}
	m.sent = append(m.sent, codeMail{to, code, id, secret})
	return nil
}

type memUsers struct{ got []identity.ExternalIdentity }

func (m *memUsers) UpsertUser(_ context.Context, in identity.ExternalIdentity) (identity.User, error) {
	m.got = append(m.got, in)
	return identity.User{ID: 42, Email: in.Email, Issuer: in.Issuer, Subject: in.Subject}, nil
}

type memSessions struct{ issued []int64 }

func (m *memSessions) IssueSession(_ context.Context, u identity.User) (*AccessTokenResponse, error) {
	m.issued = append(m.issued, u.ID)
	return &AccessTokenResponse{AccessToken: "tokamak-at", RefreshToken: "tokamak-rt", TokenType: "Bearer"}, nil
}

type emailCodeFixture struct {
	svc      *EmailLoginService
	dir      *fakeDirectory
	mailer   *memCodeMailer
	users    *memUsers
	sessions *memSessions
	repo     *memChallenges
}

func newEmailCodeFixture(t *testing.T, signup bool) emailCodeFixture {
	t.Helper()
	h, err := emaillogin.NewHasher("secret")
	if err != nil {
		t.Fatal(err)
	}
	f := emailCodeFixture{dir: newFakeDirectory(), mailer: &memCodeMailer{}, users: &memUsers{}, sessions: &memSessions{}, repo: &memChallenges{rows: map[string]*emaillogin.Challenge{}}}
	f.svc = NewEmailLoginService(f.repo, f.dir, f.mailer, f.users, f.sessions, h, EmailLoginConfig{
		Enabled: true, SignupEnabled: signup, Issuer: "https://id.example.com/realms/tokamak",
	})
	return f
}

func TestEmailCodeSignsInExistingAccount(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	acct := f.dir.add("ann@example.com", "", false)

	res, err := f.svc.Start(ctx, " Ann@Example.com ")
	if err != nil || len(f.mailer.sent) != 1 || res.ChallengeID != f.mailer.sent[0].id {
		t.Fatalf("start: %v %+v %+v", err, res, f.mailer.sent)
	}
	mail := f.mailer.sent[0]
	if mail.to != "ann@example.com" {
		t.Fatalf("mail to %q", mail.to)
	}
	session, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: mail.code[:3] + " " + mail.code[3:]})
	if err != nil || session.AccessToken != "tokamak-at" {
		t.Fatalf("verify: %v %+v", err, session)
	}
	up := f.users.got[0]
	if up.Issuer != "https://id.example.com/realms/tokamak" || up.Subject != acct.ID || !up.EmailVerified || up.Provider != "email_code" {
		t.Fatalf("the code must resolve to the account's Keycloak identity: %+v", up)
	}
	if !acct.EmailVerified {
		t.Fatal("a proven code verifies the address")
	}
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: mail.code}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("a code works once, got %v", err)
	}
}

func TestEmailCodeLinkSignsIn(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	f.dir.add("ann@example.com", "pw", true)
	res, _ := f.svc.Start(ctx, "ann@example.com")
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{LinkSecret: f.mailer.sent[0].secret}); err != nil {
		t.Fatalf("link: %v", err)
	}
}

func TestEmailCodeWrongGuessesSpendTheChallenge(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	f.dir.add("ann@example.com", "", true)
	res, _ := f.svc.Start(ctx, "ann@example.com")
	right := f.mailer.sent[0].code
	wrong := "000000"
	if right == wrong {
		wrong = "111111"
	}
	for i := 0; i < emaillogin.DefaultMaxAttempts; i++ {
		if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: wrong}); !errors.Is(err, emaillogin.ErrInvalidCode) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: right}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("after %d wrong guesses even the right code must fail, got %v", emaillogin.DefaultMaxAttempts, err)
	}
	if len(f.sessions.issued) != 0 {
		t.Fatal("no session may be issued")
	}
}

func TestEmailCodeNewRequestSupersedesOld(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	f.dir.add("ann@example.com", "", true)
	first, _ := f.svc.Start(ctx, "ann@example.com")
	firstCode := f.mailer.sent[0].code
	if _, err := f.svc.Start(ctx, "ann@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Verify(ctx, first.ChallengeID, emaillogin.Guess{Code: firstCode}); !errors.Is(err, emaillogin.ErrInvalidCode) {
		t.Fatalf("an older code must stop working, got %v", err)
	}
}

func TestEmailCodeDoesNotRevealAccounts(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	disabled := f.dir.add("gone@example.com", "", true)
	disabled.Enabled = false

	for _, email := range []string{"nobody@example.com", "gone@example.com"} {
		res, err := f.svc.Start(ctx, email)
		if err != nil || res.ChallengeID == "" || res.ExpiresIn != emaillogin.DefaultTTL {
			t.Fatalf("%s: answer must look like a real one: %v %+v", email, err, res)
		}
		if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: "123456"}); !errors.Is(err, emaillogin.ErrInvalidCode) {
			t.Fatalf("%s: decoy verify: %v", email, err)
		}
	}
	if len(f.mailer.sent) != 0 {
		t.Fatalf("no email for addresses that may not sign in: %+v", f.mailer.sent)
	}
}

func TestEmailCodeSignupCreatesVerifiedPasswordlessAccount(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, true)
	res, err := f.svc.Start(ctx, "new@example.com")
	if err != nil || len(f.mailer.sent) != 1 {
		t.Fatalf("start: %v", err)
	}
	if f.dir.byEmail("new@example.com") != nil {
		t.Fatal("no account may exist before the address is proven")
	}
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); err != nil {
		t.Fatalf("verify: %v", err)
	}
	created := f.dir.byEmail("new@example.com")
	if created == nil || created.password != "" || !created.EmailVerified {
		t.Fatalf("expected a verified account with no password: %+v", created)
	}
}

func TestEmailCodeFailuresAndGates(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	f.dir.add("ann@example.com", "", true)
	if _, err := f.svc.Start(ctx, "not-an-email"); !errors.Is(err, passwordauth.ErrInvalidEmail) {
		t.Fatalf("bad email: %v", err)
	}
	f.mailer.fail = true
	if _, err := f.svc.Start(ctx, "ann@example.com"); !errors.Is(err, passwordauth.ErrMailUnavailable) {
		t.Fatalf("mail outage must surface: %v", err)
	}
	f.dir.down = true
	if _, err := f.svc.Start(ctx, "ann@example.com"); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("directory outage: %v", err)
	}
	for _, g := range []emaillogin.Guess{{Code: "12"}, {Code: "abcdef"}, {}} {
		if _, err := f.svc.Verify(ctx, "id", g); !errors.Is(err, emaillogin.ErrInvalidCode) {
			t.Fatalf("malformed guess %+v: %v", g, err)
		}
	}
	var off *EmailLoginService
	if _, err := off.Start(ctx, "a@b.co"); !errors.Is(err, emaillogin.ErrDisabled) {
		t.Fatalf("nil service: %v", err)
	}
	noIssuer := NewEmailLoginService(f.repo, f.dir, f.mailer, f.users, f.sessions, f.svc.hasher, EmailLoginConfig{Enabled: true})
	if noIssuer.Enabled(ctx) {
		t.Fatal("without the IdP issuer the service must stay off")
	}
}

// An attacker registers the owner's address with a password of their own. The
// owner later signs in by code. The account must not come out verified AND
// still holding the attacker's password.
func TestCodeSignInDoesNotVerifyAnAccountHoldingAnAttackersPassword(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, true)

	// The attacker uses the real sign-up path against the victim's address.
	signer, _ := passwordauth.NewLinkSigner("test-secret")
	pw := NewPasswordAuthService(f.dir, &fakeMailer{}, signer, PasswordAuthConfig{LoginEnabled: true, SignupEnabled: true})
	if err := pw.Register(ctx, "victim@example.com", "attacker chosen pw", "Mallory"); err != nil {
		t.Fatal(err)
	}
	account := f.dir.byEmail("victim@example.com")
	if account.EmailVerified || account.password != "attacker chosen pw" {
		t.Fatalf("setup: expected an unverified account holding the attacker's password: %+v", account)
	}

	// The owner, who proves the inbox, signs in by code.
	res, err := f.svc.Start(ctx, "victim@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); err != nil {
		t.Fatalf("the owner is signed in: %v", err)
	}

	if !account.EmailVerified {
		t.Fatal("the proven address is verified")
	}
	if account.password != "" {
		t.Fatal("the attacker's password must be gone")
	}
	if _, err := pw.Login(ctx, "victim@example.com", "attacker chosen pw", ""); err == nil {
		t.Fatal("the attacker must not be able to sign in with the password they chose")
	}
	if got := f.dir.order; len(got) != 2 || got[0] != "clear" || got[1] != "verify" {
		t.Fatalf("the password is removed BEFORE the address is trusted: %v", got)
	}
}

func TestNothingIsVerifiedWhenThePasswordCannotBeRemoved(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	account := f.dir.add("victim@example.com", "attacker chosen pw", false)
	f.dir.clearFails = true

	res, _ := f.svc.Start(ctx, "victim@example.com")
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); !errors.Is(err, passwordauth.ErrProviderUnavailable) {
		t.Fatalf("want an outage, got %v", err)
	}
	if account.EmailVerified || len(f.sessions.issued) != 0 {
		t.Fatalf("no verification and no session when the password stays: verified=%v sessions=%v", account.EmailVerified, f.sessions.issued)
	}
}

// An already-verified account is not touched: its password is its owner's.
func TestAVerifiedAccountKeepsItsPassword(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	account := f.dir.add("ann@example.com", "owners own password", true)
	res, _ := f.svc.Start(ctx, "ann@example.com")
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); err != nil {
		t.Fatal(err)
	}
	if account.password != "owners own password" || len(f.dir.cleared) != 0 {
		t.Fatalf("a verified account's password must stay: %q cleared=%v", account.password, f.dir.cleared)
	}
}

// An emailed code is one factor: the inbox. An account that asks for more at
// its own sign-in must not be reachable around that.
func TestCodeSignInRefusesAccountsThatAskForMoreThanAnInbox(t *testing.T) {
	ctx := context.Background()
	cases := map[string]struct {
		setup func(u *fakeUser)
		want  error
	}{
		"an authenticator is enrolled": {func(u *fakeUser) { u.secondFactor = true }, passwordauth.ErrSecondFactorRequired},
		"a setup step is pending":      {func(u *fakeUser) { u.RequiredActions = []string{"CONFIGURE_TOTP"} }, passwordauth.ErrAccountSetupRequired},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newEmailCodeFixture(t, false)
			account := f.dir.add("admin@example.com", "pw long enough", false)
			tc.setup(account)
			res, _ := f.svc.Start(ctx, "admin@example.com")
			if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if len(f.sessions.issued) != 0 {
				t.Fatal("no session may be issued")
			}
			if account.EmailVerified || len(f.dir.order) != 0 {
				t.Fatalf("the refusal comes before anything is changed: verified=%v calls=%v", account.EmailVerified, f.dir.order)
			}
		})
	}
}

// Confirming the address is the one pending action a proven code satisfies.
func TestAPendingEmailConfirmationDoesNotBlockCodeSignIn(t *testing.T) {
	ctx := context.Background()
	f := newEmailCodeFixture(t, false)
	account := f.dir.add("new@example.com", "", false)
	account.RequiredActions = []string{"VERIFY_EMAIL"}
	res, _ := f.svc.Start(ctx, "new@example.com")
	if _, err := f.svc.Verify(ctx, res.ChallengeID, emaillogin.Guess{Code: f.mailer.sent[0].code}); err != nil {
		t.Fatalf("%v", err)
	}
}
