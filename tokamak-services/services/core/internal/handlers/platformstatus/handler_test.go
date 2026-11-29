package platformstatus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	domain "tokamak/core/internal/domain/platformstatus"
)

type fakeSource struct{ maxAge time.Duration }

func (f *fakeSource) Snapshot(_ context.Context, maxAge time.Duration) domain.Snapshot {
	f.maxAge = maxAge
	return domain.Evaluate(domain.Inputs{Environment: "stag", Probes: map[string]domain.Probe{
		domain.ProbeCoreDatabase: {Detail: "dial tcp 10.1.2.3:5432: refused"},
	}})
}

func serve(handler gin.HandlerFunc, target string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, target, nil)
	handler(ctx)
	return recorder
}

func TestAdminIsUncachedAndHonoursRefresh(t *testing.T) {
	source := &fakeSource{}
	handler := NewHandler(source)
	recorder := serve(handler.Admin, "/v1/admin/status")
	if recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("admin: %d %q", recorder.Code, recorder.Header().Get("Cache-Control"))
	}
	if source.maxAge != adminMaxAge || !strings.Contains(recorder.Body.String(), `"features"`) {
		t.Fatalf("admin snapshot: %v %s", source.maxAge, recorder.Body.String())
	}
	serve(handler.Admin, "/v1/admin/status?refresh=true")
	if source.maxAge != adminRefreshMaxAge {
		t.Fatalf("refresh max age: %v", source.maxAge)
	}
}

func TestPublicIsRedactedAndCacheable(t *testing.T) {
	source := &fakeSource{}
	recorder := serve(NewHandler(source).Public, "/v1/status")
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "public, max-age=30" || source.maxAge != publicMaxAge {
		t.Fatalf("public: %d %q %v", recorder.Code, recorder.Header().Get("Cache-Control"), source.maxAge)
	}
	if strings.Contains(body, "10.1.2.3") || strings.Contains(body, "features") || !strings.Contains(body, `"major_outage"`) {
		t.Fatalf("public body: %s", body)
	}
}
