package orgcredential

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	domain "tokamak/core/internal/domain/orgcredential"
)

func TestCheckModelEscapesTheUpstreamID(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	ep := domain.Endpoint{Kind: domain.KindOpenAI, BaseURL: srv.URL + "/v1"}
	NewProber().CheckModel(context.Background(), ep, "sk-test", "../admin?x=1")
	if gotPath != "/v1/models/..%2Fadmin%3Fx=1" {
		t.Fatalf("an owner-supplied id must stay one path segment under /models: %q", gotPath)
	}
}
