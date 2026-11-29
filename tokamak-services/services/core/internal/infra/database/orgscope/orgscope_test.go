package orgscope

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/utils/tests"

	"tokamak/contract"
)

// ctxWithOrg returns a context.Context carrying a gateway AuthorizedRequest
// for the given org, mirroring how the gateway populates the request context.
func ctxWithOrg(orgID int64) context.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/", nil)
	contract.SetAuthorizedRequest(c, contract.AuthorizedRequest{
		Principal: contract.Principal{ID: 1, OrgID: orgID},
	})
	return c.Request.Context()
}

func TestCondition(t *testing.T) {
	t.Run("builds condition when org present", func(t *testing.T) {
		cond, ok := Condition(ctxWithOrg(3), "providers")
		if !ok {
			t.Fatal("expected a condition for an org-scoped context")
		}
		if cond == nil {
			t.Fatal("expected non-nil condition")
		}
	})

	t.Run("no condition without org", func(t *testing.T) {
		if _, ok := Condition(context.Background(), "providers"); ok {
			t.Fatal("expected no condition for a system/background context")
		}
	})
}

func TestApplyTo(t *testing.T) {
	db, err := gorm.Open(tests.DummyDialector{}, &gorm.Config{})
	if err != nil {
		t.Fatalf("open dummy gorm: %v", err)
	}

	t.Run("returns db unchanged for system/background caller", func(t *testing.T) {
		if got := ApplyTo(context.Background(), db); got != db {
			t.Fatal("expected the same *gorm.DB back when there is no org in context")
		}
	})

	t.Run("applies the org filter when an org is present", func(t *testing.T) {
		if got := ApplyTo(ctxWithOrg(5), db); got == db {
			t.Fatal("expected a new query with the organization_id condition applied")
		}
	})
}
