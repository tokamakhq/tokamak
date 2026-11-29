package mebootstrap

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"tokamak/contract"
)

func TestBootstrapIdentityHandlesNilAppUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/me/bootstrap", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{
			Email:   "user@example.com",
			Subject: "oidc-subject",
		},
	})

	email, username := bootstrapIdentity(c, nil)
	if email != "user@example.com" {
		t.Fatalf("email = %q, want principal email", email)
	}
	if username != "oidc-subject" {
		t.Fatalf("username = %q, want principal subject", username)
	}
}
