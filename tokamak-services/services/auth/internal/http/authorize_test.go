package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAuthorizeAllowsScopedPermission(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23","organization_id":7,"rbac_version":1042}`, `{
		"data": {
			"user_id": 23,
			"version": 1042,
			"permissions": {
				"team:62": {"team.view": true}
			}
		}
	}`)
	defer core.Close()

	rec := postAuthorize(t, core.URL, `{
		"service":"core",
		"method":"GET",
		"path":"/v1/widgets/teams/62",
		"permission":"team.view",
		"scope":{"kind":"team","id":62},
		"organization_id":7
	}`, "Bearer user-token")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"allowed":true`) {
		t.Fatalf("expected allowed response, got %s", rec.Body.String())
	}
}

func TestAuthorizeDeniesMissingPermission(t *testing.T) {
	core := fakeCoreAuthServer(t, `{"id":"23","organization_id":7,"rbac_version":1042}`, `{
		"data": {
			"user_id": 23,
			"version": 1042,
			"permissions": {
				"team:62": {"team.view": true}
			}
		}
	}`)
	defer core.Close()

	rec := postAuthorize(t, core.URL, `{
		"service":"core",
		"method":"PATCH",
		"path":"/v1/widgets/teams/62",
		"permission":"team.admin",
		"scope":{"kind":"team","id":62},
		"organization_id":7
	}`, "Bearer user-token")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAuthorizeRequiresCallerCredential(t *testing.T) {
	rec := postAuthorize(t, "http://example.invalid", `{"permission":"team.view"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

func postAuthorize(t *testing.T, coreURL, body, authHeader string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	authz := newAuthorizer(coreURL, true, nil)
	router.POST("/api/auth/authorize", authz.handle)
	req := httptest.NewRequest(http.MethodPost, "/api/auth/authorize", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func fakeCoreAuthServer(t *testing.T, identityJSON, permissionsJSON string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/identity":
			_, _ = w.Write([]byte(identityJSON))
		case "/v1/me/permissions":
			_, _ = w.Write([]byte(permissionsJSON))
		default:
			http.NotFound(w, r)
		}
	}))
}
