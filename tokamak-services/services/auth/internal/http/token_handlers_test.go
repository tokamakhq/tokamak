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
	"github.com/golang-jwt/jwt/v5"
	"tokamak/auth/internal/application"
	"tokamak/auth/internal/domain/identity"
	"tokamak/contract/browserauth"
)

type cookieSessionRepo struct {
	user                                 identity.User
	hashes                               map[string]int64
	expiry                               time.Time
	upserts, validates, rotates, revokes int
	storeErr, rotateErr, revokeErr       bool
}

func (r *cookieSessionRepo) FindUserByID(context.Context, int64) (identity.User, bool, error) {
	return r.user, true, nil
}
func (r *cookieSessionRepo) UpsertUser(context.Context, identity.ExternalIdentity) (identity.User, error) {
	r.upserts++
	return r.user, nil
}
func (r *cookieSessionRepo) RBACVersion(context.Context) (int64, error)           { return 1, nil }
func (r *cookieSessionRepo) IsPlatformAdmin(context.Context, int64) (bool, error) { return false, nil }
func (r *cookieSessionRepo) StoreRefreshToken(_ context.Context, id int64, hash string, expiry time.Time) error {
	if r.storeErr {
		return errors.New("storage unavailable")
	}
	r.hashes[hash] = id
	r.expiry = expiry
	return nil
}
func (r *cookieSessionRepo) ValidateRefreshToken(_ context.Context, hash string) (int64, error) {
	r.validates++
	if id, ok := r.hashes[hash]; ok {
		return id, nil
	}
	return 0, errors.New("not found")
}
func (r *cookieSessionRepo) RotateRefreshToken(_ context.Context, id int64, oldHash, newHash string, expiry time.Time) error {
	r.rotates++
	if r.rotateErr {
		return errors.New("rotation unavailable")
	}
	delete(r.hashes, oldHash)
	r.hashes[newHash] = id
	r.expiry = expiry
	return nil
}
func (r *cookieSessionRepo) RevokeRefreshToken(_ context.Context, hash string) error {
	r.revokes++
	if r.revokeErr {
		return errors.New("revocation unavailable")
	}
	delete(r.hashes, hash)
	return nil
}
func cookieTestService(t *testing.T) (*application.TokenService, *cookieSessionRepo, string) {
	t.Helper()
	r := &cookieSessionRepo{user: identity.User{ID: 7}, hashes: map[string]int64{}}
	svc, err := application.NewTokenService(r, r, application.TokenConfig{SigningSecret: strings.Repeat("x", 32), AccessTTL: time.Minute, RefreshTTL: 336 * time.Hour, Preview: application.PreviewConfig{Mode: "local"}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.IssueSession(context.Background(), r.user)
	if err != nil {
		t.Fatal(err)
	}
	return svc, r, resp.RefreshToken
}
func cookieTestPolicy(t *testing.T, secure bool) *browserauth.Policy {
	t.Helper()
	origins := []string{"https://app.example.com", "https://admin.example.com"}
	if !secure {
		origins = []string{"http://localhost:3001"}
	}
	p, err := browserauth.NewPolicy(secure, origins)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func tokenRequest(t *testing.T, handler gin.HandlerFunc, method, path, body, cookie string, origins []string) *httptest.ResponseRecorder {
	t.Helper()
	r := gin.New()
	r.Any("/*path", handler)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for _, v := range origins {
		req.Header.Add("Origin", v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
func requireCredentialCache(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("credential cache headers missing: %v", w.Header())
	}
}

func TestRefreshCredentialPrecedence(t *testing.T) {
	for _, tc := range []struct {
		cookie, body, header, want string
		source                     refreshSource
	}{
		{"refresh_token=cookie", `{"refresh_token":"body"}`, "Bearer header", "cookie", refreshSourceCookie},
		{"refresh_token=", `{"refresh_token":"body"}`, "Bearer header", "", refreshSourceCookie},
		{"", `{"refresh_token":" body "}`, "Bearer header", "body", refreshSourceBody},
		{"", `{}`, "Bearer header", "header", refreshSourceHeader},
		{"", "invalid", "bEaReR header", "header", refreshSourceHeader},
		{"", "", "raw-header", "raw-header", refreshSourceHeader},
		{"", "", "", "", refreshSourceNone},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/auth/refresh-token", strings.NewReader(tc.body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("Authorization", tc.header)
		c.Request.Header.Set("Cookie", tc.cookie)
		got, source := refreshTokenFromRequest(c)
		if got != tc.want || source != tc.source {
			t.Errorf("precedence got %q/%v want %q/%v", got, source, tc.want, tc.source)
		}
	}
}

func TestCookieOriginDenialPrecedesAllSessionEffects(t *testing.T) {
	for _, path := range []string{"/auth/refresh-token", "/api/auth/logout", "/auth/preview-login"} {
		for _, origins := range [][]string{nil, {"null"}, {"https://evil.example.com"}, {"https://app.example.com/"}, {"https://app.example.com,https://admin.example.com"}, {"https://app.example.com", "https://app.example.com"}, {" https://app.example.com"}} {
			svc, repo, token := cookieTestService(t)
			handler := newAuthProxy(authProxyDeps{tokenSvc: svc, refreshPolicy: cookieTestPolicy(t, true)})
			w := tokenRequest(t, handler, http.MethodPost, path, `{"refresh_token":"body-bypass"}`, "refresh_token="+token, origins)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s %v: got %d", path, origins, w.Code)
			}
			requireCredentialCache(t, w)
			if repo.validates != 0 || repo.rotates != 0 || repo.revokes != 0 || repo.upserts != 0 || len(repo.hashes) != 1 || w.Header().Get("Set-Cookie") != "" {
				t.Fatal("origin denial changed a session")
			}
		}
	}
	// A present empty cookie cannot select an origin-less JSON client path.
	svc, repo, _ := cookieTestService(t)
	w := tokenRequest(t, newAuthProxy(authProxyDeps{tokenSvc: svc}), http.MethodPost, "/auth/refresh-token", `{"refresh_token":"body"}`, "refresh_token=", nil)
	if w.Code != http.StatusForbidden || repo.validates != 0 {
		t.Fatal("empty-cookie origin bypass")
	}
}

func TestSuppliedBrowserOriginCannotUseExplicitClientEscape(t *testing.T) {
	for _, path := range []string{"/auth/preview-login", "/auth/refresh-token", "/auth/logout"} {
		svc, repo, token := cookieTestService(t)
		w := tokenRequest(t, newAuthProxy(authProxyDeps{tokenSvc: svc, refreshPolicy: cookieTestPolicy(t, true)}), http.MethodPost, path,
			`{"refresh_token":"`+token+`"}`, "", []string{"https://evil.example.com"})
		if w.Code != http.StatusForbidden || repo.validates != 0 || repo.revokes != 0 || repo.upserts != 0 || w.Header().Get("Set-Cookie") != "" {
			t.Fatal("supplied Origin bypassed browser policy without a cookie")
		}
		requireCredentialCache(t, w)
	}
}

func TestSessionCookiesAndExpirations(t *testing.T) {
	for _, secure := range []bool{true, false} {
		for _, path := range []string{"/api/auth/preview-login", "/auth/refresh-token"} {
			svc, repo, token := cookieTestService(t)
			policy := cookieTestPolicy(t, secure)
			origin := "https://app.example.com"
			if !secure {
				origin = "http://localhost:3001"
			}
			w := tokenRequest(t, newAuthProxy(authProxyDeps{tokenSvc: svc, refreshPolicy: policy}), http.MethodPost, path, "", "refresh_token="+token, []string{origin})
			if w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
			}
			requireCredentialCache(t, w)
			cookies := w.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatal("missing refresh cookie")
			}
			cookie := cookies[0]
			if cookie.Name != refreshTokenCookieName || cookie.Domain != "" || cookie.Path != "/" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Secure != secure || !cookie.Expires.Equal(repo.expiry) {
				t.Fatal("cookie contract/refresh expiry changed")
			}
			var resp application.AccessTokenResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			parsed, err := jwt.Parse(resp.RefreshToken, func(*jwt.Token) (any, error) { return []byte(strings.Repeat("x", 32)), nil })
			if err != nil {
				t.Fatal(err)
			}
			exp, _ := parsed.Claims.GetExpirationTime()
			if !exp.Equal(cookie.Expires) || resp.RefreshToken != cookie.Value || !resp.ExpiresAt.Before(cookie.Expires) || strings.Contains(w.Body.String(), "refresh_expires_at") {
				t.Fatal("access/refresh wire expiry contract changed")
			}
			// Host and forwarded scheme never control cookie policy.
			r := gin.New()
			r.Any("/*path", newAuthProxy(authProxyDeps{tokenSvc: svc, refreshPolicy: policy}))
			req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
			req.Host = "evil.example.com"
			req.Header.Set("X-Forwarded-Proto", "http")
			req.Header.Set("Origin", origin)
			req.AddCookie(&http.Cookie{Name: refreshTokenCookieName, Value: resp.RefreshToken})
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatal(rec.Code)
			}
			requireCredentialCache(t, rec)
			deleted := rec.Result().Cookies()[0]
			if deleted.Secure != secure || deleted.MaxAge != -1 || deleted.Domain != "" || deleted.Path != "/" || !deleted.HttpOnly || deleted.SameSite != http.SameSiteLaxMode {
				t.Fatal("deletion cookie contract differs")
			}
		}
	}
}

func TestExplicitOriginlessClientsAndApprovedAdmin(t *testing.T) {
	for _, path := range []string{"/auth/refresh-token", "/auth/logout"} {
		for _, source := range []string{"body", "header", "admin-cookie"} {
			svc, repo, token := cookieTestService(t)
			handler := newAuthProxy(authProxyDeps{tokenSvc: svc, refreshPolicy: cookieTestPolicy(t, true)})
			r := gin.New()
			r.Any("/*path", handler)
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"refresh_token":"`+token+`"}`))
			req.Header.Set("Content-Type", "application/json")
			if source == "header" {
				req = httptest.NewRequest(http.MethodPost, path, nil)
				req.Header.Set("Authorization", "Bearer "+token)
			}
			if source == "admin-cookie" {
				req.AddCookie(&http.Cookie{Name: refreshTokenCookieName, Value: token})
				req.Header.Set("Origin", "https://admin.example.com")
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("%s/%s: %d", path, source, w.Code)
			}
			requireCredentialCache(t, w)
			if path == "/auth/refresh-token" && repo.rotates != 1 || path == "/auth/logout" && repo.revokes != 1 {
				t.Fatal("explicit credentials not selected")
			}
		}
	}
}

func TestLogoutMethodsNeverFallThrough(t *testing.T) {
	svc, repo, token := cookieTestService(t)
	for _, service := range []*application.TokenService{nil, svc} {
		for _, path := range []string{"/auth/logout", "/api/auth/logout"} {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodHead, http.MethodOptions} {
				proxyCalled := false
				handler := newAuthProxy(authProxyDeps{tokenSvc: service, proxy: func(c *gin.Context) { proxyCalled = true; c.Status(http.StatusTeapot) }})
				w := tokenRequest(t, handler, method, path, "", "refresh_token="+token, nil)
				if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" || proxyCalled || repo.revokes != 0 || w.Header().Get("Set-Cookie") != "" {
					t.Fatal("unsupported logout had effects or fell through")
				}
				requireCredentialCache(t, w)
			}
		}
	}
}

func TestCredentialErrorsAreUncacheableAndEmitNoCookie(t *testing.T) {
	for _, failure := range []string{"store", "rotate", "revoke", "missing", "invalid"} {
		svc, repo, token := cookieTestService(t)
		path := "/auth/refresh-token"
		body := `{"refresh_token":"` + token + `"}`
		switch failure {
		case "store":
			repo.storeErr = true
			path = "/auth/preview-login"
		case "rotate":
			repo.rotateErr = true
		case "revoke":
			repo.revokeErr = true
			path = "/auth/logout"
		case "missing":
			body = "{}"
		case "invalid":
			body = `{"refresh_token":"invalid"}`
		}
		w := tokenRequest(t, newAuthProxy(authProxyDeps{tokenSvc: svc}), http.MethodPost, path, body, "", nil)
		if w.Code < 400 || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "access_token") {
			t.Fatal("failure emitted credentials")
		}
		requireCredentialCache(t, w)
	}
	for _, path := range []string{"/auth/preview-login", "/auth/refresh-token", "/auth/logout", "/auth/password/login", "/auth/email-code/verify"} {
		w := tokenRequest(t, newAuthProxy(authProxyDeps{proxy: func(c *gin.Context) {
			c.Header("Cache-Control", "public, max-age=3600")
			c.Header("Pragma", "cache")
			c.String(http.StatusBadGateway, "upstream error")
		}}), http.MethodPost, path, "{}", "", nil)
		if w.Code < 400 {
			t.Fatal("disabled credential route succeeded")
		}
		requireCredentialCache(t, w)
	}
}

func TestAuthConfigCookiePolicyDefaultsAndValidation(t *testing.T) {
	t.Setenv("TOKAMAK_AUTH_REFRESH_COOKIE_SECURE", "")
	t.Setenv("TOKAMAK_AUTH_BROWSER_ORIGINS", "")
	cfg := LoadConfig()
	if cfg.RefreshCookieSecure == nil || !*cfg.RefreshCookieSecure {
		t.Fatal("cookie Secure default disabled")
	}
	for _, origins := range [][]string{{"https://app.example.com/"}, {"http://evil.example.com"}} {
		if _, err := NewRouter(context.Background(), Config{BrowserOrigins: origins}); err == nil {
			t.Fatal("router accepted malformed origin")
		}
	}
	insecure := false
	if _, err := NewRouter(context.Background(), Config{RefreshCookieSecure: &insecure}); err == nil {
		t.Fatal("router accepted implicit insecure policy")
	}
}
