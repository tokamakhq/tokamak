package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/passwordauth"
)

// stubDirectory answers the password grant by password value and treats
// every account lookup as "not found", which is all the handler mapping
// needs.
type stubDirectory struct{}

func (stubDirectory) PasswordGrant(_ context.Context, _, password, _ string) (passwordauth.TokenSet, error) {
	switch password {
	case "right password":
		return passwordauth.TokenSet{AccessToken: "at", RefreshToken: "rt", TokenType: "Bearer", ExpiresIn: 300, EmailVerified: true}, nil
	case "pending password":
		return passwordauth.TokenSet{}, passwordauth.ErrAccountSetupRequired
	case "outage password":
		return passwordauth.TokenSet{}, passwordauth.ErrProviderUnavailable
	}
	return passwordauth.TokenSet{}, passwordauth.ErrInvalidCredentials
}
func (stubDirectory) EndSession(context.Context, string) error { return nil }
func (stubDirectory) FindUserByEmail(context.Context, string) (passwordauth.DirectoryUser, bool, error) {
	return passwordauth.DirectoryUser{}, false, nil
}
func (stubDirectory) GetUser(context.Context, string) (passwordauth.DirectoryUser, bool, error) {
	return passwordauth.DirectoryUser{}, false, nil
}
func (stubDirectory) CreateUser(context.Context, passwordauth.NewUser) (string, error) {
	return "id", nil
}
func (stubDirectory) MarkEmailVerified(context.Context, string) error             { return nil }
func (stubDirectory) SetPassword(context.Context, string, string) error           { return nil }
func (stubDirectory) PasswordFingerprint(context.Context, string) (string, error) { return "none", nil }
func (stubDirectory) LogoutAllSessions(context.Context, string) error             { return nil }
func (stubDirectory) ClearPassword(context.Context, string) error                 { return nil }
func (stubDirectory) HasSecondFactor(context.Context, string) (bool, error)       { return false, nil }

type stubMailer struct{}

func (stubMailer) SendEmailVerification(context.Context, string, string, string) error { return nil }
func (stubMailer) SendPasswordReset(context.Context, string, string, string) error     { return nil }
func (stubMailer) SendAccountExists(context.Context, string, string) error             { return nil }

func resetPasswordLimiters() {
	passwordLoginIPLimiter = newRateLimiter(30, time.Minute)
	passwordLoginEmailLimiter = newRateLimiter(10, time.Minute)
	passwordSignupIPLimiter = newRateLimiter(10, time.Hour)
	passwordMailIPLimiter = newRateLimiter(10, 10*time.Minute)
	passwordMailEmailLimiter = newRateLimiter(3, 10*time.Minute)
	passwordLinkIPLimiter = newRateLimiter(30, time.Minute)
}

func passwordRouter(t *testing.T, signup bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	resetPasswordLimiters()
	signer, _ := passwordauth.NewLinkSigner("secret")
	svc := application.NewPasswordAuthService(stubDirectory{}, stubMailer{}, signer, application.PasswordAuthConfig{LoginEnabled: true, SignupEnabled: signup})
	r := gin.New()
	r.Any("/*path", func(c *gin.Context) {
		if !handlePasswordRoutes(c, svc) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not handled"})
		}
	})
	return r
}

func postJSON(r http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", w.Body.String())
	}
	code, _ := body["code"].(string)
	return code
}

func TestPasswordCredentialFailuresAlwaysDisableCaching(t *testing.T) {
	r := passwordRouter(t, true)
	for _, path := range []string{"login", "register", "verify-email", "verify-email/resend", "forgot", "reset"} {
		w := postJSON(r, "/auth/password/"+path, "not-json")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", path, w.Code)
		}
		requireCredentialCache(t, w)
	}
	for i := 0; i < 11; i++ {
		w := postJSON(r, "/auth/password/login", `{"email":"ann@example.com","password":"wrong password"}`)
		requireCredentialCache(t, w)
		if i == 10 && w.Code != http.StatusTooManyRequests {
			t.Fatal("rate-limit fixture did not reach refusal")
		}
	}
}

