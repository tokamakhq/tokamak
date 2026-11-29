package middlewares

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

func TestPopulateAuthorizedRequestPreservesGatewayAuthorizedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	want := contract.AuthorizedRequest{
		Principal: contract.Principal{
			ID:      7,
			Type:    contract.PrincipalService,
			Email:   "tokamak-gateway@corp.test",
			Subject: "0",
		},
		Permission: contract.PurposeCoreAccess,
		RequestID:  "req-1",
	}
	r.Use(func(c *gin.Context) {
		contract.SetAuthorizedRequest(c, want)
		c.Next()
	})
	r.Use(PopulateAuthorizedRequest())
	r.GET("/test", func(c *gin.Context) {
		got, ok := contract.AuthorizedRequestFromContext(c)
		if !ok {
			t.Fatal("authorized request missing")
		}
		if got.Permission != want.Permission {
			t.Fatalf("permission overwritten: got %q want %q", got.Permission, want.Permission)
		}
		c.Status(http.StatusNoContent)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNoContent)
	}
}
