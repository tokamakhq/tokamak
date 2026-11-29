package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/emaillogin"
	"tokamak/auth/internal/domain/identity"
	"tokamak/auth/internal/domain/passwordauth"
)

type codeRepo struct {
	rows map[string]*emaillogin.Challenge
}

func (r *codeRepo) CreateEmailLoginChallenge(_ context.Context, c emaillogin.Challenge) error {
	cc := c
	r.rows[c.ID] = &cc
	return nil
}

func (r *codeRepo) RedeemEmailLoginChallenge(_ context.Context, id string, usable, matches func(emaillogin.Challenge) bool) (emaillogin.Challenge, error) {
	c, ok := r.rows[id]
	if !ok || !usable(*c) || !matches(*c) {
		return emaillogin.Challenge{}, emaillogin.ErrInvalidCode
	}
	now := time.Now()
	c.ConsumedAt = &now
	return *c, nil
}

type codeMailer struct{ code string }

func (m *codeMailer) SendLoginCode(_ context.Context, _, code, _, _ string) error {
	m.code = code
	return nil
}

// knownDirectory has exactly one enabled, verified account.
type knownDirectory struct{ stubDirectory }

func (knownDirectory) FindUserByEmail(_ context.Context, email string) (passwordauth.DirectoryUser, bool, error) {
	if email == "ann@example.com" {
		return passwordauth.DirectoryUser{ID: "kc-1", Email: email, EmailVerified: true, Enabled: true}, true, nil
	}
	return passwordauth.DirectoryUser{}, false, nil
}

type stubUsers struct{}

func (stubUsers) UpsertUser(_ context.Context, in identity.ExternalIdentity) (identity.User, error) {
	return identity.User{ID: 7, Email: in.Email}, nil
}

type stubSessions struct{ fail bool }

func (s stubSessions) IssueSession(context.Context, identity.User) (*application.AccessTokenResponse, error) {
	if s.fail {
		return nil, errors.New("session persistence failed")
	}
	return &application.AccessTokenResponse{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", ExpiresIn: 3600, ExpiresAt: time.Now().Add(time.Hour), RefreshExpiresAt: time.Now().Add(336 * time.Hour).Truncate(time.Second)}, nil
}

func TestEmailCodeRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	emailCodeStartIPLimiter = newRateLimiter(10, 10*time.Minute)
	emailCodeStartEmailLimiter = newRateLimiter(5, 10*time.Minute)
	emailCodeVerifyIPLimiter = newRateLimiter(30, time.Minute)
	h, _ := emaillogin.NewHasher("secret")
	mailer := &codeMailer{}
	repo := &codeRepo{rows: map[string]*emaillogin.Challenge{}}
	svc := application.NewEmailLoginService(repo, knownDirectory{}, mailer,
		stubUsers{}, stubSessions{}, h, application.EmailLoginConfig{Enabled: true, Issuer: "https://id.example.com/realms/tokamak"})
	r := gin.New()
	policy := cookieTestPolicy(t, true)
	r.Any("/*path", func(c *gin.Context) {
		c.Set(refreshPolicyKey, policy)
		if !handleEmailCodeRoutes(c, svc) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not handled"})
		}
	})

	start := func(email string) (int, map[string]any) {
		w := postJSON(r, "/auth/email-code/start", `{"email":"`+email+`"}`)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	status, unknown := start("nobody@example.com")
	if status != http.StatusAccepted || unknown["challenge_id"] == "" || unknown["expires_in"] != float64(600) {
		t.Fatalf("unknown address must get the same answer: %d %v", status, unknown)
	}
	if mailer.code != "" {
		t.Fatal("no email for an unknown address")
	}
	status, known := start("ann@example.com")
	if status != http.StatusAccepted || mailer.code == "" {
		t.Fatalf("known address: %d %v", status, known)
	}

	w := postJSON(r, "/auth/email-code/verify", `{"challenge_id":"`+known["challenge_id"].(string)+`","code":"999999x"}`)
	if w.Code != http.StatusUnauthorized || codeOf(t, w) != "invalid_code" {
		t.Fatalf("malformed code: %d %s", w.Code, w.Body.String())
	}
	for _, origins := range [][]string{nil, {"null"}, {"https://evil.example.com"}, {"https://app.example.com", "https://app.example.com"}} {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/email-code/verify", strings.NewReader(`{"challenge_id":"`+known["challenge_id"].(string)+`","code":"`+mailer.code+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: refreshTokenCookieName, Value: "existing-session"})
		for _, origin := range origins {
			req.Header.Add("Origin", origin)
		}
		denied := httptest.NewRecorder()
		r.ServeHTTP(denied, req)
		if denied.Code != http.StatusForbidden || denied.Header().Get("Set-Cookie") != "" || repo.rows[known["challenge_id"].(string)].ConsumedAt != nil {
			t.Fatal("origin denial spent challenge or set session")
		}
		requireCredentialCache(t, denied)
	}
	requireCredentialCache(t, w)
	w = postJSON(r, "/api/auth/email-code/verify", `{"challenge_id":"`+known["challenge_id"].(string)+`","code":"`+mailer.code+`"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"access_token":"at"`) {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	requireCredentialCache(t, w)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || cookies[0].Expires.Before(time.Now().Add(335*time.Hour)) {
		t.Fatal("email session cookie used access expiry or lacked Secure")
	}
	if !strings.Contains(w.Header().Get("Set-Cookie"), "refresh_token=rt") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("session headers: %v", w.Header())
	}

	if w := postJSON(r, "/auth/email-code/start", `{"email":"bad"}`); w.Code != http.StatusBadRequest || codeOf(t, w) != "invalid_email" {
		t.Fatalf("bad email: %d %s", w.Code, w.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/auth/email-code/start", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET must not be handled: %d", rec.Code)
	}
}

func TestEmailCodeSessionFailureEmitsNoCookie(t *testing.T) {
	h, _ := emaillogin.NewHasher("secret")
	mailer := &codeMailer{}
	svc := application.NewEmailLoginService(&codeRepo{rows: map[string]*emaillogin.Challenge{}}, knownDirectory{}, mailer,
		stubUsers{}, stubSessions{fail: true}, h, application.EmailLoginConfig{Enabled: true, Issuer: "https://id.example.com/realms/tokamak"})
	challenge, err := svc.Start(context.Background(), "ann@example.com")
	if err != nil {
		t.Fatal(err)
	}
	w := tokenRequest(t, func(c *gin.Context) { handleEmailCodeRoutes(c, svc) }, http.MethodPost, "/auth/email-code/verify",
		`{"challenge_id":"`+challenge.ChallengeID+`","code":"`+mailer.code+`"}`, "", nil)
	if w.Code != http.StatusInternalServerError || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "access_token") {
		t.Fatal("failed email session emitted credentials")
	}
	requireCredentialCache(t, w)
}

func TestCodeSignInRefusalsForRicherAccountsHaveStableCodes(t *testing.T) {
	for err, want := range map[error][2]any{
		passwordauth.ErrSecondFactorRequired: {http.StatusForbidden, "second_factor_required"},
		passwordauth.ErrAccountSetupRequired: {http.StatusConflict, "account_setup_required"},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/auth/email-code/verify", nil)
		writeEmailCodeError(c, err)
		if w.Code != want[0] || codeOf(t, w) != want[1] {
			t.Errorf("%v: %d %s", err, w.Code, w.Body.String())
		}
	}
}
