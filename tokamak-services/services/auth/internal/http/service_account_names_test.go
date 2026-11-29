package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/auth/internal/application"
)

func TestServicePrincipalNamesGateAndCursor(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct {
		name, token, audience, cursor string
		status                        int
	}{
		{"missing credential", "", "tokamak-auth", "0", http.StatusUnauthorized},
		{"human credential", "session-token", "tokamak-auth", "0", http.StatusUnauthorized},
		{"wrong audience", "st_good", "tokamak-billing", "0", http.StatusForbidden},
		{"negative cursor", "st_good", "tokamak-auth", "-1", http.StatusBadRequest},
		{"invalid cursor", "st_good", "tokamak-auth", "oops", http.StatusBadRequest},
		{"overflow", "st_good", "tokamak-auth", "9223372036854775808", http.StatusBadRequest},
		{"valid request", "st_good", "tokamak-auth", "100", http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			tokens := application.NewServiceTokenService(rejectingServiceTokenRepo{accept: "st_good", audience: test.audience})
			for _, prefix := range []string{"/api/auth", "/auth"} {
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodGet, prefix+"/internal/users/service-principal-names?after="+test.cursor, nil)
				if test.token != "" {
					ctx.Request.Header.Set("Authorization", "Bearer "+test.token)
				}
				if !handleUserDirectoryRoutes(ctx, nil, tokens) || recorder.Code != test.status {
					t.Fatalf("status = %d, want %d: %s", recorder.Code, test.status, recorder.Body.String())
				}
			}
		})
	}
}
