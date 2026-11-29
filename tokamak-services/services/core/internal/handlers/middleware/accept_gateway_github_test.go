package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSignedGitHubExceptionDoesNotExemptOtherPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		method, path string
		want         int
	}{{"POST", "/v1/integrations/github/webhook", 202}, {"GET", "/v1/integrations/github/webhook", 401}, {"POST", "/v1/integrations/github/webhook/extra", 401}, {"POST", "/v1/integrations/github", 401}} {
		r := gin.New()
		r.Use(AcceptGatewayJWT(AcceptGatewayJWTConfig{}, nil))
		r.Handle(tc.method, tc.path, func(c *gin.Context) { c.Status(http.StatusAccepted) })
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Fatalf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
	}
}
