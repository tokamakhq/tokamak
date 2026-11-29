package serviceruntime_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract/serviceruntime"
)

var errReady = errors.New("not ready")

func TestMountOpenAPI_ServesSpec(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	spec := filepath.Join(dir, "swagger.json")
	body := `{"swagger":"2.0","info":{"title":"unit test"}}`
	if err := os.WriteFile(spec, []byte(body), 0o644); err != nil {
		t.Fatalf("write spec: %v", err)
	}

	r := gin.New()
	serviceruntime.MountOpenAPI(r, spec)

	for _, path := range []string{"/openapi.json", "/swagger.json"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s want 200, got %d", path, rr.Code)
		}
		if got := rr.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("%s want json content-type, got %q", path, got)
		}
		if rr.Body.String() != body {
			t.Fatalf("%s body mismatch:\nwant %q\ngot  %q", path, body, rr.Body.String())
		}
	}
}

func TestMountOpenAPI_MissingFile404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	serviceruntime.MountOpenAPI(r, "/nonexistent/path/swagger.json")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	// gin's File() handler returns 404 when the file is absent.
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing spec should 404, got %d", rr.Code)
	}
}

func TestMountHealth_LivenessAlwaysOK(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	serviceruntime.MountHealth(r, "test-svc", func(_ context.Context) error {
		return errReady
	})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/healthz must return 200 regardless of ready fn, got %d", rr.Code)
	}
}

func TestMountHealth_ReadinessReflectsReadyFn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	serviceruntime.MountHealth(r, "test-svc", func(_ context.Context) error {
		return errReady
	})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz with failing ready fn must 503, got %d", rr.Code)
	}
}

func TestMountHealth_ReadinessOKWhenReady(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	serviceruntime.MountHealth(r, "test-svc", func(_ context.Context) error {
		return nil
	})
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/readyz with passing ready fn must 200, got %d", rr.Code)
	}
}
