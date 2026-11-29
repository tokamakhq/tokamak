package httpapi

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"testing"
	"tokamak/auth/internal/application"
)

func TestEnvironmentReportRequiresAuthServiceAudience(t *testing.T) {
	for _, test := range []struct {
		audience, token string
		status          int
	}{
		{signInSettingsAudience, "", http.StatusUnauthorized},
		{signInSettingsAudience, "wrong", http.StatusUnauthorized},
		{"tokamak-billing", "st_good", http.StatusForbidden},
		{signInSettingsAudience, "st_good", http.StatusServiceUnavailable},
	} {
		tokens := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: test.audience})
		router := gin.New()
		router.GET("/api/auth/internal/environment-report", func(ctx *gin.Context) { handleEnvironmentReport(ctx, tokens, nil) })
		response := do(router, http.MethodGet, "/api/auth/internal/environment-report", "", test.token)
		if response.Code != test.status {
			t.Fatalf("status %d, want %d", response.Code, test.status)
		}
	}
}
