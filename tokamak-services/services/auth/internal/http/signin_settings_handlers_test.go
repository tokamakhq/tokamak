package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
	authpostgres "tokamak/auth/internal/repository/postgres"
)

type staticOverrides map[string]bool

func (s staticOverrides) ListSignInOverrides(context.Context) (map[string]bool, error) {
	return map[string]bool(s), nil
}

func signInRouter(policy *application.SignInPolicy, tokens *application.ServiceTokenService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// A zero Store is enough: every branch tested here answers before the
	// store is touched (the writes themselves are covered against Postgres).
	r.Any("/*path", func(c *gin.Context) {
		if !handleSignInSettingsRoutes(c, policy, &authpostgres.Store{}, tokens, false) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not handled"})
		}
	})
	return r
}

func do(r http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestPublicSignInMethodsReportsOnlyWhatIsOn(t *testing.T) {
	policy := application.NewSignInPolicy(staticOverrides{"email_code": false},
		application.SignInSwitches{Password: true, EmailCode: true},
		application.SignInSwitches{Password: true, EmailCode: true, SelfSignup: true}, time.Hour)
	policy.SetReasons(map[string]string{"self_signup": "secret internals must not leak"})
	r := signInRouter(policy, nil)

	for _, path := range []string{"/auth/signin-methods", "/api/auth/signin-methods"} {
		w := do(r, http.MethodGet, path, "", "")
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %v", path, w.Code, w.Header())
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["password"] != true || body["email_code"] != false || body["self_signup"] != false || len(body) != 3 {
			t.Fatalf("%s: %v", path, body)
		}
		if strings.Contains(w.Body.String(), "secret internals") {
			t.Fatal("the public answer must not carry reasons")
		}
	}
	var none *application.SignInPolicy
	w := do(signInRouter(none, nil), http.MethodGet, "/auth/signin-methods", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"password":false`) {
		t.Fatalf("no policy means everything off: %d %s", w.Code, w.Body.String())
	}
}

func TestInternalSignInSettingsNeedAServiceToken(t *testing.T) {
	policy := application.NewSignInPolicy(staticOverrides{}, application.SignInSwitches{},
		application.SignInSwitches{Password: true}, time.Hour)
	policy.SetReasons(map[string]string{"email_code": "Email delivery is not configured."})
	good := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: signInSettingsAudience})
	r := signInRouter(policy, good)

	if w := do(r, http.MethodGet, "/api/auth/internal/signin-settings", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", w.Code)
	}
	if w := do(r, http.MethodGet, "/api/auth/internal/signin-settings", "", "st_bad"); w.Code != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", w.Code)
	}
	wrong := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: "tokamak-billing"})
	if w := do(signInRouter(policy, wrong), http.MethodGet, "/api/auth/internal/signin-settings", "", "st_good"); w.Code != http.StatusForbidden {
		t.Fatalf("a token for another audience: %d", w.Code)
	}

	w := do(r, http.MethodGet, "/api/auth/internal/signin-settings", "", "st_good")
	if w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	var st application.SignInState
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if !st.Capable.Password || st.Capable.EmailCode || st.NotConfigured["email_code"] == "" {
		t.Fatalf("state: %+v", st)
	}
	if w := do(r, http.MethodPatch, "/api/auth/internal/signin-settings", "{}", "st_good"); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH: %d", w.Code)
	}
}

func TestInternalSignInSettingsValidateBeforeWriting(t *testing.T) {
	policy := application.NewSignInPolicy(staticOverrides{}, application.SignInSwitches{},
		application.SignInSwitches{Password: true}, time.Hour)
	policy.SetReasons(map[string]string{"email_code": "Email delivery is not configured."})
	good := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: signInSettingsAudience})
	r := signInRouter(policy, good)
	put := func(body string) *httptest.ResponseRecorder {
		return do(r, http.MethodPut, "/api/auth/internal/signin-settings", body, "st_good")
	}

	if w := put(`{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("empty: %d", w.Code)
	}
	if w := put(`{"settings":{"admin":true}}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unknown_setting") {
		t.Fatalf("unknown key: %d %s", w.Code, w.Body.String())
	}
	w := put(`{"settings":{"email_code":true}}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not_configured") || !strings.Contains(w.Body.String(), "Email delivery") {
		t.Fatalf("enabling something the deployment cannot serve: %d %s", w.Code, w.Body.String())
	}
}