func TestPasswordLoginResponses(t *testing.T) {
	r := passwordRouter(t, false)
	cases := []struct {
		password string
		status   int
		code     string
	}{
		{"wrong password", http.StatusUnauthorized, "invalid_credentials"},
		{"pending password", http.StatusConflict, "account_setup_required"},
		{"outage password", http.StatusServiceUnavailable, "identity_provider_unavailable"},
	}
	for _, tc := range cases {
		w := postJSON(r, "/auth/password/login", `{"email":"ann@example.com","password":"`+tc.password+`"}`)
		if w.Code != tc.status || codeOf(t, w) != tc.code {
			t.Errorf("%s: got %d %s", tc.password, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), tc.password) {
			t.Errorf("%s: a password must never be echoed", tc.password)
		}
	}

	w := postJSON(r, "/api/auth/password/login", `{"email":"ann@example.com","password":"right password"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("login via /api alias: %d %s", w.Code, w.Body.String())
	}
	var tokens map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &tokens)
	if tokens["access_token"] != "at" || tokens["refresh_token"] != "rt" || tokens["token_type"] != "Bearer" {
		t.Fatalf("token response shape: %v", tokens)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("token responses must not be cached")
	}

	if w := postJSON(r, "/auth/password/login", `not json`); w.Code != http.StatusBadRequest || codeOf(t, w) != "invalid_request" {
		t.Fatalf("malformed body: %d %s", w.Code, w.Body.String())
	}
	big := `{"email":"a@b.co","password":"` + strings.Repeat("x", passwordRequestMaxBytes) + `"}`
	if w := postJSON(r, "/auth/password/login", big); w.Code != http.StatusBadRequest {
		t.Fatalf("oversized body: %d", w.Code)
	}
}

func TestPasswordLoginPerAccountLimit(t *testing.T) {
	r := passwordRouter(t, false)
	var last *httptest.ResponseRecorder
	for i := 0; i < 11; i++ {
		last = postJSON(r, "/auth/password/login", `{"email":"Target@Example.com","password":"wrong password"}`)
	}
	if last.Code != http.StatusTooManyRequests || codeOf(t, last) != "rate_limited" || last.Header().Get("Retry-After") == "" {
		t.Fatalf("11th attempt on one account: %d %s", last.Code, last.Body.String())
	}
	// Another account from the same address is still served.
	if w := postJSON(r, "/auth/password/login", `{"email":"other@example.com","password":"wrong password"}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("other account: %d", w.Code)
	}
}

func TestPasswordRegisterAndEmailRoutes(t *testing.T) {
	r := passwordRouter(t, false)
	if w := postJSON(r, "/auth/password/register", `{"email":"a@example.com","password":"long enough pw"}`); w.Code != http.StatusForbidden || codeOf(t, w) != "signup_disabled" {
		t.Fatalf("signup disabled: %d %s", w.Code, w.Body.String())
	}

	r = passwordRouter(t, true)
	if w := postJSON(r, "/auth/password/register", `{"email":"a@example.com","password":"short"}`); w.Code != http.StatusBadRequest || codeOf(t, w) != "weak_password" {
		t.Fatalf("weak password: %d %s", w.Code, w.Body.String())
	}
	if w := postJSON(r, "/auth/password/register", `{"email":"b@example.com","password":"long enough pw","name":"B"}`); w.Code != http.StatusAccepted {
		t.Fatalf("register: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/auth/password/forgot", "/auth/password/verify-email/resend"} {
		if w := postJSON(r, path, `{"email":"nobody@example.com"}`); w.Code != http.StatusAccepted {
			t.Fatalf("%s must answer 202 for an unknown address: %d", path, w.Code)
		}
	}
	if w := postJSON(r, "/auth/password/reset", `{"token":"v1.bad.sig","password":"long enough pw"}`); w.Code != http.StatusBadRequest || codeOf(t, w) != "invalid_link" {
		t.Fatalf("bad reset link: %d %s", w.Code, w.Body.String())
	}
	if w := postJSON(r, "/auth/password/verify-email", `{"token":"","password":"x"}`); w.Code != http.StatusBadRequest || codeOf(t, w) != "invalid_link" {
		t.Fatalf("bad verify link: %d %s", w.Code, w.Body.String())
	}
}

func TestPasswordRoutesDeclineOtherPaths(t *testing.T) {
	r := passwordRouter(t, true)
	req := httptest.NewRequest(http.MethodGet, "/auth/password/login", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET login should not be handled: %d", w.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/auth/password/capabilities", nil)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"signup":true`) {
		t.Fatalf("capabilities: %d %s", w.Code, w.Body.String())
	}
}

// A reset reports whether the other sessions were really ended, so the page
// never has to claim it.
type resetDirectory struct{ stubDirectory }

func (resetDirectory) GetUser(_ context.Context, id string) (passwordauth.DirectoryUser, bool, error) {
	return passwordauth.DirectoryUser{ID: id, Email: "ann@example.com", EmailVerified: true, Enabled: true}, true, nil
}

type failingRevoker struct{}

func (failingRevoker) RevokeUserSessions(context.Context, string, string) error {
	return fmt.Errorf("db down")
}

func TestResetReportsWhetherSessionsWereEnded(t *testing.T) {
	gin.SetMode(gin.TestMode)
	signer, _ := passwordauth.NewLinkSigner("secret")
	token, err := signer.Issue(passwordauth.PurposePasswordReset, "kc-1", "ann@example.com", "none", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for name, revoker := range map[string]application.SessionRevoker{"revocation works": nil, "revocation fails": failingRevoker{}} {
		resetPasswordLimiters()
		svc := application.NewPasswordAuthService(resetDirectory{}, stubMailer{}, signer, application.PasswordAuthConfig{LoginEnabled: true})
		if revoker != nil {
			svc.SetSessionRevoker(revoker)
		}
		r := gin.New()
		r.Any("/*path", func(c *gin.Context) { handlePasswordRoutes(c, svc) })
		w := postJSON(r, "/auth/password/reset", `{"token":"`+token+`","password":"right password"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if want := revoker == nil; body["sessions_ended"] != want {
			t.Fatalf("%s: sessions_ended = %v, want %v (%v)", name, body["sessions_ended"], want, body)
		}
		if body["access_token"] == nil || body["status"] != "password_updated" {
			t.Fatalf("%s: %v", name, body)
		}
	}
}
