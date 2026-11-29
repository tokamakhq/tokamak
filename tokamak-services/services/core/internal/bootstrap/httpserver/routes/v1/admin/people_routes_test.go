package admin

import (
	"testing"

	"github.com/gin-gonic/gin"

	adminmodel "tokamak/core/internal/handlers/models"
)

// TestPeopleAdministrationRoutesAreRegistered pins the people-administration routes on the
// real AdminRoute after both halves were merged: the customer-app member
// disable / enable writes and the platform console's two filter reads. The
// handlers are nil — only the registered method + path tree is checked. The
// model and provider routes are zero values: their registration reads fields
// of the receiver, so a nil pointer would panic before any route is added.
func TestPeopleAdministrationRoutesAreRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	(&AdminRoute{
		adminModelRoute:    &adminmodel.AdminModelRoute{},
		adminProviderRoute: &adminmodel.AdminProviderRoute{},
	}).RegisterRouter(engine.Group("/v1"))

	got := map[string]bool{}
	for _, r := range engine.Routes() {
		got[r.Method+" "+r.Path] = true
	}
	for _, want := range []string{
		"POST /v1/admin/active-org/members/:user_id/disable",
		"POST /v1/admin/active-org/members/:user_id/enable",
		"GET /v1/admin/directory/platform-roles",
		"GET /v1/admin/organizations/:id/teams",
	} {
		if !got[want] {
			t.Errorf("route %q is not registered", want)
		}
	}
}
