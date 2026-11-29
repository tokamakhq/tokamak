package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
)

func proxyRouter(deps authProxyDeps) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any("/*path", newAuthProxy(deps))
	return r
}

func TestIdPSyncRoutesNeedAServiceTokenAndAreDispatched(t *testing.T) {
	good := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: internalUserAdminAudience})
	wrong := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: "tokamak-billing"})
	proxy := proxyRouter(authProxyDeps{authz: newAuthorizer("", false, nil), serviceTokenSvc: good})
	wrongProxy := proxyRouter(authProxyDeps{authz: newAuthorizer("", false, nil), serviceTokenSvc: wrong})

	for _, path := range []string{"/api/auth/internal/idp-sync/status", "/auth/internal/idp-sync/status"} {
		if w := do(proxy, http.MethodGet, path, "", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a token: %d %s", path, w.Code, w.Body.String())
		}
		if w := do(wrongProxy, http.MethodGet, path, "", "st_good"); w.Code != http.StatusForbidden {
			t.Fatalf("%s with another audience: %d", path, w.Code)
		}
		// Authorized, but this replica has no database.
		if w := do(proxy, http.MethodGet, path, "", "st_good"); w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s without a store: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/auth/internal/idp-sync/run", "/auth/internal/idp-sync/run"} {
		if w := do(proxy, http.MethodPost, path, "", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a token: %d", path, w.Code)
		}
		w := do(proxy, http.MethodPost, path, `{"allow_mass_suspension":true}`, "st_good")
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "not_enabled") {
			t.Fatalf("%s while disabled: %d %s", path, w.Code, w.Body.String())
		}
	}
	// Wrong methods are not claimed and fall through to the 404.
	if w := do(proxy, http.MethodGet, "/api/auth/internal/idp-sync/run", "", "st_good"); w.Code != http.StatusNotFound {
		t.Fatalf("GET run: %d", w.Code)
	}
	if w := do(proxy, http.MethodPost, "/api/auth/internal/idp-sync/status", "", "st_good"); w.Code != http.StatusNotFound {
		t.Fatalf("POST status: %d", w.Code)
	}
}

func TestNewIdPSyncServiceOffByDefault(t *testing.T) {
	if svc := newIdPSyncService(Config{}, nil, nil, "Keycloak is not enabled"); svc != nil {
		t.Fatal("the sync is off unless IDP_SYNC_ENABLED is set")
	}
	cfg := loadIdPSyncConfig()
	if cfg.Enabled || cfg.Interval != defaultIdPSyncInterval || cfg.BatchSize != 100 || cfg.MaxSuspensionsPerRun != 25 || cfg.MaxSuspensionPercent != 10 || cfg.RequestsPerSecond != 20 {
		t.Fatalf("defaults: %+v", cfg)
	}
}
