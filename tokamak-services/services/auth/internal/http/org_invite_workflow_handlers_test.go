package httpapi

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"testing"
	"tokamak/auth/internal/application"
)

func TestOrgInvitationWorkflowRequiresServiceCredential(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct{ method, path string }{{http.MethodPatch, "teams/inv_1"}, {http.MethodPost, "deliver/inv_1"}, {http.MethodPost, "complete"}} {
		t.Run(tc.path, func(t *testing.T) {
			record := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(record)
			c.Request = httptest.NewRequest(tc.method, "/api/auth/internal/org-invites/"+tc.path, nil)
			if !handleOrgInviteRoutes(c, &application.InviteService{}, &application.ServiceTokenService{}) {
				t.Fatal("route not handled")
			}
			if record.Code != http.StatusUnauthorized {
				t.Fatalf("without service credential got %d", record.Code)
			}
		})
	}
}
