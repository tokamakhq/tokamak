package middlewares

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// fakeFeatureSource records the lookup and returns a canned answer.
type fakeFeatureSource struct {
	enabled  bool
	err      error
	gotOrgID uint
	gotKey   string
}

func (f *fakeFeatureSource) FeatureEnabled(_ context.Context, orgID uint, key string) (bool, error) {
	f.gotOrgID = orgID
	f.gotKey = key
	return f.enabled, f.err
}

func runOrgFeatureGate(t *testing.T, src OrgFeatureSource, orgID any) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	if orgID != nil {
		c.Set("organization_id", orgID)
	}
	reached := false
	RequireOrgFeature(src, "analytics")(c)
	if !c.IsAborted() {
		reached = true
	}
	return rec, reached
}

func TestRequireOrgFeature_Enabled(t *testing.T) {
	src := &fakeFeatureSource{enabled: true}
	_, reached := runOrgFeatureGate(t, src, uint(7))
	if !reached {
		t.Fatal("enabled feature must not abort the chain")
	}
	if src.gotOrgID != 7 || src.gotKey != "analytics" {
		t.Fatalf("lookup = (org %d, key %q), want (7, analytics)", src.gotOrgID, src.gotKey)
	}
}

func TestRequireOrgFeature_Disabled(t *testing.T) {
	rec, reached := runOrgFeatureGate(t, &fakeFeatureSource{enabled: false}, uint(7))
	if reached {
		t.Fatal("disabled feature must abort the chain")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
}

func TestRequireOrgFeature_MissingOrgFallsBackToZero(t *testing.T) {
	src := &fakeFeatureSource{enabled: true}
	_, reached := runOrgFeatureGate(t, src, nil)
	if !reached {
		t.Fatal("enabled feature must not abort")
	}
	if src.gotOrgID != 0 {
		t.Fatalf("orgID = %d, want 0 (default-org fallback happens in the source)", src.gotOrgID)
	}
}

func TestRequireOrgFeature_SourceError(t *testing.T) {
	rec, reached := runOrgFeatureGate(t, &fakeFeatureSource{err: errors.New("boom")}, uint(7))
	if reached {
		t.Fatal("source error must abort the chain")
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("status = %d, want an error status", rec.Code)
	}
}

func TestRequireOrgFeature_NilSourcePasses(t *testing.T) {
	_, reached := runOrgFeatureGate(t, nil, uint(7))
	if !reached {
		t.Fatal("nil source must disable the gate")
	}
}
